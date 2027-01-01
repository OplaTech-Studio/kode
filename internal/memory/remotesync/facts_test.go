package remotesync_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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

// flush clears the memory of a project and keeps the project.
func (s *fakeKodeServer) flush(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.factsByProj[projectID])
	s.nextSeqByProj[projectID]++
	s.feedByProj[projectID] = append(s.feedByProj[projectID], fakeChange{Seq: s.nextSeqByProj[projectID], Op: "reset"})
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

// Memory that was cleared on the server is gone on every machine, also on the one
// that wrote it. What a machine learned since then stays.
func TestMemoryClearedOnTheServerIsClearedOnEveryMachine(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	a, b := newSyncFixture(t, url, shopOrigin, 2*time.Second), newSyncFixture(t, url, shopOrigin, 2*time.Second)
	a.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "junk of A"})
	b.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "junk of B"})
	a.sync(t)
	b.sync(t)
	a.sync(t)

	server.flush(remotesync.ProjectIDForKey(shopKey))
	a.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Adyen"}) // A has not heard of it yet
	a.sync(t)
	b.sync(t)
	b.save(t, memory.FactInput{Subject: "checkout", Relation: "ships_with", Object: "DHL"})
	for range 2 {
		a.sync(t)
		b.sync(t)
	}
	for name, m := range map[string]*syncFixture{"A": a, "B": b} {
		if got := m.recalls(t, "checkout"); !slices.Equal(got, []string{"Adyen", "DHL"}) {
			t.Errorf("%s recalls %v", name, got)
		}
		if st, err := m.graph.Stats(t.Context()); err != nil || st.OutboxPending+st.OutboxTaken+st.LocalOnly != 0 {
			t.Errorf("%s still waits for the server: %+v, %v", name, st, err)
		}
	}

	// A new database gets what is true, and not what was cleared.
	server.recreate("db-2")
	for _, m := range []*syncFixture{a, b} {
		_ = m.syncer.Sync(t.Context()) // it finds out that the project is gone
		m.sync(t)
	}
	c := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	c.sync(t)
	if got := c.recalls(t, "checkout"); !slices.Equal(got, []string{"Adyen", "DHL"}) {
		t.Errorf("a new machine recalls %v", got)
	}
}

