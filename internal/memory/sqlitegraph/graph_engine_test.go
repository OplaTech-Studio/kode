package sqlitegraph_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
)

// openClockedGraph returns a graph whose clock the test moves by hand.
func openClockedGraph(t *testing.T, now *time.Time, enableOutbox bool) *sqlitegraph.Graph {
	t.Helper()
	lazy := openLazy(t, filepath.Join(t.TempDir(), "state.db"), allMigrations())
	return sqlitegraph.New(sqlitegraph.Options{
		DB:           lazy,
		EnableOutbox: enableOutbox,
		Now:          func() time.Time { return *now },
	})
}

func TestUpsertFactRefusesInvalidFactsAndCleansStoredText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	for _, tc := range []struct {
		name string
		in   memory.FactInput
		want string
	}{
		{"no subject", memory.FactInput{Relation: "uses", Object: "Redis"}, "subject is required"},
		{"no relation", memory.FactInput{Subject: "kode", Object: "Redis"}, "relation is required"},
		{"no object", memory.FactInput{Subject: "kode", Relation: "uses"}, "object is required"},
		{"blank subject", memory.FactInput{Subject: " \t\n ", Relation: "uses", Object: "Redis"}, "subject is required"},
		{"subject too long", memory.FactInput{Subject: strings.Repeat("s", 513), Relation: "uses", Object: "Redis"}, "exceeds 512 bytes"},
		{"object too long", memory.FactInput{Subject: "kode", Relation: "uses", Object: strings.Repeat("o", 513)}, "exceeds 512 bytes"},
		{"relation too long", memory.FactInput{Subject: "kode", Relation: strings.Repeat("r", 257), Object: "Redis"}, "exceeds 256 bytes"},
		{"detail too long", memory.FactInput{Subject: "kode", Relation: "uses", Object: "Redis", Detail: strings.Repeat("d", 16*1024+1)}, "exceeds 16 KiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := g.UpsertFact(ctx, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("UpsertFact(%+v) = (%+v, %v), want an error naming %q", tc.in, rec, err, tc.want)
			}
			if rec.ID != "" {
				t.Errorf("refused fact still returned a record: %+v", rec)
			}
		})
	}
	if st, err := g.Stats(ctx); err != nil || st.TotalFacts != 0 || st.Entities != 0 {
		t.Fatalf("Stats after refused facts = (%+v, %v), want an empty graph", st, err)
	}

	// Endpoints are stored on one line without control characters; a detail keeps
	// its newlines and tabs and loses everything else that is not printable.
	rec, err := g.UpsertFact(ctx, memory.FactInput{
		Subject:  "Auth\x00Gateway\nProd\t1",
		Relation: "uses_cache",
		Object:   "Session\x07Redis",
		Detail:   "line1\nline2\tcol\x07bell  ",
	})
	if err != nil {
		t.Fatalf("UpsertFact of a fact with control characters: %v", err)
	}
	if rec.Subject != "AuthGateway Prod 1" || rec.Object != "SessionRedis" {
		t.Fatalf("returned endpoints = %q -> %q, want them cleaned", rec.Subject, rec.Object)
	}
	hits, err := g.Search(ctx, "AuthGateway", 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("Search for the cleaned fact = (%+v, %v), want one hit", hits, err)
	}
	if hits[0].Subject != "AuthGateway Prod 1" || hits[0].Detail != "line1\nline2\tcolbell" {
		t.Fatalf("stored fact = %+v, want the cleaned subject and detail", hits[0])
	}
}

