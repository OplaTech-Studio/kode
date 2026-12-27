package remotesync_test

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type fakeWork struct {
	project   string
	Seq       int64           `json:"seq"`
	Kind      string          `json:"kind"`
	ID        string          `json:"id"`
	Title     string          `json:"title"`
	Meta      json.RawMessage `json:"meta"`
	Content   *string         `json:"content"`
	UpdatedAt string          `json:"updated_at"`
	Deleted   bool            `json:"deleted"`
}

func (s *fakeKodeServer) features() []string {
	if s.noWork.Load() {
		return []string{"facts"}
	}
	return []string{"facts", "work", "notes"}
}

// handleWork is /projects/{id}/work of the server, and its search.
func (s *fakeKodeServer) handleWork(mux *http.ServeMux, authOK func(http.ResponseWriter, *http.Request) bool) {
	mux.HandleFunc("POST /memory/search", s.searchFacts)
	store := func(it fakeWork) {
		s.work = slices.DeleteFunc(s.work, func(o fakeWork) bool { return o.project == it.project && o.Kind == it.Kind && o.ID == it.ID })
		s.workSeq++
		it.Seq, it.UpdatedAt = s.workSeq, time.Now().UTC().Format(time.RFC3339Nano)
		s.work = append(s.work, it)
	}
	handle := func(pattern string, do func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if authOK(w, r) {
				s.mu.Lock()
				defer s.mu.Unlock()
				do(w, r)
			}
		})
	}
	handle("GET /projects/{id}/work", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		inline, _ := strconv.Atoi(r.URL.Query().Get("inline"))
		items := []fakeWork{}
		for _, it := range s.work {
			if it.Seq > after && it.project == r.PathValue("id") {
				if it.Content != nil && len(*it.Content) > inline {
					it.Content = nil
				}
				items = append(items, it)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"instance": "db-1", "next_after": s.workSeq, "has_more": false, "items": items})
	})
	handle("GET /projects/{id}/work/{kind}/{item}", func(w http.ResponseWriter, r *http.Request) {
		for _, it := range s.work {
			if it.Kind == r.PathValue("kind") && it.ID == r.PathValue("item") && !it.Deleted {
				_ = json.NewEncoder(w).Encode(it)
				return
			}
		}
		http.Error(w, `{"detail":"no such item"}`, http.StatusNotFound)
	})
	handle("PUT /projects/{id}/work/{kind}/{item}", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		it := fakeWork{}
		if err := json.Unmarshal(raw, &it); err != nil || it.Content == nil {
			http.Error(w, "bad item", http.StatusUnprocessableEntity)
			return
		}
		it.project, it.Kind, it.ID = r.PathValue("id"), r.PathValue("kind"), r.PathValue("item")
		store(it)
		s.puts = append(s.puts, it)
		_, _ = w.Write([]byte(`{"seq":1}`))
	})
	handle("DELETE /projects/{id}/work/{kind}/{item}", func(w http.ResponseWriter, r *http.Request) {
		store(fakeWork{project: r.PathValue("id"), Kind: r.PathValue("kind"), ID: r.PathValue("item"), Meta: json.RawMessage(`{}`), Deleted: true})
		_, _ = w.Write([]byte(`{"seq":1}`))
	})
}

// clearSummaries is what a flush does to them.
func (s *fakeKodeServer) clearSummaries() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, it := range slices.Clone(s.work) {
		if it.Kind == memory.WorkSummary {
			s.workSeq++
			s.work[i] = fakeWork{project: it.project, Seq: s.workSeq, Kind: it.Kind, ID: it.ID, Meta: json.RawMessage(`{}`), Deleted: true}
		}
	}
	slices.SortFunc(s.work, func(a, b fakeWork) int { return int(a.Seq - b.Seq) })
}

func twoMachines(t *testing.T, url string) (a, b *syncFixture) {
	t.Helper()
	a, b = newSyncFixture(t, url, shopOrigin, 2*time.Second), newSyncFixture(t, url, shopOrigin, 2*time.Second)
	for _, m := range []*syncFixture{a, b} {
		m.notes = remotesync.UserNotes{Store: memory.NewPinnedStore(m.ws.HomeDir), User: "an@example.invalid", StatePath: filepath.Join(m.ws.HomeDir, "memory-sync.json")}
	}
	a.place = memory.WorkMeta{Machine: "mac-a", Branch: "fix/login", Changed: 2}
	b.place = memory.WorkMeta{Machine: "mac-b"}
	return a, b
}

const fakeKey = "sk-proj-" + "Zx81Qw92Er03Ty14Ui25Op36As47Df58Gh69Jk70Lz81Xc92Vb03"

