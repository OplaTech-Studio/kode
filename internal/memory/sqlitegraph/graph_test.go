package sqlitegraph_test

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

var uuidV7Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func openTestGraph(t *testing.T, enableOutbox bool) *sqlitegraph.Graph {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	allMigrations := append(slices.Clone(codeindex.Migrations()), memory.Migrations()...)
	lazy := sqlite.NewLazy(dbPath, allMigrations)
	t.Cleanup(func() { _ = lazy.Close() })

	return sqlitegraph.New(sqlitegraph.Options{
		DB:           lazy,
		EnableOutbox: enableOutbox,
	})
}

func TestUUIDv7FormatAndMonotonicOrdering(t *testing.T) {
	t.Parallel()

	prev := ""
	for i := range 64 {
		id := memory.NewUUIDv7()
		if !uuidV7Re.MatchString(id) {
			t.Fatalf("UUIDv7 #%d = %q does not match RFC 9562 v7 format", i, id)
		}
		if id <= prev {
			t.Fatalf("UUIDv7 #%d = %q not strictly greater than previous %q", i, id, prev)
		}
		prev = id
	}
}

func TestTemporalGraphSupersedesTwoHopJoinAndAdversarialFTS5(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	g := openTestGraph(t, true)

	// Hop 1: AuthGateway -> uses_cache -> SessionRedis
	f1, err := g.UpsertFact(ctx, memory.FactInput{
		Subject:  "AuthGateway",
		Relation: "uses_cache",
		Object:   "SessionRedis",
		Detail:   "stores short-lived session tokens",
	})
	if err != nil {
		t.Fatalf("UpsertFact f1: %v", err)
	}
	if !uuidV7Re.MatchString(f1.ID) || f1.Origin != memory.OriginLocal || f1.InvalidatedAt != nil {
		t.Fatalf("unexpected f1 metadata: %+v", f1)
	}

	// Hop 2: SessionRedis -> hosted_in -> eu-west-cluster-1
	f2, err := g.UpsertFact(ctx, memory.FactInput{
		Subject:  "SessionRedis",
		Relation: "hosted_in",
		Object:   "eu-west-cluster-1",
		Detail:   "primary redis deployment",
	})
	if err != nil {
		t.Fatalf("UpsertFact f2: %v", err)
	}

	// Searching "AuthGateway" MUST surface both f1 (direct/1-hop) AND f2 (2-hop join through SessionRedis).
	hits, err := g.Search(ctx, "AuthGateway", 10)
	if err != nil {
		t.Fatalf("Search AuthGateway: %v", err)
	}
	var hitIDs []string
	for _, h := range hits {
		hitIDs = append(hitIDs, h.ID)
	}
	if !slices.Contains(hitIDs, f1.ID) || !slices.Contains(hitIDs, f2.ID) {
		t.Fatalf("expected 2-hop join to return both f1 and f2, got %+v", hits)
	}

	// Supersede f2 with f3 (SessionRedis migrated to ap-southeast-cluster-2).
	f3, err := g.UpsertFact(ctx, memory.FactInput{
		Subject:      "SessionRedis",
		Relation:     "hosted_in",
		Object:       "ap-southeast-cluster-2",
		Detail:       "migrated redis deployment",
		SupersedesID: f2.ID,
	})
	if err != nil {
		t.Fatalf("UpsertFact f3 superseding f2: %v", err)
	}

	afterSupersede, err := g.Search(ctx, "AuthGateway", 10)
	if err != nil {
		t.Fatalf("Search after supersede: %v", err)
	}
	var afterIDs []string
	for _, h := range afterSupersede {
		afterIDs = append(afterIDs, h.ID)
	}
	if slices.Contains(afterIDs, f2.ID) {
		t.Fatalf("superseded fact f2 must be excluded from active search, got %+v", afterSupersede)
	}
	if !slices.Contains(afterIDs, f1.ID) || !slices.Contains(afterIDs, f3.ID) {
		t.Fatalf("expected f1 and f3 active after supersede, got %+v", afterSupersede)
	}

	// Adversarial FTS5 operators/unbalanced quotes must never cause a SQLite syntax error.
	advHits, err := g.Search(ctx, `"SessionRedis: AND OR NOT NEAR/2 * ^ ()`, 5)
	if err != nil || len(advHits) == 0 {
		t.Fatalf("Search with adversarial FTS5 punctuation = (%+v, %v)", advHits, err)
	}

	// RecordEpisode + outbox FIFO verification: 3 UpsertFact + 1 Invalidate + 1 RecordEpisode = 5 outbox entries.
	if _, err := g.Invalidate(ctx, f1.ID, "retired AuthGateway"); err != nil {
		t.Fatalf("Invalidate f1: %v", err)
	}
	if err := g.RecordEpisode(ctx, memory.EpisodeInput{
		SessionID: "sess-1",
		Content:   "Completed Redis migration summary.",
	}); err != nil {
		t.Fatalf("RecordEpisode: %v", err)
	}

	outbox, err := g.PendingOutbox(ctx, "", 20)
	if err != nil {
		t.Fatalf("PendingOutbox: %v", err)
	}
	if len(outbox) != 5 {
		t.Fatalf("len(PendingOutbox) = %d, want 5", len(outbox))
	}
	for i, item := range outbox {
		if !uuidV7Re.MatchString(item.JobID) {
			t.Errorf("outbox[%d].JobID = %q is not a valid UUIDv7", i, item.JobID)
		}
		if i > 0 && item.Seq <= outbox[i-1].Seq {
			t.Errorf("outbox not strictly FIFO ordered: %d after %d", item.Seq, outbox[i-1].Seq)
		}
	}
}