func TestInvalidateRefusesBadInputAndRetiresALocalFactOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, true)

	if _, err := g.Invalidate(ctx, "   ", "why"); err == nil || !strings.Contains(err.Error(), "fact id is required") {
		t.Fatalf("Invalidate with a blank id = %v, want it refused", err)
	}
	if _, err := g.Invalidate(ctx, "no-such-fact", "why"); !errors.Is(err, memory.ErrFactNotFound) {
		t.Fatalf("Invalidate of an unknown fact = %v, want ErrFactNotFound", err)
	}

	f, err := g.UpsertFact(ctx, memory.FactInput{Subject: "Auth", Relation: "uses", Object: "Redis"})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := g.Invalidate(ctx, f.ID, "moved to Valkey")
	if err != nil || queued {
		t.Fatalf("Invalidate of a local fact = (%v, %v), want a local retirement", queued, err)
	}
	rows, err := g.PendingOutbox(ctx, "", 10)
	if err != nil || len(rows) != 2 || !strings.Contains(rows[1].Message, "moved to Valkey") {
		t.Fatalf("outbox after the invalidate = (%+v, %v), want the fact then its retirement", rows, err)
	}
	// Retiring it again is not an error and queues nothing for the server.
	if queued, err := g.Invalidate(ctx, f.ID, "again"); err != nil || queued {
		t.Fatalf("second Invalidate = (%v, %v), want a no-op", queued, err)
	}
	if after, err := g.PendingOutbox(ctx, "", 10); err != nil || len(after) != len(rows) {
		t.Fatalf("second Invalidate queued a row: (%+v, %v)", after, err)
	}
	if hits, err := g.Search(ctx, "Auth", 5); err != nil || len(hits) != 0 {
		t.Fatalf("Search after the invalidate = (%+v, %v), want the fact retired", hits, err)
	}
}

func TestRecordEpisodeRefusesBlankAndOversizeContentAndTrims(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, true)

	if err := g.RecordEpisode(ctx, memory.EpisodeInput{SessionID: "s1", Content: " \n\t "}); err == nil || !strings.Contains(err.Error(), "content is required") {
		t.Fatalf("RecordEpisode with blank content = %v, want it refused", err)
	}
	if err := g.RecordEpisode(ctx, memory.EpisodeInput{Content: strings.Repeat("x", 64*1024+1)}); err == nil || !strings.Contains(err.Error(), "64 KiB") {
		t.Fatalf("RecordEpisode with oversize content = %v, want the 64 KiB limit named", err)
	}
	if rows, err := g.PendingOutbox(ctx, "", 10); err != nil || len(rows) != 0 {
		t.Fatalf("refused episodes reached the outbox: (%+v, %v)", rows, err)
	}

	if err := g.RecordEpisode(ctx, memory.EpisodeInput{SessionID: " s1 ", Content: "  migrated Redis to Valkey  "}); err != nil {
		t.Fatalf("RecordEpisode: %v", err)
	}
	rows, err := g.PendingOutbox(ctx, "", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("outbox after the episode = (%+v, %v), want one row", rows, err)
	}
	if rows[0].Message != "migrated Redis to Valkey" || rows[0].SessionID != "s1" {
		t.Fatalf("queued episode = (%q, %q), want the trimmed content and session", rows[0].Message, rows[0].SessionID)
	}
}

func TestSearchWithoutWordsReturnsRecentActiveFactsNewestFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	g := openClockedGraph(t, &now, false)

	var stored []memory.FactRecord
	for _, subject := range []string{"Api", "Web", "Worker"} {
		f, err := g.UpsertFact(ctx, memory.FactInput{Subject: subject, Relation: "owns", Object: "Queue"})
		if err != nil {
			t.Fatal(err)
		}
		stored = append(stored, f)
		now = now.Add(time.Minute)
	}
	if _, err := g.Invalidate(ctx, stored[2].ID, "decommissioned"); err != nil {
		t.Fatal(err)
	}

	hits, err := g.Search(ctx, "  \t ", 10)
	if err != nil {
		t.Fatalf("Search of a blank query: %v", err)
	}
	want := []string{stored[1].ID, stored[0].ID}
	if got := ids(hits); !slices.Equal(got, want) {
		t.Fatalf("blank query returned %v, want the two active facts newest first (%v)", got, want)
	}
	if hits[0].ValidFrom.IsZero() || !hits[0].ValidFrom.Equal(stored[1].ValidFrom) {
		t.Fatalf("recent fact valid_from = %v, want %v", hits[0].ValidFrom, stored[1].ValidFrom)
	}
	if limited, err := g.Search(ctx, "", 1); err != nil || len(limited) != 1 || limited[0].ID != stored[1].ID {
		t.Fatalf("blank query with limit 1 = (%+v, %v), want only the newest fact", limited, err)
	}
}

