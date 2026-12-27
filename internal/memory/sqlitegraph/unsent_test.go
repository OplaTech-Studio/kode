package sqlitegraph_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
)

var syncedCursor = memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true}

func saveFact(t *testing.T, g *sqlitegraph.Graph, in memory.FactInput) memory.FactRecord {
	t.Helper()
	f, err := g.UpsertFact(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// unsent returns the ids of the facts that wait for the server.
func unsent(t *testing.T, g *sqlitegraph.Graph) []string {
	t.Helper()
	facts, err := g.UnsentFacts(t.Context(), "", 100)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, f := range facts {
		ids = append(ids, f.UUID)
	}
	return ids
}

func sendAll(t *testing.T, g *sqlitegraph.Graph) {
	t.Helper()
	facts, err := g.UnsentFacts(t.Context(), "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.FactsSent(t.Context(), facts); err != nil {
		t.Fatal(err)
	}
}

// Whatever happens to a fact here or there, the server gets each state of it
// that it does not have, and nothing twice.
func TestTheServerGetsEachStateOfALocalFactOnce(t *testing.T) {
	t.Parallel()
	g := openTestGraph(t, false) // saved before anything was connected
	stripe := saveFact(t, g, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Stripe", Detail: "key: sk_live_abcdef1234567890abcd"})
	draft := saveFact(t, g, memory.FactInput{Subject: "release", Relation: "is", Object: "frozen"})
	if _, err := g.Invalidate(t.Context(), draft.ID, "not any more"); err != nil {
		t.Fatal(err)
	}
	facts, err := g.UnsentFacts(t.Context(), "", 100)
	if err != nil || len(facts) != 1 || facts[0].UUID != stripe.ID || facts[0].InvalidAt != nil {
		t.Fatalf("to send: %+v, %v; want the current fact only", facts, err)
	}
	if strings.Contains(facts[0].Fact, "sk_live") || !strings.HasPrefix(facts[0].Fact, "checkout uses Stripe") {
		t.Errorf("the sentence is %q", facts[0].Fact)
	}

	// It ends while the request with it is under way.
	adyen := saveFact(t, g, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Adyen", SupersedesID: stripe.ID})
	if err := g.FactsSent(t.Context(), facts); err != nil {
		t.Fatal(err)
	}
	if got := unsent(t, g); !slices.Equal(got, []string{stripe.ID, adyen.ID}) {
		t.Fatalf("to send: %v, want the end of the old fact and the new one", got)
	}
	sendAll(t, g)
	if got := unsent(t, g); len(got) != 0 {
		t.Fatalf("sent again: %v", got)
	}

	// Another machine or a person at the dashboard ends it.
	gone := adyen.ValidFrom
	if err := g.ApplyFeedBatch(t.Context(), syncedCursor, []memory.FeedChange{
		{Seq: 1, Op: "upsert", Fact: &memory.ServerFact{UUID: adyen.ID, Source: "checkout", Relation: "uses", Target: "Adyen", InvalidAt: &gone}},
	}); err != nil {
		t.Fatal(err)
	}
	if hits, err := g.Search(t.Context(), "checkout", 5); err != nil || len(hits) != 0 {
		t.Errorf("still true here: %+v, %v", hits, err)
	}
	if got := unsent(t, g); len(got) != 0 {
		t.Errorf("what the server said goes back to it: %v", got)
	}
}

func TestAFactDeletedOnTheServerEndsHereToo(t *testing.T) {
	t.Parallel()
	g := openTestGraph(t, true)
	f := saveFact(t, g, memory.FactInput{Subject: "api", Relation: "runs_on", Object: "Fargate"})
	sendAll(t, g)
	if err := g.ApplyFeedBatch(t.Context(), syncedCursor, []memory.FeedChange{{Seq: 1, Op: "delete", UUID: f.ID}}); err != nil {
		t.Fatal(err)
	}
	if hits, err := g.Search(t.Context(), "Fargate", 5); err != nil || len(hits) != 0 {
		t.Errorf("still true here: %+v, %v", hits, err)
	}
}

// Another server, or a new database at the same address, has none of them.
func TestAnotherServerGetsTheFactsAgain(t *testing.T) {
	t.Parallel()
	g := openTestGraph(t, true)
	f := saveFact(t, g, memory.FactInput{Subject: "api", Relation: "runs_on", Object: "Fargate"})
	sendAll(t, g)
	if err := g.PurgeServerFacts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := unsent(t, g); !slices.Equal(got, []string{f.ID}) {
		t.Errorf("to send: %v, want %s", got, f.ID)
	}
}

func TestAServerFactWithAnEndToComeIsStillTrue(t *testing.T) {
	t.Parallel()
	g := openTestGraph(t, true)
	end := time.Now().AddDate(1, 0, 0)
	if err := g.ApplySnapshotPage(t.Context(), syncedCursor, []memory.ServerFact{
		{UUID: "edge-1", Source: "release branch", Relation: "IS", Target: "frozen", Fact: "the release branch is frozen", InvalidAt: &end},
	}); err != nil {
		t.Fatal(err)
	}
	hits, err := g.Search(t.Context(), "release", 5)
	if err != nil || len(hits) != 1 || !strings.Contains(hits[0].Detail, "until "+end.UTC().Format(time.DateOnly)) {
		t.Errorf("recalled: %+v, %v", hits, err)
	}
}

func TestSupersedingAServerFactQueuesItsEnd(t *testing.T) {
	t.Parallel()
	g := openTestGraph(t, true)
	if err := g.ApplySnapshotPage(t.Context(), syncedCursor, []memory.ServerFact{{UUID: "edge-1", Source: "Svc", Relation: "USES", Target: "Kafka"}}); err != nil {
		t.Fatal(err)
	}
	saveFact(t, g, memory.FactInput{Subject: "Svc", Relation: "uses", Object: "NATS", SupersedesID: "edge-1"})
	if hits, err := g.Search(t.Context(), "Svc", 5); err != nil || len(hits) != 1 || hits[0].Object != "NATS" {
		t.Errorf("current facts: %+v, %v", hits, err)
	}
	rows, err := g.PendingOutbox(t.Context(), "", 10)
	if err != nil || len(rows) != 2 || rows[0].Op != memory.OutboxOpInvalidateEdge || rows[0].EdgeUUID != "edge-1" {
		t.Errorf("queued: %+v, %v", rows, err)
	}
	if err := g.DropFactEpisodes(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if rows, err := g.PendingOutbox(t.Context(), "", 10); err != nil || len(rows) != 1 || rows[0].Op != memory.OutboxOpInvalidateEdge {
		t.Errorf("after the facts were sent themselves: %+v, %v", rows, err)
	}
}
