package sqlitegraph_test

import (
	"context"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

func TestFactsLeaveMarksAndUnmarksFactsOnTheirWay(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	g := openTestGraph(t, true)
	f := saveFact(t, g, memory.FactInput{Subject: "Deploy", Relation: "runs_in", Object: "Frankfurt"})
	if err := g.FactsLeave(ctx, []memory.ServerFact{{UUID: f.ID}}, true); err != nil {
		t.Fatalf("FactsLeave arrived: %v", err)
	}
	if got := unsent(t, g); len(got) != 1 || got[0] != f.ID {
		t.Errorf("unsent while on its way = %v, want the fact still queued", got)
	}
	if err := g.FactsLeave(ctx, []memory.ServerFact{{UUID: f.ID}}, false); err != nil {
		t.Fatalf("FactsLeave not arrived: %v", err)
	}
	if got := unsent(t, g); len(got) != 1 || got[0] != f.ID {
		t.Errorf("unsent after it did not arrive = %v, want the fact queued", got)
	}
	if err := g.FactsLeave(ctx, nil, true); err != nil {
		t.Errorf("FactsLeave with no facts = %v", err)
	}
}

func TestFactsByIDReturnsEndedFactsAndIgnoresUnknownIDs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	g := openTestGraph(t, true)
	active := saveFact(t, g, memory.FactInput{Subject: "Search", Relation: "uses", Object: "FTS5", Detail: "kept active"})
	ended := saveFact(t, g, memory.FactInput{Subject: "Search", Relation: "used", Object: "LIKE", Detail: "retired"})
	if _, err := g.Invalidate(ctx, ended.ID, "now wrong"); err != nil {
		t.Fatal(err)
	}
	empty, err := g.FactsByID(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("FactsByID(nil) = %+v, %v; want empty map", empty, err)
	}
	facts, err := g.FactsByID(ctx, []string{active.ID, ended.ID, "missing-id"})
	if err != nil {
		t.Fatalf("FactsByID: %v", err)
	}
	if len(facts) != 2 {
		t.Fatalf("FactsByID returned %d facts, want 2", len(facts))
	}
	if got := facts[active.ID]; got.InvalidatedAt != nil || got.Detail != "kept active" || got.ValidFrom.IsZero() {
		t.Errorf("active fact = %+v", got)
	}
	if got := facts[ended.ID]; got.InvalidatedAt == nil || got.InvalidatedAt.Before(got.ValidFrom.Add(-time.Second)) || got.Detail != "retired" {
		t.Errorf("ended fact = %+v, want an end time", got)
	}
}