func TestSearchUsesTenResultsWhenNoLimitIsGiven(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	for i := range 12 {
		if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "Note", Relation: "covers", Object: fmt.Sprintf("Topic%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := g.Search(ctx, "Topic", 0)
	if err != nil {
		t.Fatalf("Search with limit 0: %v", err)
	}
	if len(hits) != 10 {
		t.Fatalf("Search with limit 0 returned %d facts, want the default 10", len(hits))
	}
	if hit := ids(hits); len(slices.Compact(slices.Clone(hit))) != 10 {
		t.Fatalf("Search returned a fact twice: %v", hit)
	}
}

func TestSearchFindsAnEntityNamedInsideAWordAndStopsAtTheLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	f, err := g.UpsertFact(ctx, memory.FactInput{Subject: "MySQLite", Relation: "stores", Object: "Data"})
	if err != nil {
		t.Fatal(err)
	}
	// No word of the fact starts with "SQL", so only the entity lookup finds it.
	hits, err := g.Search(ctx, "SQL", 1)
	if err != nil || len(hits) != 1 || hits[0].ID != f.ID {
		t.Fatalf("Search(SQL, 1) = (%+v, %v), want the MySQLite fact", hits, err)
	}
}

func TestSearchOfWordsTooShortToIndexFindsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "uses", Object: "SQLite"}); err != nil {
		t.Fatal(err)
	}
	if hits, err := g.Search(ctx, "kode", 5); err != nil || len(hits) != 1 {
		t.Fatalf("Search(kode) = (%+v, %v), want the stored fact", hits, err)
	}
	for _, q := range []string{"a", "x y", "AND OR NOT NEAR", " a b "} {
		hits, err := g.Search(ctx, q, 5)
		if err != nil || len(hits) != 0 {
			t.Errorf("Search(%q) = (%+v, %v), want no search words and no hit", q, hits, err)
		}
	}
}

func TestSearchKeepsWorkingWhenTheQueryHasManyWords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	f, err := g.UpsertFact(ctx, memory.FactInput{Subject: "Target", Relation: "runs_on", Object: "Linux"})
	if err != nil {
		t.Fatal(err)
	}
	words := []string{"target", "Target"}
	for i := range 40 {
		words = append(words, fmt.Sprintf("filler%d", i))
	}
	hits, err := g.Search(ctx, strings.Join(words, " "), 5)
	if err != nil || !slices.Contains(ids(hits), f.ID) {
		t.Fatalf("Search of 42 words = (%+v, %v), want the Target fact found", hits, err)
	}
}

