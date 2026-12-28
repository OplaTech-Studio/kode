package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func recallSearch(t *testing.T, f *memoryToolsFixture, query string) (tools.CallOutput, int) {
	t.Helper()
	rec := &agent.MemoryRecall{}
	raw, _ := json.Marshal(map[string]string{"query": query})
	out, err := f.search.Execute(agent.WithMemoryRecall(context.Background(), rec), raw)
	if err != nil || out.IsError {
		t.Fatalf("recall %q = (%+v, %v)", query, out, err)
	}
	return out, rec.Facts
}

func upsertFact(t *testing.T, g *sqlitegraph.Graph, in memory.FactInput) memory.FactRecord {
	t.Helper()
	rec, err := g.UpsertFact(context.Background(), in)
	if err != nil {
		t.Fatalf("UpsertFact(%+v): %v", in, err)
	}
	return rec
}

func TestAutoRecallKeepsCurrentMatchingFactsAndScrubsSecrets(t *testing.T) {
	t.Parallel()
	f := newMemoryToolsFixture(t, nil, nil)
	ctx := context.Background()
	old := upsertFact(t, f.graph, memory.FactInput{Subject: "payments", Relation: "uses_db", Object: "MySQL"})
	upsertFact(t, f.graph, memory.FactInput{Subject: "payments", Relation: "uses_db", Object: "PostgreSQL", SupersedesID: old.ID})
	upsertFact(t, f.graph, memory.FactInput{Subject: "payments", Relation: "requires_rule", Object: "decimal amounts",
		Detail: "staging api_key=hunter2hunter2 and sk-abcdefghijklmnopqrstuv"})
	upsertFact(t, f.graph, memory.FactInput{Subject: "frontend", Relation: "uses", Object: "React"})
	otherFacts(t, f.graph) // more than are shown whatever the question is
	if err := f.graph.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true},
		[]memory.ServerFact{{UUID: "srv-1", Source: "payments", Relation: "DEPLOYED_ON", Target: "Fly", Fact: "payments runs on Fly",
			ValidAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}

	out, n := recallSearch(t, f, "repo payments refund")
	if n != 3 || out.Summary != "3 facts" {
		t.Fatalf("want 3 recalled facts, got %d (%q):\n%s", n, out.Summary, out.Content)
	}
	if !strings.HasPrefix(out.Content, "Facts recalled automatically for this request; verify before relying on them.\nmemory_search: ") {
		t.Fatalf("missing header or memory_search format:\n%s", out.Content)
	}
	for _, want := range []string{"-[uses_db]-> PostgreSQL", "-[requires_rule]-> decimal amounts", "[server]", "(valid_from 2026-12-01)"} {
		if !strings.Contains(out.Content, want) {
			t.Errorf("recall misses %q:\n%s", want, out.Content)
		}
	}
	for _, leak := range []string{"MySQL", "React", "hunter2", "sk-abcdefghijklmnopqrstuv"} {
		if strings.Contains(out.Content, leak) {
			t.Errorf("recall must not show %q:\n%s", leak, out.Content)
		}
	}

	if _, n := recallSearch(t, f, "kubernetes ingress"); n != 0 {
		t.Fatalf("unrelated query recalled %d facts", n)
	}
}

// otherFacts makes the project one with more than a few facts.
func otherFacts(t *testing.T, g *sqlitegraph.Graph) {
	t.Helper()
	for i := range 9 {
		upsertFact(t, g, memory.FactInput{Subject: fmt.Sprintf("module%d", i), Relation: "written_in", Object: "Rust"})
	}
}

