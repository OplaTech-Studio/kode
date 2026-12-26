package remotesync_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

const (
	shopOrigin  = "https://github.com/acme/shop.git"
	shopKey     = "github.com/acme/shop"
	refusedWord = "unspeakable"
)

// takeFacts is POST /facts of memory-zone.
func (s *fakeKodeServer) takeFacts(w http.ResponseWriter, r *http.Request) {
	if code := s.factStatus.Load(); code != 0 {
		http.Error(w, `{"detail":"forced status"}`, int(code))
		return
	}
	var req struct {
		ProjectID string `json:"project_id"`
		Facts     []struct {
			ID        string  `json:"id"`
			Subject   string  `json:"subject"`
			Relation  string  `json:"relation"`
			Object    string  `json:"object"`
			Fact      string  `json:"fact"`
			ValidAt   string  `json:"valid_at"`
			InvalidAt *string `json:"invalid_at"`
		} `json:"facts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	s.mu.Lock()
	_, known := s.projects[req.ProjectID]
	s.mu.Unlock()
	if !known {
		http.Error(w, `{"detail":"project not found"}`, http.StatusNotFound)
		return
	}
	for _, f := range req.Facts {
		if strings.Contains(f.Fact, refusedWord) {
			http.Error(w, `{"detail":"bad fact"}`, http.StatusUnprocessableEntity)
			return
		}
	}
	for _, f := range req.Facts {
		s.putServerFact(req.ProjectID, fakeEdge{
			UUID: f.ID, Name: f.Relation, Fact: f.Fact, Source: f.Subject, Target: f.Object, ValidAt: f.ValidAt, InvalidAt: f.InvalidAt,
		})
	}
	_, _ = w.Write([]byte(`{"facts":[]}`))
}

// recreate is the same address with a new, empty database.
func (s *fakeKodeServer) recreate(instance string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.projects)
	clear(s.factsByProj)
	clear(s.feedByProj)
	clear(s.nextSeqByProj)
	s.instance.Store(instance)
}

func (f *syncFixture) save(t *testing.T, in memory.FactInput) string {
	t.Helper()
	rec, err := f.graph.UpsertFact(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return rec.ID
}

func (f *syncFixture) sync(t *testing.T) {
	t.Helper()
	if err := f.syncer.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// recalls returns the objects of the current facts that a search finds.
func (f *syncFixture) recalls(t *testing.T, query string) []string {
	t.Helper()
	facts, err := f.graph.Search(t.Context(), query, 20)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, fact := range facts {
		out = append(out, fact.Object)
	}
	slices.Sort(out)
	return out
}

func newShopServer(t *testing.T) (*fakeKodeServer, string) {
	t.Helper()
	server, http := newFakeKodeServer(t, "mz-fake-key")
	server.instance.Store("db-1")
	return server, http.URL
}

func TestTwoMachinesShareWhatEachOfThemSaved(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	a, b := newSyncFixture(t, url, shopOrigin, 2*time.Second), newSyncFixture(t, url, shopOrigin, 2*time.Second)

	// A knew this before anything was connected.
	a.graph.SetOutboxEnabled(false)
	stripe := a.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Stripe", Detail: "since the start"})
	a.graph.SetOutboxEnabled(true)
	a.sync(t)
	b.sync(t)
	if got := b.recalls(t, "checkout"); !slices.Equal(got, []string{"Stripe"}) {
		t.Fatalf("B recalls %v", got)
	}

	// B replaces it, and A hears that its own fact is over.
	b.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Adyen", SupersedesID: stripe})
	b.sync(t)
	a.sync(t)
	for name, m := range map[string]*syncFixture{"A": a, "B": b} {
		if got := m.recalls(t, "checkout"); !slices.Equal(got, []string{"Adyen"}) {
			t.Errorf("%s recalls %v, want what is true now, once", name, got)
		}
		if st, err := m.graph.Stats(t.Context()); err != nil || st.OutboxPending+st.OutboxTaken+st.LocalOnly != 0 {
			t.Errorf("%s still waits for the server: %+v, %v", name, st, err)
		}
	}
	if sent := server.ingestedMessages(); len(sent) != 0 {
		t.Errorf("an LLM has to read %+v although the facts are there", sent)
	}
}

func TestANewDatabaseAtTheSameAddressGetsEverythingAgain(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	a, b := newSyncFixture(t, url, shopOrigin, 2*time.Second), newSyncFixture(t, url, shopOrigin, 2*time.Second)
	a.save(t, memory.FactInput{Subject: "api", Relation: "runs_on", Object: "Fargate"})
	a.sync(t)
	server.putServerFact(remotesync.ProjectIDForKey(shopKey), fakeEdge{UUID: "edge-old", Name: "IS", Source: "api", Target: "gone with the old database"})
	a.sync(t)

	server.recreate("db-2")
	if err := a.syncer.Sync(t.Context()); err == nil {
		t.Fatal("a project that is gone was not noticed")
	}
	a.sync(t) // it makes the project again
	b.sync(t)
	for name, m := range map[string]*syncFixture{"A": a, "B": b} {
		if got := m.recalls(t, "api"); !slices.Equal(got, []string{"Fargate"}) {
			t.Errorf("%s recalls %v", name, got)
		}
	}
}

// Whatever the server has a fault with waits alone: the rest goes out, and the
// news comes in.
func TestOneFactDoesNotKeepTheOthersBack(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	project := remotesync.ProjectIDForKey(shopKey)
	server.putServerFact(project, fakeEdge{UUID: "edge-1", Name: "USES", Source: "cache", Target: "Redis"})
	fx.sync(t)
	server.invalidateStatus.Store(http.StatusInternalServerError)
	if _, err := fx.graph.Invalidate(t.Context(), "edge-1", "moved"); err != nil {
		t.Fatal(err)
	}
	fx.save(t, memory.FactInput{Subject: "api", Relation: "is", Object: refusedWord})
	fx.save(t, memory.FactInput{Subject: "api", Relation: "runs_on", Object: "Fargate"})
	server.putServerFact(project, fakeEdge{UUID: "edge-2", Name: "USES", Source: "api", Target: "Postgres"})

	if err := fx.syncer.Sync(t.Context()); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("the fault is not reported: %v", err)
	}
	server.mu.Lock()
	var there []string
	for _, f := range server.factsByProj[project] {
		there = append(there, f.Target)
	}
	server.mu.Unlock()
	if slices.Sort(there); !slices.Equal(there, []string{"Fargate", "Postgres", "Redis"}) {
		t.Errorf("the server has %v", there)
	}
	if got := fx.recalls(t, "Postgres"); !slices.Contains(got, "Postgres") {
		t.Errorf("no news came in: %v", got)
	}

	server.invalidateStatus.Store(0)
	fx.sync(t)
	if got := fx.recalls(t, "Redis"); slices.Contains(got, "Redis") {
		t.Errorf("still recalled: %v", got)
	}
}

func TestFactsWaitForAServerThatCannotStoreThem(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	fx.save(t, memory.FactInput{Subject: "api", Relation: "runs_on", Object: "Fargate"})
	server.factStatus.Store(http.StatusServiceUnavailable)
	if err := fx.syncer.Sync(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if st, err := fx.graph.Stats(t.Context()); err != nil || st.LocalOnly != 1 || st.OutboxPending != 1 {
		t.Errorf("waiting: %+v, %v", st, err)
	}
	server.factStatus.Store(0)
	fx.sync(t)
	if st, err := fx.graph.Stats(t.Context()); err != nil || st.LocalOnly != 0 || st.OutboxPending != 0 {
		t.Errorf("afterwards: %+v, %v", st, err)
	}
}