func TestOutboxRefusesEntriesThatCannotBeSent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lazy := openLazy(t, filepath.Join(t.TempDir(), "state.db"), allMigrations())
	g := sqlitegraph.New(sqlitegraph.Options{DB: lazy, EnableOutbox: true})
	if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "keeps", Object: "Notes"}); err != nil {
		t.Fatal(err)
	}
	db, err := lazy.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	broken := []struct {
		op, payload, reason string
	}{
		{memory.OutboxOpAddEpisode, `{"message":"   "}`, "empty episode message"},
		{memory.OutboxOpInvalidateEdge, `{"reason":"stale"}`, "missing edge uuid"},
		{"rewrite_everything", `{}`, `unknown outbox op "rewrite_everything"`},
	}
	for _, bad := range broken {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO mem_sync_outbox (job_id, op, payload_json, created_at, remote_repo_key) VALUES (?, ?, ?, ?, '');`,
			memory.NewUUIDv7(), bad.op, bad.payload, "2026-12-15T00:00:00Z"); err != nil {
			t.Fatalf("seed %s row: %v", bad.op, err)
		}
	}

	pending, err := g.PendingOutbox(ctx, "", 10)
	if err != nil || len(pending) != 1 || !strings.Contains(pending[0].Message, "Notes") {
		t.Fatalf("PendingOutbox = (%+v, %v), want only the one sendable row", pending, err)
	}
	st, err := g.Stats(ctx)
	if err != nil || st.DeadLetter != 3 || st.OutboxPending != 1 {
		t.Fatalf("Stats = (%+v, %v), want 3 dead-lettered and 1 still pending", st, err)
	}
	reasons := map[string]string{}
	rows, err := db.QueryContext(ctx, `SELECT op, last_error FROM mem_sync_outbox WHERE state = 'dead';`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var op, reason string
		if err := rows.Scan(&op, &reason); err != nil {
			t.Fatal(err)
		}
		reasons[op] = reason
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range broken {
		if got := reasons[bad.op]; !strings.Contains(got, bad.reason) {
			t.Errorf("dead-letter reason for %s = %q, want it to mention %q", bad.op, got, bad.reason)
		}
	}
}

func TestPendingOutboxDefaultsToOneBatchInFIFOOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, true)

	for _, object := range []string{"First", "Second"} {
		if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "keeps", Object: object}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := g.PendingOutbox(ctx, "", 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("PendingOutbox with limit 0 = (%+v, %v), want both rows", rows, err)
	}
	if rows[0].Seq >= rows[1].Seq || !strings.Contains(rows[0].Message, "First") || !strings.Contains(rows[1].Message, "Second") {
		t.Fatalf("outbox = %+v, want the first fact before the second", rows)
	}
	if rows[0].CreatedAt.IsZero() {
		t.Errorf("outbox row created at %v, want the stored time", rows[0].CreatedAt)
	}
	if one, err := g.PendingOutbox(ctx, "", 1); err != nil || len(one) != 1 || one[0].Seq != rows[0].Seq {
		t.Fatalf("PendingOutbox with limit 1 = (%+v, %v), want only the oldest row", one, err)
	}
}

func TestClaimUnkeyedOutboxNeedsAKeyAndSkipsDeadRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lazy := openLazy(t, filepath.Join(t.TempDir(), "state.db"), allMigrations())
	g := sqlitegraph.New(sqlitegraph.Options{DB: lazy, EnableOutbox: true})
	if err := g.RecordEpisode(ctx, memory.EpisodeInput{Content: "unkeyed episode"}); err != nil {
		t.Fatal(err)
	}
	if err := g.RecordEpisode(ctx, memory.EpisodeInput{Content: "will be dead"}); err != nil {
		t.Fatal(err)
	}
	rows, err := g.PendingOutbox(ctx, "", 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("PendingOutbox = (%+v, %v), want the two unkeyed rows", rows, err)
	}
	if err := g.DeadLetterOutbox(ctx, rows[1].Seq, "rejected"); err != nil {
		t.Fatal(err)
	}

	if err := g.ClaimUnkeyedOutbox(ctx, "   "); err != nil {
		t.Fatalf("ClaimUnkeyedOutbox without a key: %v", err)
	}
	if claimed, err := g.PendingOutbox(ctx, "github.com/org/kode", 10); err != nil || len(claimed) != 0 {
		t.Fatalf("rows bound without a key: (%+v, %v)", claimed, err)
	}
	if err := g.ClaimUnkeyedOutbox(ctx, "github.com/org/kode"); err != nil {
		t.Fatal(err)
	}
	claimed, err := g.PendingOutbox(ctx, "github.com/org/kode", 10)
	if err != nil || len(claimed) != 1 || claimed[0].Message != "unkeyed episode" {
		t.Fatalf("claimed rows = (%+v, %v), want the one pending episode", claimed, err)
	}
	if left, err := g.PendingOutbox(ctx, "", 10); err != nil || len(left) != 0 {
		t.Fatalf("rows left unkeyed after the claim: (%+v, %v)", left, err)
	}
	db, err := lazy.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var deadUnkeyed int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM mem_sync_outbox WHERE state = 'dead' AND remote_repo_key = '';`).Scan(&deadUnkeyed); err != nil || deadUnkeyed != 1 {
		t.Fatalf("dead rows without a key = (%d, %v), want the dead letter left alone", deadUnkeyed, err)
	}
}