// The words of a question need not be those of the facts, which may even be in
// another language. A project with only a few facts shows them all.
func TestAFewFactsAreAllShownFirst(t *testing.T) {
	t.Parallel()
	port := memory.FactInput{Subject: "shop service", Relation: "listens_on", Object: "8443"}
	for name, tc := range map[string]struct {
		prepare func(f *memoryToolsFixture, remote *fakeRemote)
		facts   int
	}{
		"a few":         {func(f *memoryToolsFixture, _ *fakeRemote) { upsertFact(t, f.graph, port) }, 1},
		"many":          {func(f *memoryToolsFixture, _ *fakeRemote) { upsertFact(t, f.graph, port); otherFacts(t, f.graph) }, 0},
		"none anywhere": {func(*memoryToolsFixture, *fakeRemote) { /* nothing is known */ }, 0},
		"on their way from the server": {func(f *memoryToolsFixture, remote *fakeRemote) {
			remote.arrive = func() { upsertFact(t, f.graph, port) }
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			remote := &fakeRemote{}
			f := newMemoryToolsFixture(t, nil, remote)
			tc.prepare(f, remote)
			out, n := recallSearch(t, f, "dịch vụ nghe cổng")
			if n != tc.facts || strings.Contains(out.Content, "8443") != (tc.facts > 0) {
				t.Errorf("%d facts, want %d:\n%s", n, tc.facts, out.Content)
			}
		})
	}
}

func TestAutoRecallWithMemoryOffFindsNothingQuietly(t *testing.T) {
	t.Parallel()
	list, err := memory.NewProvider(memory.ProviderOptions{}).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rec := &agent.MemoryRecall{}
	out, err := list[0].Execute(agent.WithMemoryRecall(context.Background(), rec), json.RawMessage(`{"query":"payments"}`))
	if err != nil || out.IsError || rec.Facts != 0 {
		t.Fatalf("recall without an engine = (%+v, %v, %d facts), want an empty quiet result", out, err, rec.Facts)
	}
}

func TestAutoRecallIsBoundedInCountAndSize(t *testing.T) {
	t.Parallel()
	f := newMemoryToolsFixture(t, nil, nil)
	for i := range 20 {
		upsertFact(t, f.graph, memory.FactInput{Subject: "payments", Relation: "requires_rule",
			Object: fmt.Sprintf("rule %d", i), Detail: strings.Repeat("long detail ", 400)})
	}
	out, n := recallSearch(t, f, "payments")
	if n != 8 || len(out.Content) > 6200 {
		t.Fatalf("recall = %d facts, %d bytes; want 8 facts within about 1.5k tokens", n, len(out.Content))
	}
	// The model's own memory_search is not cut by the recall bounds.
	full, err := f.search.Execute(context.Background(), json.RawMessage(`{"query":"payments","limit":20}`))
	if err != nil || full.Summary != "20 facts" {
		t.Fatalf("model search = (%q, %v), want 20 facts", full.Summary, err)
	}
}

// fakeMemoryLLM answers with scripted tool calls, then a final reply, and
// keeps every request.
type fakeMemoryLLM struct {
	mu    sync.Mutex
	calls [][]llm.ToolCall
	reqs  []llm.ChatRequest
}

func (c *fakeMemoryLLM) StreamChat(_ context.Context, req llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reqs = append(c.reqs, req)
	msg := llm.Message{Role: llm.RoleAssistant, Content: "done"}
	if len(c.calls) > 0 {
		msg = llm.Message{Role: llm.RoleAssistant, ToolCalls: c.calls[0]}
		c.calls = c.calls[1:]
	}
	return llm.ChatResponse{Message: msg}, nil
}

func (*fakeMemoryLLM) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, errors.New("no embeddings")
}

type fakeMemoryRouter struct{ client llm.Client }

func (r fakeMemoryRouter) Main() (llm.Client, config.ModelSpec, error) {
	return r.client, config.ModelSpec{Model: "m", ContextWindow: 128000}, nil
}
func (r fakeMemoryRouter) Fast() (llm.Client, config.ModelSpec, error)    { return r.Main() }
func (r fakeMemoryRouter) Compact() (llm.Client, config.ModelSpec, error) { return r.Main() }
func (fakeMemoryRouter) RecordUsage(config.ModelSpec, llm.TokenUsage)     {}

