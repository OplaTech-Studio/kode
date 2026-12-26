package sqlitegraph_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func openLazy(t *testing.T, dbPath string, migrations []sqlite.Migration) *sqlite.LazyDB {
	t.Helper()
	lazy := sqlite.NewLazy(dbPath, migrations)
	t.Cleanup(func() { _ = lazy.Close() })
	return lazy
}

func allMigrations() []sqlite.Migration {
	return append(slices.Clone(codeindex.Migrations()), memory.Migrations()...)
}

func ids(recs []memory.FactRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.ID
	}
	return out
}

func TestSupersedingAnAlreadySupersededFactFailsAndRollsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, true)

	old, err := g.UpsertFact(ctx, memory.FactInput{Subject: "DBHost", Relation: "is", Object: "alpha-host"})
	if err != nil {
		t.Fatal(err)
	}
	bravo, err := g.UpsertFact(ctx, memory.FactInput{Subject: "DBHost", Relation: "is", Object: "bravo-host", SupersedesID: old.ID})
	if err != nil {
		t.Fatal(err)
	}
	pendingBefore, _ := g.PendingOutbox(ctx, "", 50)

	_, err = g.UpsertFact(ctx, memory.FactInput{Subject: "DBHost", Relation: "is", Object: "charlie-host", SupersedesID: old.ID})
	if !errors.Is(err, memory.ErrFactInactive) || !strings.Contains(err.Error(), bravo.ID) || !strings.Contains(err.Error(), "bravo-host") {
		t.Fatalf("superseding a superseded fact err = %v, want ErrFactInactive naming %s (bravo-host)", err, bravo.ID)
	}

	hits, err := g.Search(ctx, "DBHost", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Object == "charlie-host" {
			t.Fatalf("failed supersede left a new active fact behind: %+v", hits)
		}
	}
	if len(hits) != 1 || hits[0].ID != bravo.ID {
		t.Fatalf("active DBHost facts = %+v, want only bravo-host", hits)
	}
	if pendingAfter, _ := g.PendingOutbox(ctx, "", 50); len(pendingAfter) != len(pendingBefore) {
		t.Fatalf("failed supersede queued an outbox row (%d -> %d)", len(pendingBefore), len(pendingAfter))
	}
}

func TestSearchFindsWordsInsideIdentifiers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	f, err := g.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "uses_logger", Object: "zap", Detail: "configured in config.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"logger", "yaml"} {
		hits, err := g.Search(ctx, q, 5)
		if err != nil || !slices.Contains(ids(hits), f.ID) {
			t.Fatalf("Search(%q) = (%+v, %v), want the uses_logger fact", q, hits, err)
		}
	}
}

func TestTwoHopExpansionStartsOnlyFromMatchedEntities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	chain := [][2]string{
		{"Alphasvc", "Bravodb"},
		{"Bravodb", "Charliehost"},
		{"Charliehost", "Deltaregion"},
	}
	var facts []memory.FactRecord
	for _, c := range chain {
		f, err := g.UpsertFact(ctx, memory.FactInput{Subject: c[0], Relation: "links_to", Object: c[1]})
		if err != nil {
			t.Fatal(err)
		}
		facts = append(facts, f)
	}

	hits, err := g.Search(ctx, "Alphasvc", 10)
	if err != nil {
		t.Fatal(err)
	}
	got := ids(hits)
	if !slices.Contains(got, facts[0].ID) {
		t.Fatalf("missing the direct fact: %+v", hits)
	}
	// Bravodb -> Charliehost matches no query word: only the 2-hop join finds it.
	if !slices.Contains(got, facts[1].ID) {
		t.Fatalf("missing the 2-hop fact: %+v", hits)
	}
	if slices.Contains(got, facts[2].ID) {
		t.Fatalf("3-hop fact leaked into results: %+v", hits)
	}
}

// keyBox lets a test switch the remote_repo_key outbox rows are bound to.
type keyBox struct {
	mu  sync.Mutex
	key string
}

func (k *keyBox) set(key string) { k.mu.Lock(); k.key = key; k.mu.Unlock() }

func (k *keyBox) get(context.Context) string { k.mu.Lock(); defer k.mu.Unlock(); return k.key }