func TestSupersedingAnInvalidatedFactNamesWhyItCannotBeUsed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	if _, err := g.UpsertFact(ctx, memory.FactInput{
		Subject: "DBHost", Relation: "is", Object: "alpha-host", SupersedesID: "no-such-fact",
	}); !errors.Is(err, memory.ErrFactNotFound) {
		t.Fatalf("superseding an unknown fact = %v, want ErrFactNotFound", err)
	}
	if st, err := g.Stats(ctx); err != nil || st.TotalFacts != 0 {
		t.Fatalf("a refused supersede stored a fact: (%+v, %v)", st, err)
	}

	plain, err := g.UpsertFact(ctx, memory.FactInput{Subject: "DBHost", Relation: "is", Object: "alpha-host"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Invalidate(ctx, plain.ID, ""); err != nil {
		t.Fatal(err)
	}
	_, err = g.UpsertFact(ctx, memory.FactInput{Subject: "DBHost", Relation: "is", Object: "beta-host", SupersedesID: plain.ID})
	if !errors.Is(err, memory.ErrFactInactive) || !strings.Contains(err.Error(), "was already invalidated") ||
		strings.Contains(err.Error(), "was already invalidated (") {
		t.Fatalf("superseding a fact retired without a reason = %v, want an unqualified invalidated message", err)
	}

	noted, err := g.UpsertFact(ctx, memory.FactInput{Subject: "DBHost", Relation: "is", Object: "gamma-host"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Invalidate(ctx, noted.ID, "retired in Q4"); err != nil {
		t.Fatal(err)
	}
	_, err = g.UpsertFact(ctx, memory.FactInput{Subject: "DBHost", Relation: "is", Object: "delta-host", SupersedesID: noted.ID})
	if !errors.Is(err, memory.ErrFactInactive) || !strings.Contains(err.Error(), "retired in Q4") {
		t.Fatalf("superseding a fact retired with a reason = %v, want the reason named", err)
	}
	if hits, err := g.Search(ctx, "DBHost", 10); err != nil || len(hits) != 0 {
		t.Fatalf("failed supersedes left active facts: (%+v, %v)", hits, err)
	}
}

func TestMirroredServerFactsAreSanitisedAndNeverReplaceALocalFact(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	local, err := g.UpsertFact(ctx, memory.FactInput{Subject: "Widget", Relation: "is", Object: "Local", Detail: "authored here"})
	if err != nil {
		t.Fatal(err)
	}
	err = g.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true},
		[]memory.ServerFact{
			{Source: "NoUUID", Target: "Kafka"},
			{UUID: "edge-nosrc", Source: "   ", Target: "Kafka"},
			{UUID: "edge-notgt", Source: "Svc", Target: "  "},
			{UUID: "edge-noise", Source: "\x01\x02", Target: "Kafka"},
			{UUID: "edge-rel", Source: "Svc", Relation: "\x07", Target: "Kafka", Fact: "Svc talks Kafka"},
			{UUID: local.ID, Source: "Mirror", Target: "Rewrite", Fact: "overwritten by the mirror"},
		})
	if err != nil {
		t.Fatalf("ApplySnapshotPage: %v", err)
	}

	st, err := g.Stats(ctx)
	if err != nil || st.TotalFacts != 2 || st.ServerFacts != 1 || st.LocalFacts != 1 || st.Entities != 4 {
		t.Fatalf("Stats = (%+v, %v), want the local fact and one mirrored edge", st, err)
	}
	hits, err := g.Search(ctx, "Kafka", 5)
	if err != nil || len(hits) != 1 || hits[0].ID != "edge-rel" || hits[0].Relation != "RELATES_TO" || hits[0].Origin != memory.OriginServer {
		t.Fatalf("mirrored edge = (%+v, %v), want it stored with the fallback relation", hits, err)
	}
	if hits, err := g.Search(ctx, "Rewrite", 5); err != nil || len(hits) != 0 {
		t.Fatalf("a server edge rewrote a local fact: (%+v, %v)", hits, err)
	}
	if hits, err := g.Search(ctx, "Widget", 5); err != nil || len(hits) != 1 || hits[0].ID != local.ID || hits[0].Detail != "authored here" {
		t.Fatalf("local fact after the mirror page = (%+v, %v), want it untouched", hits, err)
	}
}

func TestFeedBatchDeletesAndUpdatesOnlyMirroredFacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	local, err := g.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "keeps", Object: "Notes"})
	if err != nil {
		t.Fatal(err)
	}
	err = g.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true},
		[]memory.ServerFact{
			{UUID: "edge-1", Source: "SvcA", Relation: "USES", Target: "Kafka", Fact: "SvcA uses Kafka"},
			{UUID: "edge-2", Source: "SvcB", Relation: "USES", Target: "NATS", Fact: "SvcB uses NATS"},
		})
	if err != nil {
		t.Fatal(err)
	}

	err = g.ApplyFeedBatch(ctx,
		memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true, AfterSeq: 42},
		[]memory.FeedChange{
			{Seq: 40, Op: "delete", UUID: "edge-1"},
			{Seq: 41, Op: "delete"},
			{Seq: 41, Op: "reindex"},
			{Seq: 42, Op: "upsert", Fact: &memory.ServerFact{
				UUID: "edge-2", Source: "SvcB", Relation: "USES", Target: "NATS", Fact: "SvcB moved NATS to JetStream",
			}},
		})
	if err != nil {
		t.Fatalf("ApplyFeedBatch: %v", err)
	}

	if hits, err := g.Search(ctx, "Kafka", 5); err != nil || len(hits) != 0 {
		t.Fatalf("deleted server fact still found: (%+v, %v)", hits, err)
	}
	hits, err := g.Search(ctx, "JetStream", 5)
	if err != nil || len(hits) != 1 || hits[0].ID != "edge-2" || hits[0].Origin != memory.OriginServer {
		t.Fatalf("upserted server fact = (%+v, %v), want edge-2 with its new text", hits, err)
	}
	if hits, err := g.Search(ctx, "Notes", 5); err != nil || len(hits) != 1 || hits[0].ID != local.ID {
		t.Fatalf("local fact after the feed batch = (%+v, %v), want it untouched", hits, err)
	}
	cur, found, err := g.LoadCursor(ctx, "k")
	if err != nil || !found || cur.AfterSeq != 42 || cur.ProjectID != "p" || !cur.SnapshotDone {
		t.Fatalf("cursor after the batch = (%+v, %v, %v), want the batch position 42", cur, found, err)
	}
}

func TestLoadCursorRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	if cur, found, err := g.LoadCursor(ctx, "github.com/org/kode"); err != nil || found || cur != (memory.SyncCursor{}) {
		t.Fatalf("LoadCursor before any pull = (%+v, %v, %v), want not found", cur, found, err)
	}
	want := memory.SyncCursor{
		RemoteRepoKey:  "github.com/org/kode",
		ProjectID:      "kode-1234",
		ServerURL:      "https://kode.example",
		SnapshotDone:   true,
		SnapshotCursor: "page-7",
		AfterSeq:       10,
	}
	if err := g.ApplySnapshotPage(ctx, want, nil); err != nil {
		t.Fatalf("ApplySnapshotPage: %v", err)
	}
	cur, found, err := g.LoadCursor(ctx, want.RemoteRepoKey)
	if err != nil || !found || cur != want {
		t.Fatalf("LoadCursor = (%+v, %v, %v), want %+v", cur, found, err, want)
	}
	want.SnapshotDone = false
	want.AfterSeq = 25
	if err := g.ApplySnapshotPage(ctx, want, nil); err != nil {
		t.Fatalf("ApplySnapshotPage update: %v", err)
	}
	cur, found, err = g.LoadCursor(ctx, want.RemoteRepoKey)
	if err != nil || !found || cur != want {
		t.Fatalf("LoadCursor after the update = (%+v, %v, %v), want %+v", cur, found, err, want)
	}
	if other, found, err := g.LoadCursor(ctx, "github.com/org/other"); err != nil || found || other != (memory.SyncCursor{}) {
		t.Fatalf("LoadCursor of another repository = (%+v, %v, %v), want not found", other, found, err)
	}
}