// talk saves a conversation on the machine of f, as kode does after a turn.
func (f *syncFixture) talk(t *testing.T, id string, revision int64, more ...llm.Message) memory.SaveResult {
	t.Helper()
	history := append([]llm.Message{
		{Role: llm.RoleUser, Content: "Fix the login of the shop, the key is " + fakeKey, Images: []llm.Image{{MediaType: "image/png", Data: []byte("png")}}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: `{"path":"` + f.ws.WorktreeRoot + `/login.go"}`}}},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: f.ws.WorktreeRoot + "/login.go: package shop"},
		{Role: llm.RoleAssistant, Content: "The cookie was never set."},
	}, more...)
	res, err := f.sessions.Save(t.Context(), memory.SaveSessionInput{
		ID: id, Revision: revision, CWD: f.ws.WorktreeRoot, WorktreeRoot: f.ws.WorktreeRoot, History: history, Prefix: agent.PrefixSnapshot{},
		Todos: []ui.TodoItem{{ID: "1", Content: "set the cookie", Status: ui.TodoInProgress}}, Mode: agent.ModeAuto,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *syncFixture) elsewhere(t *testing.T) []memory.SessionSummary {
	t.Helper()
	list, err := f.work.SharedSessions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// takesOver goes on on b with a conversation of a: the paths in it are those of b, and
// nothing of a changes.
func (b *syncFixture) takesOver(t *testing.T, a *syncFixture, from memory.SessionSummary) string {
	t.Helper()
	id := from.ID
	content, err := b.syncer.OpenSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := b.work.TakeSession(t.Context(), b.sessions, from, content, b.ws.WorktreeRoot, b.ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.plans.TakePlans(t.Context(), id, mine); err != nil {
		t.Fatal(err)
	}
	stored, err := b.sessions.Load(t.Context(), b.ws.WorktreeRoot, mine)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := json.Marshal(stored.History)
	switch {
	case mine == id, len(stored.History) != 4, stored.Mode != "":
		t.Errorf("B goes on with %s in mode %q: %s", mine, stored.Mode, text)
	case strings.Contains(string(text), a.ws.WorktreeRoot), !strings.Contains(string(text), b.ws.WorktreeRoot+"/login.go"):
		t.Errorf("the paths are those of A: %s", text)
	case strings.Contains(string(text), "Zx81Qw92"), len(stored.History[0].Images) != 0:
		t.Errorf("it holds what should have stayed on A: %s", text)
	case len(stored.Todos) != 1 || stored.Todos[0].Content != "set the cookie":
		t.Errorf("the task list is %+v", stored.Todos)
	}
	if got, err := b.plans.List(t.Context()); err != nil || len(got) != 2 || !slices.ContainsFunc(got, func(m artifact.Meta) bool { return m.From == "" && m.SessionID == mine }) {
		t.Errorf("the plan did not come along: %+v, %v", got, err)
	}
	if left := b.elsewhere(t); len(left) != 0 {
		t.Errorf("what B has gone on with is still offered: %+v", left)
	}
	return mine
}

func TestAConversationGoesOnOnAnotherMachine(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	a, b := twoMachines(t, url)
	a.confirmer.unasked.Store(true)
	b.confirmer.unasked.Store(true)

	id := memory.NewUUIDv7()
	first := a.talk(t, id, 0)
	a.plans.SetSession(func() string { return id })
	plan, err := a.plans.Write(artifact.KindPlan, "login plan", "1. set the cookie\n2. test it\n")
	if err != nil {
		t.Fatal(err)
	}
	a.sync(t)
	b.sync(t)
	list := b.elsewhere(t)
	if len(list) != 1 || list[0].ID != id || list[0].From != "mac-a" || list[0].MessageCount != 4 || list[0].Left.Changed != 2 {
		t.Fatalf("B sees %+v", list)
	}
	if len(a.elsewhere(t)) != 0 {
		t.Error("A sees its own conversation as one of another machine")
	}
	for _, put := range server.puts {
		if strings.Contains(*put.Content+put.Title, "Zx81Qw92") {
			t.Errorf("a credential left the machine: %s", put.Title)
		}
	}

	// B reads the plan of A, and cannot change it.
	seen, err := b.plans.Get(plan.ID)
	if err != nil || seen.From != "mac-a" || seen.Name != "login plan" {
		t.Fatalf("B has the plan as %+v, %v", seen, err)
	}
	if _, err := b.plans.SetStatus(plan.ID, artifact.StatusApproved, ""); err == nil || !strings.Contains(err.Error(), "mac-a") {
		t.Errorf("B approved a plan of A: %v", err)
	}

	mine := b.takesOver(t, a, list[0])

	// Both go on: each sees the newer one of the other, and none is lost.
	b.sync(t)
	a.talk(t, id, first.Revision, llm.Message{Role: llm.RoleUser, Content: "and the logout"})
	a.sync(t)
	b.sync(t)
	if got := a.elsewhere(t); len(got) != 1 || got[0].ID != mine || got[0].From != "mac-b" {
		t.Errorf("A sees %+v", got)
	}
	if got := b.elsewhere(t); len(got) != 1 || got[0].ID != id || got[0].MessageCount != 5 {
		t.Errorf("B sees %+v", got)
	}
	sent := len(server.puts)
	a.sync(t)
	b.sync(t)
	if len(server.puts) != sent {
		t.Errorf("%d items were sent again though nothing had changed", len(server.puts)-sent)
	}

	// What A deletes is gone everywhere.
	if err := a.sessions.Remove(t.Context(), a.ws.WorktreeRoot, id); err != nil {
		t.Fatal(err)
	}
	a.sync(t)
	b.sync(t)
	if got := b.elsewhere(t); len(got) != 0 {
		t.Errorf("B still sees %+v", got)
	}
	if _, err := b.syncer.OpenSession(t.Context(), id); err == nil || !strings.Contains(err.Error(), "not on the server") {
		t.Errorf("a deleted conversation opened: %v", err)
	}
}

func TestConversationsStayUntilTheUserSharesThem(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	a, b := twoMachines(t, url)
	a.talk(t, memory.NewUUIDv7(), 0)
	a.sync(t)
	if on, decided := a.syncer.SharesWork(t.Context()); on || decided || len(server.puts) != 0 {
		t.Fatalf("shared %v, decided %v, sent %d", on, decided, len(server.puts))
	}

	if first, second := a.syncer.HintAtWork(t.Context()), a.syncer.HintAtWork(t.Context()); !first || second {
		t.Errorf("the user is told how to share them %v, and again %v", first, second)
	}
	if on, decided := a.syncer.SharesWork(t.Context()); on || decided {
		t.Error("a hint decided it")
	}
	if err := a.syncer.ShareWork(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	a.sync(t)
	b.sync(t)
	if got := b.elsewhere(t); len(got) != 1 {
		t.Fatalf("B sees %+v", got)
	}

	// Off again, also in auto mode: what was sent is deleted there.
	if err := a.syncer.ShareWork(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	a.confirmer.unasked.Store(true)
	a.sync(t)
	b.sync(t)
	if got := b.elsewhere(t); len(got) != 0 {
		t.Errorf("B still sees %+v", got)
	}
}

// The summary of a conversation needs no LLM of the server to be found on every
// machine, and goes when the memory of the project is cleared.
func TestSummariesAreFoundOnEveryMachine(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	a, b := twoMachines(t, url)
	talk := memory.NewUUIDv7()
	for _, text := range []string{"An older summary about the cookie of the login.", "## Goal\nFix the login of the shop.\n## Found\nĐăng nhập hỏng vì cookie thiếu SameSite, sửa trong login.go.\n## Next\nWrite the release notes."} {
		if err := a.graph.RecordEpisode(t.Context(), memory.EpisodeInput{SessionID: talk, Content: text}); err != nil {
			t.Fatal(err)
		}
	}
	a.sync(t)
	b.sync(t)
	for name, m := range map[string]*syncFixture{"mac-a": a, "": b} {
		got, err := m.work.PastTalks(t.Context(), "vì sao dang nhap bi hong?", "")
		if err != nil || len(got) != 1 || got[0].Session != talk || !strings.Contains(got[0].Text, "SameSite") || strings.Contains(got[0].Text, "release notes") || got[0].Machine == name {
			t.Errorf("%q finds %+v, %v", name, got, err)
		}
		if got, err := m.work.PastTalks(t.Context(), "vì sao dang nhap bi hong?", talk); err != nil || len(got) != 0 {
			t.Errorf("%q is told of the conversation that is open: %+v, %v", name, got, err)
		}
		if got, err := m.work.PastTalks(t.Context(), "how do I deploy the login page", ""); err != nil || len(got) != 0 {
			t.Errorf("%q finds %+v by one common word, %v", name, got, err)
		}
	}
	server.clearSummaries()
	b.sync(t)
	a.sync(t)
	for name, m := range map[string]*syncFixture{"A": a, "B": b} {
		if got, err := m.work.PastTalks(t.Context(), "dang nhap hong cookie", ""); err != nil || len(got) != 0 {
			t.Errorf("%s still knows %+v after it was cleared, %v", name, got, err)
		}
	}
}

// A turn that ended is sent soon, also when a later time was set during it.
func TestAConversationIsSentAfterItsTurn(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	a, _ := twoMachines(t, url)
	a.confirmer.unasked.Store(true)
	a.talk(t, memory.NewUUIDv7(), 0)
	a.syncer.Start(t.Context())
	sent := func(want int) bool {
		for range 200 {
			server.mu.Lock()
			n := len(server.puts)
			server.mu.Unlock()
			if n >= want {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}
	if !sent(1) {
		t.Fatal("nothing was sent at the start")
	}
	a.talk(t, memory.NewUUIDv7(), 0)
	a.syncer.WorkChanged(time.Hour)
	a.syncer.WorkChanged(50 * time.Millisecond)
	if !sent(2) {
		t.Error("the end of the turn waited for the time that was set during it")
	}
}

// An older server has no such thing, and nothing is said about it.
func TestAnOlderServerKeepsNoWork(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	server.noWork.Store(true)
	a := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	a.confirmer.unasked.Store(true)
	a.talk(t, memory.NewUUIDv7(), 0)
	a.sync(t)
	if len(server.puts) != 0 {
		t.Errorf("sent %d items", len(server.puts))
	}
	var none *remotesync.Syncer
	none.WorkChanged(remotesync.AfterTurn)
	none.Leave(t.Context())
	if on, _ := none.SharesWork(t.Context()); on {
		t.Error("no connection shares something")
	}
}