func TestOutboxRowsAreBoundToTheirKeyAndBrokenRowsDeadLetter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lazy := openLazy(t, filepath.Join(t.TempDir(), "state.db"), allMigrations())
	keys := &keyBox{key: "github.com/org/a"}
	g := sqlitegraph.New(sqlitegraph.Options{DB: lazy, EnableOutbox: true, OutboxKey: keys.get})

	if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "Secret", Relation: "of", Object: "RepoA"}); err != nil {
		t.Fatal(err)
	}
	keys.set("github.com/org/b")
	if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "Fact", Relation: "of", Object: "RepoB"}); err != nil {
		t.Fatal(err)
	}

	forB, err := g.PendingOutbox(ctx, "github.com/org/b", 10)
	if err != nil || len(forB) != 1 || !strings.Contains(forB[0].Message, "RepoB") || forB[0].RemoteRepoKey != "github.com/org/b" {
		t.Fatalf("PendingOutbox(b) = (%+v, %v), want only RepoB's row", forB, err)
	}
	if n, err := g.CountOutboxForOtherKeys(ctx, "github.com/org/b"); err != nil || n != 1 {
		t.Fatalf("CountOutboxForOtherKeys = (%d, %v), want 1", n, err)
	}

	// A row whose payload is broken must never be pushed as an empty episode.
	db, err := lazy.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO mem_sync_outbox (job_id, op, payload_json, created_at, remote_repo_key) VALUES (?, ?, ?, ?, ?);`,
		memory.NewUUIDv7(), memory.OutboxOpAddEpisode, `{"message":`, "2026-12-15T00:00:00Z", "github.com/org/b",
	); err != nil {
		t.Fatal(err)
	}
	if err := g.AckOutbox(ctx, forB[0].Seq); err != nil {
		t.Fatal(err)
	}
	if rest, err := g.PendingOutbox(ctx, "github.com/org/b", 10); err != nil || len(rest) != 0 {
		t.Fatalf("broken row returned for push: (%+v, %v)", rest, err)
	}
	st, err := g.Stats(ctx)
	if err != nil || st.DeadLetter != 1 || st.OutboxPending != 1 {
		t.Fatalf("Stats = (%+v, %v), want 1 dead-letter and A's row still pending", st, err)
	}
	var reason string
	if err := db.QueryRowContext(ctx, `SELECT last_error FROM mem_sync_outbox WHERE state = 'dead';`).Scan(&reason); err != nil || !strings.Contains(reason, "undecodable payload") {
		t.Fatalf("dead-letter reason = (%q, %v), want it to name the undecodable payload", reason, err)
	}

	if err := g.DropOutboxForOtherKeys(ctx, "github.com/org/b"); err != nil {
		t.Fatal(err)
	}
	if forA, _ := g.PendingOutbox(ctx, "github.com/org/a", 10); len(forA) != 0 {
		t.Fatalf("dropped rows still pending: %+v", forA)
	}
}

func TestOutboxTextIsScrubbedButLocalFactsKeepTheirText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, true)

	detail := "set KODE_API_KEY=fake-value-123 in .env"
	if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "Gateway", Relation: "needs", Object: "ApiKey", Detail: detail}); err != nil {
		t.Fatal(err)
	}
	if err := g.RecordEpisode(ctx, memory.EpisodeInput{SessionID: "s1", Content: "token ghp_FAKE0123456789abcdefFAKE seen"}); err != nil {
		t.Fatal(err)
	}
	rows, err := g.PendingOutbox(ctx, "", 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("PendingOutbox = (%+v, %v)", rows, err)
	}
	for _, r := range rows {
		if strings.Contains(r.Message, "fake-value-123") || strings.Contains(r.Message, "ghp_FAKE") || !strings.Contains(r.Message, "[redacted]") {
			t.Fatalf("outbox row not scrubbed: %q", r.Message)
		}
	}
	hits, err := g.Search(ctx, "Gateway", 5)
	if err != nil || len(hits) != 1 || hits[0].Detail != detail {
		t.Fatalf("local fact text changed: (%+v, %v)", hits, err)
	}
}

// What the user took back is not recalled again while the server is away; the
// feed has the last word.
func TestInvalidatingAServerFactEndsItHereAndQueuesTheServerCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, true)

	if err := g.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true},
		[]memory.ServerFact{{UUID: "edge-1", Source: "Svc", Relation: "USES", Target: "Kafka", Fact: "Svc uses Kafka"}}); err != nil {
		t.Fatal(err)
	}
	queued, err := g.Invalidate(ctx, "edge-1", "moved to NATS")
	if err != nil || !queued {
		t.Fatalf("Invalidate(server fact) = (%v, %v), want queued for the server", queued, err)
	}
	rows, err := g.PendingOutbox(ctx, "", 10)
	if err != nil || len(rows) != 1 || rows[0].Op != memory.OutboxOpInvalidateEdge || rows[0].EdgeUUID != "edge-1" {
		t.Fatalf("PendingOutbox = (%+v, %v), want one invalidate_edge row", rows, err)
	}
	if hits, _ := g.Search(ctx, "Kafka", 5); len(hits) != 0 {
		t.Fatalf("a fact that was taken back is still recalled: %+v", hits)
	}
	if err := g.ApplyFeedBatch(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true}, []memory.FeedChange{
		{Seq: 1, Op: "upsert", Fact: &memory.ServerFact{UUID: "edge-1", Source: "Svc", Relation: "USES", Target: "Kafka", Fact: "Svc uses Kafka"}},
	}); err != nil {
		t.Fatal(err)
	}
	if hits, _ := g.Search(ctx, "Kafka", 5); len(hits) != 1 {
		t.Fatalf("the server says it is true, and it is not recalled: %+v", hits)
	}

	local := openTestGraph(t, false)
	if err := local.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true},
		[]memory.ServerFact{{UUID: "edge-2", Source: "A", Target: "B"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := local.Invalidate(ctx, "edge-2", ""); !errors.Is(err, memory.ErrReadOnlyFact) {
		t.Fatalf("without sync a server fact stays read-only, got %v", err)
	}
}

func TestMigrationV4UpgradesExistingMemoryRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")

	var upToV3 []sqlite.Migration
	for _, m := range allMigrations() {
		if m.Version <= 3 {
			upToV3 = append(upToV3, m)
		}
	}
	old := sqlite.NewLazy(dbPath, upToV3)
	db, err := old.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO mem_entities (id, name, created_at, updated_at) VALUES (1, 'kode', 't', 't'), (2, 'zap', 't', 't');`,
		`INSERT INTO mem_relations (id, subject_id, subject, relation, object_id, object, valid_from, created_at)
			VALUES ('f1', 1, 'kode', 'uses_logger', 2, 'zap', '2026-01-01T00:00:00Z', 't');`,
		`INSERT INTO mem_sync_outbox (job_id, op, payload_json, created_at) VALUES ('j1', 'add_episode', '{"message":"m"}', 't');`,
		`INSERT INTO sessions (id, cwd, worktree_root, prefix_json, tool_specs_sha256, system_sha256, created_at, updated_at)
			VALUES ('s1', '/w', '/w', '{}', 'h', 'x', 't', 't');`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v3: %v", err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	lazy := openLazy(t, dbPath, allMigrations())
	g := sqlitegraph.New(sqlitegraph.Options{DB: lazy, EnableOutbox: true})
	hits, err := g.Search(ctx, "logger", 5)
	if err != nil || len(hits) != 1 || hits[0].ID != "f1" {
		t.Fatalf("FTS not rebuilt for existing rows: (%+v, %v)", hits, err)
	}
	if rows, err := g.PendingOutbox(ctx, "", 5); err != nil || len(rows) != 1 {
		t.Fatalf("legacy outbox row must stay pending without a key: (%+v, %v)", rows, err)
	}
	if err := g.ClaimUnkeyedOutbox(ctx, "github.com/org/kode"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := g.PendingOutbox(ctx, "github.com/org/kode", 5); len(rows) != 1 {
		t.Fatalf("claimed legacy row not bound to the key: %+v", rows)
	}
	newDB, err := lazy.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rev int64
	if err := newDB.QueryRowContext(ctx, `SELECT revision FROM sessions WHERE id = 's1';`).Scan(&rev); err != nil || rev != 0 {
		t.Fatalf("existing session revision = (%d, %v), want 0", rev, err)
	}
}

func TestRecordingTheSameFactAgainReturnsTheExistingFact(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, true)

	in := memory.FactInput{Subject: "kode", Relation: "uses_logger", Object: "zap", Detail: "structured logs"}
	first, err := g.UpsertFact(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	again, err := g.UpsertFact(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID {
		t.Fatalf("second record id = %s, want the existing %s", again.ID, first.ID)
	}
	hits, err := g.Search(ctx, "zap", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("search = %d facts (%v), want 1", len(hits), err)
	}
	pending, err := g.PendingOutbox(ctx, "", 50)
	if err != nil || len(pending) != 1 {
		t.Fatalf("outbox = %d rows (%v), want 1: a repeat must not send a second episode", len(pending), err)
	}

	// A different detail is a different statement and is recorded.
	in.Detail = "json logs"
	other, err := g.UpsertFact(ctx, in)
	if err != nil || other.ID == first.ID {
		t.Fatalf("changed detail returned (%s, %v), want a new fact", other.ID, err)
	}
}