func TestPurgeServerFactsKeepsLocalFactsAndForgetsTheCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := openTestGraph(t, false)

	local, err := g.UpsertFact(ctx, memory.FactInput{Subject: "KodeCLI", Relation: "written_in", Object: "Go"})
	if err != nil {
		t.Fatal(err)
	}
	err = g.ApplySnapshotPage(ctx,
		memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true, AfterSeq: 3},
		[]memory.ServerFact{{UUID: "edge-1", Source: "MemoryZone", Target: "Neo4j", Fact: "MemoryZone uses Neo4j"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.PurgeServerFacts(ctx); err != nil {
		t.Fatalf("PurgeServerFacts: %v", err)
	}
	if hits, err := g.Search(ctx, "Neo4j", 5); err != nil || len(hits) != 0 {
		t.Fatalf("mirrored facts after the purge = (%+v, %v), want none", hits, err)
	}
	if hits, err := g.Search(ctx, "KodeCLI", 5); err != nil || len(hits) != 1 || hits[0].ID != local.ID {
		t.Fatalf("local fact after the purge = (%+v, %v), want it kept", hits, err)
	}
	if cur, found, err := g.LoadCursor(ctx, "k"); err != nil || found || cur != (memory.SyncCursor{}) {
		t.Fatalf("cursor after the purge = (%+v, %v, %v), want it forgotten", cur, found, err)
	}
	st, err := g.Stats(ctx)
	if err != nil || st.TotalFacts != 1 || st.ServerFacts != 0 || !st.LastPull.IsZero() {
		t.Fatalf("Stats after the purge = (%+v, %v), want only the local fact", st, err)
	}
}

// A server that was restored from a backup hears again what is over, not only what
// holds. What ended before any server had it stays here.
func TestAfterAPurgeEndedFactsAreSentAgain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := openTestGraph(t, false)
	ids := map[string]string{}
	add := func(name string) {
		t.Helper()
		f, err := g.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "knows", Object: name})
		if err != nil {
			t.Fatal(err)
		}
		ids[f.ID] = name
	}
	send := func() (names []string) {
		t.Helper()
		facts, err := g.UnsentFacts(ctx, "", 10)
		if err == nil {
			err = g.FactsSent(ctx, facts)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range facts {
			name := ids[f.UUID]
			if f.InvalidAt != nil {
				name += " is over"
			}
			names = append(names, name)
		}
		return names
	}
	end := func(name string) {
		t.Helper()
		for id, n := range ids {
			if n == name {
				if _, err := g.Invalidate(ctx, id, "it was wrong"); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	add("never sent")
	end("never sent")
	add("holds")
	add("taken back")
	send()
	end("taken back")
	if got := send(); !slices.Equal(got, []string{"taken back is over"}) {
		t.Fatalf("sent %q", got)
	}
	if err := g.PurgeServerFacts(ctx); err != nil {
		t.Fatal(err)
	}
	if got := send(); !slices.Equal(got, []string{"holds", "taken back is over"}) {
		t.Errorf("after the purge the server gets %q", got)
	}
}

func TestOutboxStopsQueueingWhenSyncIsSwitchedOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lazy := openLazy(t, filepath.Join(t.TempDir(), "state.db"), allMigrations())
	keys := &keyBox{key: "github.com/org/kode"}
	g := sqlitegraph.New(sqlitegraph.Options{DB: lazy, EnableOutbox: true, OutboxKey: keys.get})

	for _, step := range []struct {
		name    string
		enabled bool
		object  string
		want    int
	}{
		{"sync on", true, "Notes", 1},
		{"sync off after a config reload", false, "Plans", 1},
		{"sync on again", true, "Drafts", 2},
	} {
		g.SetOutboxEnabled(step.enabled)
		if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "keeps", Object: step.object}); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		rows, err := g.PendingOutbox(ctx, keys.get(ctx), 10)
		if err != nil || len(rows) != step.want {
			t.Fatalf("%s: outbox = (%+v, %v), want %d rows", step.name, rows, err, step.want)
		}
	}
	// What was written with sync off is still a local fact; it just never left.
	hits, err := g.Search(ctx, "Plans", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	stored := false
	for _, h := range hits {
		stored = stored || h.Object == "Plans"
	}
	if !stored {
		t.Fatalf("the fact written while sync was off is missing from %+v", hits)
	}
}

func TestGraphWithoutAUsableDatabaseRefusesEveryCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	closed := openLazy(t, filepath.Join(t.TempDir(), "state.db"), allMigrations())
	if _, err := closed.DB(ctx); err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	graphs := map[string]*sqlitegraph.Graph{
		"no database provider": sqlitegraph.New(sqlitegraph.Options{EnableOutbox: true}),
		"closed database":      sqlitegraph.New(sqlitegraph.Options{DB: closed, EnableOutbox: true}),
	}
	calls := []struct {
		name string
		call func(*sqlitegraph.Graph) error
	}{
		{"UpsertFact", func(g *sqlitegraph.Graph) error {
			_, err := g.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "uses", Object: "Redis"})
			return err
		}},
		{"Invalidate", func(g *sqlitegraph.Graph) error { _, err := g.Invalidate(ctx, "fact-1", "why"); return err }},
		{"RecordEpisode", func(g *sqlitegraph.Graph) error { return g.RecordEpisode(ctx, memory.EpisodeInput{Content: "note"}) }},
		{"Search", func(g *sqlitegraph.Graph) error { _, err := g.Search(ctx, "kode", 5); return err }},
		{"PendingOutbox", func(g *sqlitegraph.Graph) error { _, err := g.PendingOutbox(ctx, "", 5); return err }},
		{"AckOutbox", func(g *sqlitegraph.Graph) error { return g.AckOutbox(ctx, 1) }},
		{"DeadLetterOutbox", func(g *sqlitegraph.Graph) error { return g.DeadLetterOutbox(ctx, 1, "why") }},
		{"ClaimUnkeyedOutbox", func(g *sqlitegraph.Graph) error { return g.ClaimUnkeyedOutbox(ctx, "github.com/org/kode") }},
		{"CountOutboxForOtherKeys", func(g *sqlitegraph.Graph) error { _, err := g.CountOutboxForOtherKeys(ctx, "k"); return err }},
		{"DropOutboxForOtherKeys", func(g *sqlitegraph.Graph) error { return g.DropOutboxForOtherKeys(ctx, "k") }},
		{"LoadCursor", func(g *sqlitegraph.Graph) error { _, _, err := g.LoadCursor(ctx, "k"); return err }},
		{"ApplySnapshotPage", func(g *sqlitegraph.Graph) error {
			return g.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k"},
				[]memory.ServerFact{{UUID: "e1", Source: "A", Target: "B"}})
		}},
		{"ApplyFeedBatch", func(g *sqlitegraph.Graph) error {
			return g.ApplyFeedBatch(ctx, memory.SyncCursor{RemoteRepoKey: "k"}, []memory.FeedChange{{Seq: 1, Op: "reset"}})
		}},
		{"PurgeServerFacts", func(g *sqlitegraph.Graph) error { return g.PurgeServerFacts(ctx) }},
		{"Stats", func(g *sqlitegraph.Graph) error { _, err := g.Stats(ctx); return err }},
	}
	for name, g := range graphs {
		for _, c := range calls {
			if err := c.call(g); err == nil {
				t.Errorf("%s: %s reported no error", name, c.name)
			}
		}
	}
}

