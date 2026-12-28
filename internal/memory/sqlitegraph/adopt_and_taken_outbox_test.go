package sqlitegraph_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
)

func openKeyedGraph(t *testing.T, key *string) *sqlitegraph.Graph {
	t.Helper()
	lazy := openLazy(t, filepath.Join(t.TempDir(), "state.db"), allMigrations())
	return sqlitegraph.New(sqlitegraph.Options{
		DB:           lazy,
		EnableOutbox: true,
		OutboxKey:    func(context.Context) string { return *key },
	})
}

func TestAdoptServerFactsMovesWhatOldKeyHadAndLeavesOtherKeys(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	key := "old-key"
	g := openKeyedGraph(t, &key)

	cursor := memory.SyncCursor{RemoteRepoKey: "old-key", ProjectID: "p", SnapshotDone: true}
	if err := g.ApplySnapshotPage(ctx, cursor, []memory.ServerFact{{
		UUID: "edge-old", Source: "Svc", Relation: "USES", Target: "Kafka", Fact: "Svc uses Kafka",
	}}); err != nil {
		t.Fatal(err)
	}
	unsentOld := saveFact(t, g, memory.FactInput{Subject: "Old", Relation: "wants", Object: "kept unsent"})
	sentOld := saveFact(t, g, memory.FactInput{Subject: "Old", Relation: "had", Object: "sent before"})
	if err := g.FactsSent(ctx, []memory.ServerFact{{UUID: sentOld.ID}}); err != nil {
		t.Fatal(err)
	}
	key = "third-key"
	third := saveFact(t, g, memory.FactInput{Subject: "Third", Relation: "stays", Object: "put"})
	key = "old-key"

	if err := g.AdoptServerFacts(ctx, "old-key", "new-key"); err != nil {
		t.Fatalf("AdoptServerFacts: %v", err)
	}

	adoptedServerID := memory.DerivedUUID("new-key\nedge-old")
	adoptedSentID := memory.DerivedUUID("new-key\n" + sentOld.ID)
	facts, err := g.FactsByID(ctx, []string{"edge-old", adoptedServerID, sentOld.ID, adoptedSentID, unsentOld.ID, third.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, stillOld := facts["edge-old"]; stillOld {
		t.Error("the server fact kept its old id")
	}
	if got, ok := facts[adoptedServerID]; !ok || got.Origin != memory.OriginLocal || got.Subject != "Svc" {
		t.Errorf("adopted server fact = %+v, %v", got, ok)
	}
	if _, stillOld := facts[sentOld.ID]; stillOld {
		t.Error("the sent local fact kept its old id")
	}
	if got, ok := facts[adoptedSentID]; !ok || got.Origin != memory.OriginLocal {
		t.Errorf("re-id local sent fact = %+v, %v", got, ok)
	}
	if got, ok := facts[unsentOld.ID]; !ok || got.Object != "kept unsent" {
		t.Errorf("unsent local fact = %+v, %v", got, ok)
	}

	if rows, err := g.PendingOutbox(ctx, "old-key", 20); err != nil || len(rows) != 0 {
		t.Errorf("outbox still under the old key = %+v, %v", rows, err)
	}
	if rows, err := g.PendingOutbox(ctx, "third-key", 20); err != nil || len(rows) != 1 || !strings.Contains(rows[0].Message, "Third") {
		t.Errorf("third key outbox = %+v, %v; want its own row", rows, err)
	}
	if rows, err := g.PendingOutbox(ctx, "new-key", 20); err != nil || len(rows) == 0 {
		t.Fatalf("new key outbox = %+v, %v; want the moved rows", rows, err)
	}
	var unsentIDs []string
	unsentFacts, err := g.UnsentFacts(ctx, "new-key", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range unsentFacts {
		unsentIDs = append(unsentIDs, f.UUID)
	}
	for _, want := range []string{adoptedServerID, adoptedSentID, unsentOld.ID} {
		if !slices.Contains(unsentIDs, want) {
			t.Errorf("new key unsent facts = %v, missing %s", unsentIDs, want)
		}
	}
	if slices.Contains(unsentIDs, third.ID) {
		t.Errorf("new key unsent facts include the third key's fact: %v", unsentIDs)
	}

	if err := g.AdoptServerFacts(ctx, "old-key", "new-key"); err != nil {
		t.Fatalf("second AdoptServerFacts: %v", err)
	}
	if again, err := g.FactsByID(ctx, []string{adoptedServerID}); err != nil || again[adoptedServerID].ID != adoptedServerID {
		t.Errorf("second adoption changed the fact: %+v, %v", again, err)
	}
}

func TestOutboxTakenFailedAndResentLifecycle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	g := openTestGraph(t, true)
	f := saveFact(t, g, memory.FactInput{Subject: "Queue", Relation: "uses", Object: "Redis"})
	rows, err := g.PendingOutbox(ctx, "", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending outbox = %+v, %v", rows, err)
	}
	seq := rows[0].Seq
	if err := g.MarkOutboxTaken(ctx, seq); err != nil {
		t.Fatal(err)
	}
	pending, err := g.PendingOutbox(ctx, "", 10)
	if err != nil || len(pending) != 0 {
		t.Errorf("pending after taken = %+v, %v", pending, err)
	}
	taken, err := g.TakenOutbox(ctx, "", 10)
	if err != nil || len(taken) != 1 || taken[0].Seq != seq {
		t.Fatalf("taken outbox = %+v, %v", taken, err)
	}
	if other, err := g.TakenOutbox(ctx, "other-key", 10); err != nil || len(other) != 0 {
		t.Errorf("taken outbox for another key = %+v, %v", other, err)
	}
	if err := g.FailedOutbox(ctx, taken[0], strings.Repeat("failure reason ", 200), false); err != nil {
		t.Fatal(err)
	}
	stillTaken, err := g.TakenOutbox(ctx, "", 10)
	if err != nil || len(stillTaken) != 1 || stillTaken[0].JobID != taken[0].JobID {
		t.Fatalf("taken after recorded failure = %+v, %v", stillTaken, err)
	}

	if err := g.FailedOutbox(ctx, stillTaken[0], "ask the server again", true); err != nil {
		t.Fatal(err)
	}
	pending, err = g.PendingOutbox(ctx, "", 10)
	if err != nil || len(pending) != 1 || pending[0].Seq != seq || pending[0].JobID == stillTaken[0].JobID {
		t.Fatalf("pending after resend = %+v, %v; want a new job", pending, err)
	}
	if err := g.MarkOutboxTaken(ctx, seq); err != nil {
		t.Fatal(err)
	}
	resent, err := g.TakenOutbox(ctx, "", 10)
	if err != nil || len(resent) != 1 || resent[0].JobID != pending[0].JobID {
		t.Fatalf("taken after resent = %+v, %v", resent, err)
	}
	if err := g.FailedOutbox(ctx, stillTaken[0], "stale answer", true); err != nil {
		t.Fatal(err)
	}
	afterStale, err := g.TakenOutbox(ctx, "", 10)
	if err != nil || len(afterStale) != 1 || afterStale[0].JobID != resent[0].JobID {
		t.Errorf("a stale job id changed the row: %+v, %v", afterStale, err)
	}
	if facts, err := g.FactsByID(ctx, []string{f.ID}); err != nil || len(facts) != 1 {
		t.Errorf("fact after outbox lifecycle = %+v, %v", facts, err)
	}
}
