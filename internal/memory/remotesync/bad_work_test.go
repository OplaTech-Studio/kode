package remotesync_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

// sharing is two machines whose users share conversations and plans, through a server that
// answers what refuse says, when it says something.
func sharing(t *testing.T, refuse func(w http.ResponseWriter, r *http.Request) bool) (server *fakeKodeServer, a, b *syncFixture) {
	t.Helper()
	server, address := newShopServer(t)
	target, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse == nil || !refuse(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(front.Close)
	a, b = twoMachines(t, front.URL)
	a.confirmer.unasked.Store(true)
	b.confirmer.unasked.Store(true)
	return server, a, b
}

func (f *syncFixture) writePlan(t *testing.T, name, text string) {
	t.Helper()
	if _, err := f.plans.Write(artifact.KindPlan, name, text); err != nil {
		t.Fatal(err)
	}
}

func (f *syncFixture) planNames(t *testing.T) []string {
	t.Helper()
	all, err := f.plans.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range all {
		names = append(names, m.Name)
	}
	slices.Sort(names)
	return names
}

// changeWork changes what the server has of the item with a title, which is news then.
func (s *fakeKodeServer) changeWork(title string, change func(it *fakeWork)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.work {
		if s.work[i].Title == title {
			change(&s.work[i])
			s.workSeq++
			s.work[i].Seq = s.workSeq
		}
	}
}

func packed(t *testing.T, plan map[string]any) *string {
	t.Helper()
	content, err := memory.PackWork(plan)
	if err != nil {
		t.Fatal(err)
	}
	return &content
}

// A plan that this kode cannot keep is left out, the user hears of it once, and what stands
// behind it in the list arrives.
func TestABadPlanIsLeftOutOnce(t *testing.T) {
	t.Parallel()
	junk := "bm90IGd6aXA="
	for name, spoil := range map[string]func(it *fakeWork){
		"no gzip": func(it *fakeWork) { it.Content = &junk },
		"a name with a way": func(it *fakeWork) {
			it.Content = packed(t, map[string]any{"meta": map[string]any{"name": "a/b", "kind": "plan"}, "text": "x"})
		},
		"a picture": func(it *fakeWork) {
			it.Content = packed(t, map[string]any{"meta": map[string]any{"name": "a", "kind": "media"}})
		},
		"no date": func(it *fakeWork) { it.Meta = json.RawMessage(`{"machine":"mac-a","created_at":"soon"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, a, b := sharing(t, nil)
			for _, plan := range []string{"first", "bad", "last"} {
				a.writePlan(t, plan, "1. x\n")
				a.sync(t)
			}
			a.talk(t, memory.NewUUIDv7(), 0)
			a.sync(t)
			server.mu.Lock()
			for i := range server.work {
				if server.work[i].Title == "bad" {
					spoil(&server.work[i])
				}
			}
			server.mu.Unlock()
			b.sync(t)
			if got := b.planNames(t); !slices.Equal(got, []string{"first", "last"}) || len(b.elsewhere(t)) != 1 {
				t.Errorf("B has the plans %q and %d conversations", got, len(b.elsewhere(t)))
			}
			b.sync(t)
			server.changeWork("bad", func(*fakeWork) { /* it is as bad as it was */ })
			b.sync(t)
			if !slices.Equal(b.leftOut, []string{"plan bad"}) {
				t.Errorf("the user was told of %q", b.leftOut)
			}
			server.changeWork("bad", func(it *fakeWork) {
				it.Meta, it.Content = json.RawMessage(`{}`), packed(t, map[string]any{"meta": map[string]any{"name": "good", "kind": "plan"}, "text": "x"})
			})
			b.sync(t)
			if got := b.planNames(t); !slices.Equal(got, []string{"first", "good", "last"}) {
				t.Errorf("once it is repaired, B has %q", got)
			}
		})
	}
}

// What stands in the place of a credential may be longer than it was. A plan at a limit grew
// over it, and no machine took anything any more that was shared after it.
func TestAPlanAtALimitIsSharedWithoutItsCredentials(t *testing.T) {
	t.Parallel()
	server, a, b := sharing(t, nil)
	a.writePlan(t, strings.Repeat("n", artifact.MaxNameBytes-12)+" password=ab", "1. x\n")
	const line = "password=ab\n"
	a.writePlan(t, "large", strings.Repeat(line, artifact.MaxContentBytes/len(line)))
	a.sync(t)
	// So did a kode before this one send it.
	old := strings.Repeat("o", artifact.MaxNameBytes) + " password=[REDACTED]"
	a.writePlan(t, "older", "1. x\n")
	a.sync(t)
	server.changeWork("older", func(it *fakeWork) {
		it.Content = packed(t, map[string]any{"meta": map[string]any{"name": old, "kind": "plan"}, "text": "x"})
	})
	b.sync(t)
	got := b.planNames(t)
	if len(got) != 3 || got[0] != "large" || !strings.HasPrefix(got[1], "nnn") || got[2] != old[:artifact.MaxNameBytes] || len(b.leftOut) != 0 {
		t.Fatalf("B has %q, and the user was told of %q", got, b.leftOut)
	}
	all, err := b.plans.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all {
		text, err := b.plans.Content(m.ID)
		if err != nil || strings.Contains(m.Name+text, "=ab") || m.Name == "large" && !strings.Contains(text, "the rest is left out") {
			t.Errorf("%q: %d bytes, %v", m.Name, len(text), err)
		}
	}
}

// A list is read once all of it is here: what the network cut off comes with the next sync.
func TestNothingIsLostWhenTheNetworkEnds(t *testing.T) {
	t.Parallel()
	var broken atomic.Bool
	_, a, b := sharing(t, func(w http.ResponseWriter, r *http.Request) bool {
		if broken.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/work/plan/") {
			panic(http.ErrAbortHandler)
		}
		return false
	})
	a.writePlan(t, "first", "1. x\n")
	a.sync(t)
	long := make([]byte, 0, 1<<20)
	for i := range 40_000 { // too long to come with the list
		long = append(long, memory.NewUUIDv7()[i%8:]...)
	}
	a.writePlan(t, "second", string(long[:900_000]))
	a.sync(t)
	a.writePlan(t, "third", "1. x\n")
	a.sync(t)
	broken.Store(true)
	if err := b.syncer.Sync(t.Context()); err == nil {
		t.Fatal("the network did not end")
	}
	broken.Store(false)
	b.sync(t)
	if got := b.planNames(t); !slices.Equal(got, []string{"first", "second", "third"}) || len(b.leftOut) != 0 {
		t.Errorf("B has %q, and the user was told of %q", got, b.leftOut)
	}
}

// A key that may not write, or a project that is gone, says nothing about what was sent. It
// goes out once that is mended.
func TestWhatTheServerRefusesIsNotTakenForSent(t *testing.T) {
	t.Parallel()
	for status, arrives := range map[int]bool{400: false, 401: true, 403: true, 404: true, 405: true, 407: true, 409: true, 410: false, 413: false, 415: true, 422: false, 426: true, 429: true, 500: true} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var refuses atomic.Bool
			_, a, b := sharing(t, func(w http.ResponseWriter, r *http.Request) bool {
				if refuses.Load() && r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/work/") {
					http.Error(w, `{"detail":"no"}`, status)
					return true
				}
				return false
			})
			refuses.Store(true)
			id := memory.NewUUIDv7()
			first := a.talk(t, id, 0)
			if err := a.syncer.Sync(t.Context()); (err != nil) != arrives {
				t.Errorf("the sync said %v", err)
			}
			refuses.Store(false)
			a.sync(t)
			b.sync(t)
			if got := len(b.elsewhere(t)) == 1; got != arrives {
				t.Errorf("B has it: %v", got)
			}
			a.talk(t, id, first.Revision, llm.Message{Role: llm.RoleUser, Content: "and the logout"})
			a.sync(t)
			b.sync(t)
			if got := b.elsewhere(t); len(got) != 1 {
				t.Errorf("once it went on, B has %d", len(got))
			}
		})
	}
}

// What the server has no more need not be deleted there, and keeps nothing from being sent.
func TestWhatIsGoneAlreadyKeepsNothingHere(t *testing.T) {
	t.Parallel()
	_, a, b := sharing(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			http.Error(w, `{"detail":"no such item"}`, http.StatusNotFound)
			return true
		}
		return false
	})
	m, err := a.plans.Write(artifact.KindPlan, "old", "1. x\n")
	if err != nil {
		t.Fatal(err)
	}
	a.sync(t)
	if err := os.RemoveAll(filepath.Join(a.plans.Dir(), m.ID)); err != nil {
		t.Fatal(err)
	}
	a.writePlan(t, "new", "1. x\n")
	a.sync(t)
	b.sync(t)
	if got := b.planNames(t); !slices.Contains(got, "new") {
		t.Errorf("B has %q", got)
	}
}

// Of a project that is there already a server may only say that. What it can do stays known
// then, or is asked for again.
func TestAProjectThatIsThereKeepsWhatTheServerCan(t *testing.T) {
	t.Parallel()
	for _, known := range []bool{true, false} {
		var gone, conflict atomic.Bool
		_, a, b := sharing(t, func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method == http.MethodPut && gone.CompareAndSwap(true, false):
				http.Error(w, `{"detail":"no such project"}`, http.StatusNotFound)
			case r.Method == http.MethodPost && r.URL.Path == "/projects" && conflict.CompareAndSwap(true, false):
				http.Error(w, `{"detail":"it exists"}`, http.StatusConflict)
			default:
				return false
			}
			return true
		})
		if known {
			a.sync(t)
			gone.Store(true)
		}
		conflict.Store(true)
		a.writePlan(t, "roof", "1. x\n")
		_ = a.syncer.Sync(t.Context()) // the server says that the project is gone, or that it is there
		a.sync(t)
		a.sync(t)
		b.sync(t)
		if got := b.planNames(t); !slices.Equal(got, []string{"roof"}) || conflict.Load() || gone.Load() {
			t.Errorf("known before %v: B has %q", known, got)
		}
	}
}

// A plan that was left out is asked for once more by the next kode, which may know how to
// take it in, and the user is not told again when it does not.
func TestAPlanLeftOutIsTriedAtTheNextStart(t *testing.T) {
	t.Parallel()
	var refuses atomic.Int32
	server, a, b := sharing(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/work/plan/") && refuses.Load() > 0 {
			refuses.Add(-1)
			http.Error(w, `{"detail":"no"}`, http.StatusUnprocessableEntity)
			return true
		}
		return false
	})
	a.writePlan(t, "large", strings.Repeat("many different words, such as these; ", 2000)+memory.NewUUIDv7())
	a.sync(t)
	server.mu.Lock()
	for i := range server.work { // no list has it then
		long := *server.work[i].Content + strings.Repeat(" ", 1<<20)
		server.work[i].Content = &long
	}
	server.mu.Unlock()
	refuses.Store(2)
	b.sync(t)
	restart := func() {
		b.syncer = b.newSyncer(t, b.serverURL, 2*time.Second)
		b.sync(t)
		b.sync(t)
	}
	restart()
	if got := b.planNames(t); len(got) != 0 || !slices.Equal(b.leftOut, []string{"plan large"}) || refuses.Load() != 0 {
		t.Fatalf("B has %q, the user was told of %q, and %d refusals are left", got, b.leftOut, refuses.Load())
	}
	restart()
	if got := b.planNames(t); !slices.Equal(got, []string{"large"}) || len(b.leftOut) != 1 {
		t.Errorf("at the start after that B has %q, and the user was told of %q", got, b.leftOut)
	}
}