func TestUnmigratedDatabaseIsReportedAsAnErrorNotAsAnEmptyAnswer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lazy := openLazy(t, filepath.Join(t.TempDir(), "state.db"), codeindex.Migrations())
	g := sqlitegraph.New(sqlitegraph.Options{DB: lazy, EnableOutbox: true})

	var succeeded []string
	note := func(name string, err error) {
		if err == nil {
			succeeded = append(succeeded, name)
		}
	}
	_, err := g.UpsertFact(ctx, memory.FactInput{Subject: "Widget", Relation: "uses", Object: "Cache"})
	note("UpsertFact", err)
	_, err = g.Invalidate(ctx, "fact-1", "why")
	note("Invalidate", err)
	note("RecordEpisode", g.RecordEpisode(ctx, memory.EpisodeInput{Content: "note"}))
	hits, err := g.Search(ctx, "Widget", 5)
	note("Search", err)
	if err != nil && len(hits) != 0 {
		t.Errorf("Search of an unreadable database returned both facts and an error: %+v", hits)
	}
	_, err = g.Search(ctx, "", 5)
	note("Search recent", err)
	_, err = g.PendingOutbox(ctx, "", 5)
	note("PendingOutbox", err)
	note("AckOutbox", g.AckOutbox(ctx, 1))
	note("DeadLetterOutbox", g.DeadLetterOutbox(ctx, 1, "why"))
	note("ClaimUnkeyedOutbox", g.ClaimUnkeyedOutbox(ctx, "github.com/org/kode"))
	_, err = g.CountOutboxForOtherKeys(ctx, "k")
	note("CountOutboxForOtherKeys", err)
	note("DropOutboxForOtherKeys", g.DropOutboxForOtherKeys(ctx, "k"))
	_, _, err = g.LoadCursor(ctx, "k")
	note("LoadCursor", err)
	note("ApplySnapshotPage", g.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k"},
		[]memory.ServerFact{{UUID: "e1", Source: "A", Target: "B"}}))
	note("ApplySnapshotPage without facts", g.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k"}, nil))
	note("ApplyFeedBatch empty", g.ApplyFeedBatch(ctx, memory.SyncCursor{RemoteRepoKey: "k"}, nil))
	note("ApplyFeedBatch reset", g.ApplyFeedBatch(ctx, memory.SyncCursor{RemoteRepoKey: "k"},
		[]memory.FeedChange{{Seq: 1, Op: "reset"}}))
	note("ApplyFeedBatch delete", g.ApplyFeedBatch(ctx, memory.SyncCursor{RemoteRepoKey: "k"},
		[]memory.FeedChange{{Seq: 2, Op: "delete", UUID: "e1"}}))
	note("ApplyFeedBatch upsert", g.ApplyFeedBatch(ctx, memory.SyncCursor{RemoteRepoKey: "k"},
		[]memory.FeedChange{{Seq: 3, Op: "upsert", Fact: &memory.ServerFact{UUID: "e2", Source: "A", Target: "B"}}}))
	note("PurgeServerFacts", g.PurgeServerFacts(ctx))
	_, err = g.Stats(ctx)
	note("Stats", err)

	if len(succeeded) > 0 {
		t.Fatalf("operations on a database without the memory tables reported success: %s", strings.Join(succeeded, ", "))
	}
}