func TestServerFactsAreReadOnlyLocallyAndIsolatedFromServerReset(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	g := openTestGraph(t, false)

	localFact, err := g.UpsertFact(ctx, memory.FactInput{
		Subject:  "KodeCLI",
		Relation: "written_in",
		Object:   "Go",
		Detail:   "single static CLI binary",
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	err = g.ApplySnapshotPage(ctx, memory.SyncCursor{
		RemoteRepoKey: "github.com/org/kode",
		ProjectID:     "kode-1234",
		SnapshotDone:  true,
		AfterSeq:      10,
	}, []memory.ServerFact{
		{
			UUID:     "srv-edge-1",
			Source:   "MemoryZone",
			Relation: "STORES_GRAPH_IN",
			Target:   "Neo4j",
			Fact:     "MemoryZone stores temporal graph edges in Neo4j",
			ValidAt:  now,
		},
	})
	if err != nil {
		t.Fatalf("ApplySnapshotPage: %v", err)
	}

	// Server fact appears in local Search with Origin == OriginServer.
	hits, err := g.Search(ctx, "Neo4j", 5)
	if err != nil || len(hits) != 1 || hits[0].ID != "srv-edge-1" || hits[0].Origin != memory.OriginServer {
		t.Fatalf("expected read-only server fact in Search, got (%+v, %v)", hits, err)
	}

	// Local Invalidate and SupersedesID MUST reject origin='server' facts.
	if _, err := g.Invalidate(ctx, "srv-edge-1", "attempt local override"); !errors.Is(err, memory.ErrReadOnlyFact) {
		t.Fatalf("Invalidate server fact err = %v, want ErrReadOnlyFact", err)
	}
	if _, err := g.UpsertFact(ctx, memory.FactInput{
		Subject:      "MemoryZone",
		Relation:     "STORES_GRAPH_IN",
		Object:       "SQLite",
		SupersedesID: "srv-edge-1",
	}); !errors.Is(err, memory.ErrReadOnlyFact) {
		t.Fatalf("Supersede server fact err = %v, want ErrReadOnlyFact", err)
	}

	// A server "reset" event clears all origin='server' facts, and leaves alone the local one that never went there.
	err = g.ApplyFeedBatch(ctx, memory.SyncCursor{
		RemoteRepoKey: "github.com/org/kode",
		ProjectID:     "kode-1234",
		SnapshotDone:  true,
		AfterSeq:      11,
	}, []memory.FeedChange{
		{Seq: 11, Op: "reset"},
	})
	if err != nil {
		t.Fatalf("ApplyFeedBatch reset: %v", err)
	}

	if srvHits, _ := g.Search(ctx, "Neo4j", 5); len(srvHits) != 0 {
		t.Fatalf("expected server fact cleared by reset, got %+v", srvHits)
	}
	locHits, err := g.Search(ctx, "KodeCLI", 5)
	if err != nil || len(locHits) != 1 || locHits[0].ID != localFact.ID {
		t.Fatalf("a reset must not touch a fact the server never had, got (%+v, %v)", locHits, err)
	}
}