// newMemorySession starts a kode-like main session over the state.db at
// dbPath: a fresh graph, tool registry, prefix and loop, as a new process would.
func newMemorySession(t *testing.T, ws config.WorkspacePaths, client llm.Client) (*agent.Session, *agent.Loop) {
	t.Helper()
	reg := tools.NewRegistry(nil)
	graph := sqlitegraph.New(sqlitegraph.Options{DB: openMemoryTestDB(t, ws.StateDBPath)})
	if err := reg.RegisterProvider(context.Background(), memory.NewProvider(memory.ProviderOptions{Engine: graph})); err != nil {
		t.Fatal(err)
	}
	exec := tools.AsAgentExecutor(reg)
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{
		BaseSystemPrompt: "You are kode.",
		HomeKodeDir:      ws.HomeDir,
		WorktreeRoot:     ws.WorktreeRoot,
		ProjectStateDir:  ws.ProjectStateDir,
		Tools:            exec.Specs(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return sess, agent.NewLoop(agent.LoopOptions{Session: sess, Router: fakeMemoryRouter{client}, Executor: exec})
}

// A rule recorded in one session reaches the first request of the next one
// without the model choosing to search, as in kode -p.
func TestRulesRecordedInOneSessionReachTheNextSessionsFirstRequest(t *testing.T) {
	t.Parallel()
	ws := newToolsWorkspace(t)
	rules := []map[string]string{
		{"subject": "exported helpers", "relation": "must_live_in", "object": "bench_helpers.go", "detail": "never in mux.go or route.go"},
		{"subject": "sentinel errors", "relation": "must_be_named", "object": "ErrBench prefix", "detail": "package-level vars made with errors.New"},
		{"subject": "tests for new code", "relation": "must_live_in", "object": "bench_helpers_test.go", "detail": "test names start with TestBench"},
	}
	var upserts []llm.ToolCall
	for i, r := range rules {
		raw, _ := json.Marshal(r)
		upserts = append(upserts, llm.ToolCall{ID: fmt.Sprintf("up%d", i), Name: "memory_upsert", Arguments: string(raw)})
	}
	first := &fakeMemoryLLM{calls: [][]llm.ToolCall{upserts}}
	_, loop1 := newMemorySession(t, ws, first)
	if _, err := loop1.RunTurn(context.Background(), "Record these project decisions.", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	// Session 1 had nothing to recall yet.
	if n := len(first.reqs[0].Messages); n != 2 {
		t.Fatalf("session 1 first request has %d messages, want 2", n)
	}

	second := &fakeMemoryLLM{}
	sess2, loop2 := newMemorySession(t, ws, second)
	task := "Add an exported helper RouteTemplates(r *Router) ([]string, error) that returns the path templates of all " +
		"routes in the order Router.Walk visits them, skipping routes that have no path template. If the router has " +
		"no routes at all, return nil and a sentinel error. Add tests. Follow this project's conventions and the " +
		"decisions we recorded in earlier sessions."
	if _, err := loop2.RunTurn(context.Background(), task, agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	msgs := second.reqs[0].Messages
	if len(msgs) != 4 || msgs[1].Content != task || msgs[2].ToolCalls[0].Name != "memory_search" || msgs[3].Role != llm.RoleTool {
		t.Fatalf("first request of session 2 = %+v", msgs)
	}
	for _, r := range rules {
		if !strings.Contains(msgs[3].Content, r["object"]) {
			t.Errorf("rule %q missing from the first request:\n%s", r["object"], msgs[3].Content)
		}
		if strings.Contains(msgs[0].Content, r["object"]) {
			t.Errorf("rule %q leaked into the frozen system prefix", r["object"])
		}
	}

	// The recall is saved and resumed like any tool call.
	store := memory.NewSessionStore(openMemoryTestDB(t, ws.StateDBPath))
	saved, err := store.Save(context.Background(), memory.SaveSessionInput{
		ID: memory.NewUUIDv7(), CWD: ws.WorktreeRoot, WorktreeRoot: ws.WorktreeRoot,
		Prefix: sess2.Prefix(), History: sess2.History(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.Resume(context.Background(), ws.WorktreeRoot, saved.ID, sess2.PrefixOptionsSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if h := res.Session.History; len(h) != 4 || h[1].ToolCalls[0].ID != msgs[2].ToolCalls[0].ID || h[2].Content != msgs[3].Content {
		t.Fatalf("resumed history lost the recall: %+v", h)
	}
}

// Clipping a detail must not cut a credential into a piece too short to be
// recognized as one.
func TestAutoRecallLeavesNoPartOfASecretItClips(t *testing.T) {
	t.Parallel()
	f := newMemoryToolsFixture(t, nil, nil)
	upsertFact(t, f.graph, memory.FactInput{Subject: "payments", Relation: "requires_rule", Object: "a gateway token",
		Detail: strings.Repeat("x ", 145) + "sk-zebra0123456789abcdefghij"})

	out, n := recallSearch(t, f, "payments")
	if n != 1 || strings.Contains(out.Content, "sk-zebra") {
		t.Fatalf("recalled %d facts:\n%s", n, out.Content)
	}
}

func TestALaterRecallShowsOnlyWhatIsNewAndClearlyMeant(t *testing.T) {
	t.Parallel()
	f := newMemoryToolsFixture(t, nil, nil)
	ledger := upsertFact(t, f.graph, memory.FactInput{Subject: "ledger", Relation: "rounds", Object: "half even", Detail: "refund amounts too"})
	upsertFact(t, f.graph, memory.FactInput{Subject: "ledger", Relation: "lives_in", Object: "Postgres"})
	search := func(known ...string) (string, int) {
		rec := &agent.MemoryRecall{Known: func(id string) bool { return slices.Contains(known, id) }}
		out, err := f.search.Execute(agent.WithMemoryRecall(t.Context(), rec), json.RawMessage(`{"query":"round refund amounts ledger"}`))
		if err != nil {
			t.Fatal(err)
		}
		return out.Content, rec.Facts
	}
	if out, n := search(); n != 1 || !strings.Contains(out, "half even") {
		t.Errorf("%d facts, want the one that shares more than a word:\n%s", n, out)
	}
	if out, n := search(ledger.ID); n != 0 {
		t.Errorf("told again:\n%s", out)
	}
}

// Another machine has replaced a fact, and the sync that brings that runs while the user
// sends the first message.
func TestTheFirstRecallWaitsForWhatIsOnItsWay(t *testing.T) {
	t.Parallel()
	remote := &fakeRemote{}
	f := newMemoryToolsFixture(t, nil, remote)
	old := upsertFact(t, f.graph, memory.FactInput{Subject: "payments", Relation: "uses_db", Object: "MySQL"})
	otherFacts(t, f.graph)
	remote.arrive = func() {
		upsertFact(t, f.graph, memory.FactInput{Subject: "payments", Relation: "uses_db", Object: "PostgreSQL", SupersedesID: old.ID})
	}
	if out, _ := recallSearch(t, f, "payments database"); strings.Contains(out.Content, "MySQL") || !strings.Contains(out.Content, "PostgreSQL") {
		t.Errorf("the replaced fact is shown:\n%s", out.Content)
	}
}

func TestAFactOfTheServerIsNotSaidTwice(t *testing.T) {
	t.Parallel()
	for detail, want := range map[string]string{
		"payments uses db PostgreSQL: since October": "PostgreSQL detail: since October",
		"Payments USES_DB PostgreSQL":                "PostgreSQL\n",
		"payments uses db PostgreSQLite once":        "PostgreSQL detail: payments uses db PostgreSQLite once",
		"since October":                              "PostgreSQL detail: since October",
	} {
		fact := memory.FactRecord{ID: "srv-1", Subject: "payments", Relation: "USES_DB", Object: "PostgreSQL", Detail: detail, Origin: memory.OriginServer}
		f := newMemoryToolsFixture(t, nil, &fakeRemote{alike: []memory.FactRecord{fact}})
		if out, _ := recallSearch(t, f, "payments"); !strings.Contains(out.Content, want) {
			t.Errorf("%q is shown as\n%s", detail, out.Content)
		}
	}
}

func TestALaterRecallKnowsWhatAMessageIsAbout(t *testing.T) {
	t.Parallel()
	f := newMemoryToolsFixture(t, nil, nil)
	upsertFact(t, f.graph, memory.FactInput{Subject: "fix_queue", Relation: "retries", Object: "ba lần", Detail: "chờ gấp đôi sau mỗi lần"})
	upsertFact(t, f.graph, memory.FactInput{Subject: "hàng đợi in", Relation: "stops_when", Object: "hết giấy", Detail: "bấm nút xanh"})
	upsertFact(t, f.graph, memory.FactInput{Subject: "API", Relation: "has_version", Object: "chưa có", Detail: "phiên bản đầu ra tháng ba"})
	for query, want := range map[string]string{
		"hang doi dung":    "hết giấy", // without tone marks, and half of the subject named
		"fixQueue retries": "ba lần",
		"phiên bản python mấy bản phát hành": "", // two common words
		"giấy phép kinh doanh cửa hàng quận": "",
	} {
		rec := &agent.MemoryRecall{Known: func(string) bool { return false }}
		raw, _ := json.Marshal(map[string]string{"query": query})
		out, err := f.search.Execute(agent.WithMemoryRecall(t.Context(), rec), raw)
		if err != nil || rec.Facts > 1 || (rec.Facts == 1) != (want != "") || !strings.Contains(out.Content, want) {
			t.Errorf("%s: %d facts, want %q: %v\n%s", query, rec.Facts, want, err, out.Content)
		}
	}
}

// A server that judges has the facts of this machine too, so what only shares words with
// the message stays out when it is sure of nothing.
func TestALaterRecallLeavesTheJudgmentToTheServer(t *testing.T) {
	t.Parallel()
	for judged, want := range map[bool]int{true: 0, false: 1} {
		f := newMemoryToolsFixture(t, nil, &fakeRemote{judged: judged})
		upsertFact(t, f.graph, memory.FactInput{Subject: "ledger", Relation: "rounds", Object: "half even", Detail: "refund amounts too"})
		rec := &agent.MemoryRecall{Known: func(string) bool { return false }}
		out, err := f.search.Execute(agent.WithMemoryRecall(t.Context(), rec), json.RawMessage(`{"query":"round refund amounts ledger"}`))
		if err != nil || rec.Facts != want {
			t.Errorf("judged %v: %d facts, want %d: %v\n%s", judged, rec.Facts, want, err, out.Content)
		}
	}
}

// The server is asked about a project without facts once, and not with each message: the
// user waits for it.
func TestAProjectWithoutFactsIsLookedUpOnce(t *testing.T) {
	t.Parallel()
	remote := &fakeRemote{}
	f := newMemoryToolsFixture(t, nil, remote)
	ask := func(rec *agent.MemoryRecall) {
		t.Helper()
		if out, err := f.search.Execute(agent.WithMemoryRecall(t.Context(), rec), json.RawMessage(`{"query":"round refund amounts ledger"}`)); err != nil || out.IsError || rec.Facts != 0 {
			t.Fatalf("%+v, %v", out, err)
		}
	}
	first := &agent.MemoryRecall{}
	ask(first)
	ask(&agent.MemoryRecall{Known: func(string) bool { return false }})
	if !first.Empty || remote.searches != 1 {
		t.Errorf("empty %v, the server was asked %d times", first.Empty, remote.searches)
	}
	upsertFact(t, f.graph, memory.FactInput{Subject: "ledger", Relation: "lives_in", Object: "Postgres"})
	ask(&agent.MemoryRecall{Known: func(string) bool { return true }})
	if remote.searches != 2 {
		t.Errorf("with a fact, the server was asked %d times", remote.searches)
	}
}