// A server with a new database in which another machine has made the project already may say
// no more than that the project is there. This machine starts anew there all the same.
func TestANewDatabaseThatHasTheProject(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	a := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	a.sync(t)
	server.recreate("db-2")
	b := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	b.save(t, memory.FactInput{Subject: "checkout", Relation: "ships with", Object: "DHL"})
	b.sync(t)
	server.conflictOnExisting.Store(true)
	_ = a.syncer.Sync(t.Context()) // it finds out that the database is another one
	a.sync(t)
	if got := a.recalls(t, "checkout"); !slices.Equal(got, []string{"DHL"}) {
		t.Errorf("it recalls %v", got)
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

// The owner of a repository moved it, so its address is another one. What the old
// project knew goes along once, whoever of the team does it and wherever a fact was
// written, and the old project keeps its own.
func TestARenamedRepositoryTakesItsFactsAlong(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	const newOrigin, newKey = "https://github.com/newowner/shop.git", "github.com/newowner/shop"
	oldProject, newProject := remotesync.ProjectIDForKey(shopKey), remotesync.ProjectIDForKey(newKey)
	first, second := newSyncFixture(t, url, shopOrigin, 2*time.Second), newSyncFixture(t, url, shopOrigin, 2*time.Second)
	first.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Stripe"})
	first.sync(t)
	second.sync(t)
	second.save(t, memory.FactInput{Subject: "webhook", Relation: "retries", Object: "five times"})
	second.sync(t)
	first.sync(t)

	known := func(project string) (texts []string) {
		server.mu.Lock()
		defer server.mu.Unlock()
		for _, f := range server.factsByProj[project] {
			texts = append(texts, f.Source+" "+f.Target)
		}
		slices.Sort(texts)
		return texts
	}
	want := []string{"checkout Stripe", "webhook five times"}
	for _, f := range []*syncFixture{first, second} {
		writeGitOriginConfig(t, f.repoDir, newOrigin)
		f.confirmer.set(false, false)
		if err := f.syncer.Confirm(t.Context()); err == nil {
			t.Fatal("connected although the user said no")
		}
		f.confirmer.set(true, false)
		f.confirmer.renamed = true
		if err := f.syncer.Connect(t.Context()); err != nil {
			t.Fatalf("whoever asks for it is not asked again: %v", err)
		}
		asked := f.confirmer.seen()
		if last := asked[len(asked)-1]; len(asked) != 2 || last.PreviousKey != shopKey || last.ServerFacts != 2 {
			t.Errorf("asked %+v", asked)
		}
		f.sync(t)
		if got := known(newProject); !slices.Equal(got, want) {
			t.Errorf("the project with the new name knows %q, want %q", got, want)
		}
		if st, err := f.graph.Stats(t.Context()); err != nil || st.ActiveFacts != 2 {
			t.Errorf("this machine knows %+v, %v", st, err)
		}
	}
	if got := known(oldProject); !slices.Equal(got, want) {
		t.Errorf("the project with the old name knows %q, want %q", got, want)
	}
}

// The machine that wrote every fact has none from the server, and is asked about the
// new name like any other. Two kodes in one checkout that both ask move the facts once.
func TestAMachineWithOnlyItsOwnFactsTakesThemAlongOnce(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	const newOrigin, newKey = "https://github.com/newowner/shop.git", "github.com/newowner/shop"
	f := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	written := f.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Stripe"})
	f.sync(t)

	writeGitOriginConfig(t, f.repoDir, newOrigin)
	f.confirmer.set(true, false)
	f.confirmer.renamed = true
	f.confirmer.during = func() { // the other kode is answered first, and sends them
		mine := f.syncer
		f.syncer = f.newSyncer(t, url, 2*time.Second)
		if err := f.syncer.Connect(t.Context()); err != nil {
			t.Error(err)
		}
		f.sync(t)
		f.syncer = mine
	}
	if err := f.syncer.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if asked := f.confirmer.seen(); len(asked) != 2 || asked[0].ServerFacts != 1 || asked[1].ServerFacts != 1 {
		t.Errorf("asked %+v, want both asked with one fact to take along", asked)
	}
	f.sync(t)
	own, err := f.graph.Search(t.Context(), "Stripe", 5)
	if err != nil || len(own) != 1 {
		t.Fatalf("this machine knows %+v, %v", own, err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	facts := server.factsByProj[remotesync.ProjectIDForKey(newKey)]
	if _, same := facts[own[0].ID]; len(facts) != 1 || !same || own[0].ID == written {
		t.Errorf("the new project has %+v, want the fact once and with its derived id", facts)
	}
}

// A directory comes to hold another repository. What was learned in the first one is
// nobody's business in the project of the second, sent or not, and it waits for its
// own.
func TestFactsStayWithTheProjectTheyWereLearnedIn(t *testing.T) {
	t.Parallel()
	for _, drop := range []bool{false, true} {
		t.Run(fmt.Sprintf("drop=%v", drop), func(t *testing.T) {
			t.Parallel()
			server, url := newShopServer(t)
			fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
			on := func(origin string) []string {
				server.mu.Lock()
				defer server.mu.Unlock()
				var there []string
				for _, f := range server.factsByProj[remotesync.ProjectIDForKey(origin)] {
					there = append(there, f.Target)
				}
				slices.Sort(there)
				return there
			}
			const clientKey = "github.com/acme/client"
			fx.save(t, memory.FactInput{Subject: "shop", Relation: "uses", Object: "Stripe"})
			fx.sync(t)
			fx.save(t, memory.FactInput{Subject: "customer", Relation: "is", Object: "Initech"})
			fx.save(t, memory.FactInput{Subject: "editor", Relation: "is", Object: "vim"})

			writeGitOriginConfig(t, fx.repoDir, "https://github.com/acme/client.git")
			fx.confirmer.set(true, drop)
			if err := fx.syncer.Confirm(t.Context()); err != nil {
				t.Fatal(err)
			}
			if asked := fx.confirmer.seen(); asked[len(asked)-1].PendingForPreviousKey != 2 {
				t.Errorf("asked about %+v, want the two facts that wait", asked[len(asked)-1])
			}
			fx.sync(t)
			if got := on(clientKey); len(got) != 0 {
				t.Errorf("the other project got %v", got)
			}
			fx.save(t, memory.FactInput{Subject: "editor", Relation: "is", Object: "vim"}) // true here as well
			fx.sync(t)
			if got := on(clientKey); !slices.Equal(got, []string{"vim"}) {
				t.Errorf("the other project has %v, want what was learned in it", got)
			}

			writeGitOriginConfig(t, fx.repoDir, shopOrigin)
			if err := fx.syncer.Confirm(t.Context()); err != nil {
				t.Fatal(err)
			}
			fx.sync(t)
			if got := on(shopKey); !drop && !slices.Equal(got, []string{"Initech", "Stripe", "vim"}) || !slices.Contains(got, "Stripe") {
				t.Errorf("back in the first project it has %v", got)
			}
		})
	}
}

// The clock of the machine where a fact was forgotten is a little ahead of this one.
func TestAFactForgottenOnAMachineWithAFastClockIsOver(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	soon, nextMonth := time.Now().UTC().Add(20*time.Second).Format(time.RFC3339), time.Now().UTC().AddDate(0, 1, 0).Format(time.RFC3339)
	fx.sync(t) // the rest comes as news
	project := remotesync.ProjectIDForKey(shopKey)
	server.putServerFact(project, fakeEdge{UUID: "edge-1", Name: "USES", Source: "cache", Target: "Redis", InvalidAt: &soon})
	server.putServerFact(project, fakeEdge{UUID: "edge-2", Name: "USES", Source: "cache", Target: "Memcached", InvalidAt: &nextMonth})
	fx.sync(t)
	if got := fx.recalls(t, "cache"); !slices.Equal(got, []string{"Memcached"}) {
		t.Errorf("recalls %v, want only what is true for another month", got)
	}
}

// The server took a fact, and the connection broke before it could say so. Then the
// user forgets the fact.
func TestAFactThatMayHaveArrivedIsForgottenThereToo(t *testing.T) {
	t.Parallel()
	_, url := newShopServer(t)
	target, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	var lose atomic.Bool
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(r *http.Response) error {
		if lose.Load() && r.Request.URL.Path == "/facts" {
			panic(http.ErrAbortHandler)
		}
		return nil
	}
	line := httptest.NewServer(proxy)
	t.Cleanup(line.Close)
	a, b := newSyncFixture(t, line.URL, shopOrigin, 2*time.Second), newSyncFixture(t, url, shopOrigin, 2*time.Second)
	a.sync(t)

	lose.Store(true)
	stripe := a.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Stripe"})
	if err := a.syncer.Sync(t.Context()); err == nil {
		t.Fatal("the broken connection was not noticed")
	}
	b.sync(t)
	if got := b.recalls(t, "checkout"); !slices.Equal(got, []string{"Stripe"}) {
		t.Fatalf("B recalls %v, so the server has not stored it", got)
	}
	if _, err := a.graph.Invalidate(t.Context(), stripe, "wrong"); err != nil {
		t.Fatal(err)
	}
	lose.Store(false)
	a.sync(t)
	b.sync(t)
	if got := b.recalls(t, "checkout"); len(got) != 0 {
		t.Errorf("B still recalls %v", got)
	}

	// One that surely never left is nobody's business when it is forgotten.
	line.Close()
	_ = a.syncer.Sync(t.Context()) // on a connection that was still open: what goes out on one may have arrived
	draft := a.save(t, memory.FactInput{Subject: "release", Relation: "is", Object: "frozen"})
	if err := a.syncer.Sync(t.Context()); err == nil {
		t.Fatal("a server that is gone was not noticed")
	}
	if _, err := a.graph.Invalidate(t.Context(), draft, "wrong"); err != nil {
		t.Fatal(err)
	}
	if facts, err := a.graph.UnsentFacts(t.Context(), shopKey, 10); err != nil || len(facts) != 0 {
		t.Errorf("to send: %+v, %v", facts, err)
	}
}

// Two machines learned the same thing on their own. Forgetting it on one is enough.
func TestAFactThatTwoMachinesLearnedIsForgottenOnce(t *testing.T) {
	t.Parallel()
	_, url := newShopServer(t)
	a, b := newSyncFixture(t, url, shopOrigin, 2*time.Second), newSyncFixture(t, url, shopOrigin, 2*time.Second)
	id := a.save(t, memory.FactInput{Subject: "db", Relation: "is", Object: "MySQL"})
	b.save(t, memory.FactInput{Subject: "DB", Relation: "is", Object: "MySQL", Detail: "since 2019"})
	for _, m := range []*syncFixture{a, b, a} {
		m.sync(t)
	}
	if _, err := a.graph.Invalidate(t.Context(), id, "moved to Postgres"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*syncFixture{a, b, a} {
		m.sync(t)
	}
	for name, m := range map[string]*syncFixture{"A": a, "B": b} {
		if got := m.recalls(t, "db"); len(got) != 0 {
			t.Errorf("%s still recalls %v", name, got)
		}
	}
}

// Facts may be long, and there may be many.
func TestManyLongFactsArrive(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	fx := newSyncFixture(t, url, shopOrigin, 10*time.Second)
	for i := range 290 {
		server.putServerFact(remotesync.ProjectIDForKey(shopKey), fakeEdge{
			UUID: fmt.Sprintf("edge-%03d", i), Name: "IS", Source: fmt.Sprintf("part %d", i), Target: "long", Fact: strings.Repeat("thanh toán ", 1200),
		})
	}
	fx.sync(t)
	if st, err := fx.graph.Stats(t.Context()); err != nil || st.ActiveFacts != 290 {
		t.Errorf("%d facts arrived, %v", st.ActiveFacts, err)
	}
}

// A repository that gets its old name back finds its facts there. What waits for a
// third project has nothing to do with it.
func TestARepositoryThatGetsItsOldNameBackHasItsFactsOnce(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	fx.confirmer.set(true, false)
	const clientOrigin, clientKey, newOrigin = "https://github.com/acme/client.git", "github.com/acme/client", "https://github.com/newowner/shop.git"
	moveTo := func(origin string, renamed bool) {
		t.Helper()
		fx.confirmer.renamed = renamed
		writeGitOriginConfig(t, fx.repoDir, origin)
		if err := fx.syncer.Connect(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	fx.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Stripe", Detail: "since 2024"})
	fx.sync(t)
	moveTo(clientOrigin, false)
	fx.save(t, memory.FactInput{Subject: "client", Relation: "is", Object: "Initech"}) // it waits for its project
	moveTo(shopOrigin, false)
	moveTo(newOrigin, true)
	fx.sync(t)
	moveTo(shopOrigin, true)
	fx.sync(t)

	server.mu.Lock()
	defer server.mu.Unlock()
	for key, facts := range server.factsByProj {
		var there []string
		for _, f := range facts {
			there = append(there, f.Target)
		}
		if key == remotesync.ProjectIDForKey(clientKey) {
			continue
		}
		if !slices.Equal(there, []string{"Stripe"}) {
			t.Errorf("project %s has %v, want the fact of the shop once", key, there)
		}
	}
}

// The user takes the trust back in one kode while the question of another is open,
// whose answer must not bring it back.
func TestATrustTakenBackDuringAQuestionStaysGone(t *testing.T) {
	t.Parallel()
	const key = "github.com/acme/coderepo"
	fx := newSyncFixture(t, "http://127.0.0.1:1", "https://github.com/acme/coderepo.git", time.Second)
	if err := remotesync.SaveRemoteTrust(filepath.Join(fx.ws.ProjectStateDir, "remote.yaml"), key, remotesync.ProjectIDForKey(key), "http://127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	fx.confirmer.mu.Lock()
	fx.confirmer.canAns, fx.confirmer.codeApprove, fx.confirmer.codeDelay = true, true, 400*time.Millisecond
	fx.confirmer.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := fx.syncer.CodeRepoKey(t.Context(), true)
		done <- err
	}()
	for end := time.Now().Add(10 * time.Second); fx.confirmer.codeSeen() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("nobody was asked")
		}
	}
	if err := remotesync.RevokeRemoteTrust(fx.ws.ProjectStateDir); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Error("the code may be uploaded")
	}
	if rec, err := remotesync.LoadRemoteTrust(fx.ws.ProjectStateDir); err != nil || rec.Trusted || rec.Code {
		t.Errorf("the record is %+v, %v", rec, err)
	}
}
