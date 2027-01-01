package agent_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// recallFixture is a main loop whose memory_search answers automatic recalls
// with facts fixed by the test.
type recallFixture struct {
	mu      sync.Mutex
	facts   int // facts an automatic recall returns; -1 fails
	queries []string
	asked   []agent.MemoryRecall
	empty   bool
	client  *dynamicTurnClient
	reqs    []llm.ChatRequest
	exec    *fakeToolExecutor
	sess    *agent.Session
	loop    *agent.Loop
	root    string
}

const recalledLine = "[local] 1. id=f1 payments -[requires_rule]-> decimal amounts"

func newRecallFixture(t *testing.T, facts int, disable bool) *recallFixture {
	t.Helper()
	f := &recallFixture{facts: facts}
	f.exec = &fakeToolExecutor{tools: map[string]fakeTool{
		"memory_search": {
			spec: llm.ToolSpec{Name: "memory_search", Parameters: json.RawMessage(`{"type":"object"}`)},
			risk: agent.ToolRiskReadOnly,
			fn: func(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
				var a struct {
					Query string `json:"query"`
				}
				_ = json.Unmarshal(args, &a)
				f.mu.Lock()
				defer f.mu.Unlock()
				rec := agent.MemoryRecallFromContext(ctx)
				if rec == nil {
					return agent.ToolResult{Content: "model search"}, nil
				}
				f.queries = append(f.queries, a.Query)
				f.asked = append(f.asked, *rec)
				if f.facts < 0 {
					return agent.ToolResult{Content: "memory_search failed: disk I/O error", IsError: true}, nil
				}
				rec.Facts = f.facts
				if rec.Known != nil && rec.Known("f1") {
					rec.Facts = 0
				}
				rec.Empty = f.empty
				if rec.Facts == 0 {
					return agent.ToolResult{Content: "no facts", Summary: "0 facts"}, nil
				}
				return agent.ToolResult{Content: "Facts recalled automatically\n" + recalledLine, Summary: "1 fact"}, nil
			},
		},
	}}
	f.client = &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		f.mu.Lock()
		f.reqs = append(f.reqs, req)
		f.mu.Unlock()
		return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "ok"}}
	}}
	root := filepath.Join(t.TempDir(), "payments-api")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{
		BaseSystemPrompt: "Main",
		WorktreeRoot:     root,
		Tools:            f.exec.Specs(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.sess, f.root = sess, root
	f.loop = agent.NewLoop(agent.LoopOptions{
		Session:           sess,
		Router:            newFakeModelRouter(f.client, f.client, 128000),
		Executor:          f.exec,
		DisableAutoRecall: disable,
	})
	return f
}

func (f *recallFixture) run(t *testing.T, prompt string, hooks agent.TurnHooks) llm.ChatRequest {
	t.Helper()
	before := len(f.reqs)
	if _, err := f.loop.RunTurn(context.Background(), prompt, hooks); err != nil {
		t.Fatalf("RunTurn(%q): %v", prompt, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) != before+1 {
		t.Fatalf("want one model request for %q, got %d", prompt, len(f.reqs)-before)
	}
	return f.reqs[len(f.reqs)-1]
}

// recallCalls returns the memory_search calls in msgs with their results.
func recallCalls(msgs []llm.Message) (calls []llm.ToolCall, results []llm.Message) {
	for i, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.Name == "memory_search" {
				calls = append(calls, tc)
				if i+1 < len(msgs) {
					results = append(results, msgs[i+1])
				}
			}
		}
	}
	return calls, results
}

func TestAutoRecallAddsMemorySearchRightAfterTheFirstUserMessage(t *testing.T) {
	t.Parallel()
	f := newRecallFixture(t, 1, false)

	var started, done []agent.ToolEvent
	req := f.run(t, "Please add a refund endpoint to the payments service", agent.TurnHooks{
		OnToolStart: func(ev agent.ToolEvent) { started = append(started, ev) },
		OnToolDone:  func(ev agent.ToolEvent, _ agent.ToolResult) { done = append(done, ev) },
	})

	msgs := req.Messages
	if len(msgs) != 4 || msgs[1].Role != llm.RoleUser || msgs[2].Role != llm.RoleAssistant || msgs[3].Role != llm.RoleTool {
		t.Fatalf("want system, user, recall call, recall result; got %+v", msgs)
	}
	call := msgs[2].ToolCalls
	if len(call) != 1 || call[0].Name != "memory_search" || call[0].ID != "auto_recall_1" || msgs[3].ToolCallID != call[0].ID {
		t.Fatalf("recall call = %+v, result id %q", call, msgs[3].ToolCallID)
	}
	if !strings.Contains(msgs[3].Content, recalledLine) {
		t.Fatalf("recall result missing the fact:\n%s", msgs[3].Content)
	}
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(call[0].Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args.Query != "refund endpoint payments service" || f.queries[0] != args.Query {
		t.Fatalf("query = %q (executed %q), want the message's content words", args.Query, f.queries)
	}
	if len(started) != 1 || len(done) != 1 || started[0].ToolName != "memory_search" ||
		started[0].CallID != call[0].ID || started[0].Arguments != call[0].Arguments {
		t.Fatalf("recall must show as one tool line: started %+v, done %+v", started, done)
	}
	if hist := f.sess.History(); len(hist) != 4 || hist[1].ToolCalls[0].ID != "auto_recall_1" {
		t.Fatalf("recall must be kept in the session history: %+v", hist)
	}
}

func TestAutoRecallLeavesThePrefixBytesUnchanged(t *testing.T) {
	t.Parallel()
	with := newRecallFixture(t, 1, false)
	without := newRecallFixture(t, 1, true)
	a := with.run(t, "payments refund", agent.TurnHooks{})
	b := without.run(t, "payments refund", agent.TurnHooks{})

	if len(a.Messages) != 4 || len(b.Messages) != 2 {
		t.Fatalf("message counts = %d and %d, want 4 with recall and 2 without", len(a.Messages), len(b.Messages))
	}
	// The worktree dirs differ only by temp path, which the environment
	// section names; with it masked the prefixes must match.
	sysA, _ := json.Marshal(a.Messages[0])
	sysB, _ := json.Marshal(b.Messages[0])
	maskedA := strings.ReplaceAll(string(sysA), with.root, "ROOT")
	maskedB := strings.ReplaceAll(string(sysB), without.root, "ROOT")
	toolsA, _ := json.Marshal(a.Tools)
	toolsB, _ := json.Marshal(b.Tools)
	if maskedA != maskedB || string(toolsA) != string(toolsB) {
		t.Fatalf("frozen prefix differs with recall:\n%s\n%s", maskedA, maskedB)
	}
	if got, err := json.Marshal(with.sess.Prefix().SystemMessage); err != nil || string(got) != string(sysA) {
		t.Fatal("recall changed the system prefix sent to the model")
	}
}

func TestAutoRecallInjectsNothingWhenItShouldNot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		facts   int
		disable bool
		prompt  string
		ran     bool
	}{
		{name: "no fact above the cut-off", facts: 0, prompt: "payments refund", ran: true},
		{name: "auto_recall off", facts: 1, disable: true, prompt: "payments refund"},
		{name: "slash command", facts: 1, prompt: "/review payments"},
		{name: "expanded slash skill", facts: 1, prompt: "<skill name=\"review\">\nReview the payments diff.\n</skill>"},
		{name: "no content words", facts: 1, prompt: "please do it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRecallFixture(t, tc.facts, tc.disable)
			req := f.run(t, tc.prompt, agent.TurnHooks{})
			if len(req.Messages) != 2 {
				t.Fatalf("want only system and user message, got %+v", req.Messages)
			}
			if ran := len(f.queries) == 1; ran != tc.ran {
				t.Fatalf("recall ran = %v, want %v", ran, tc.ran)
			}
		})
	}
}

// "/etc/hosts is wrong" is a message, as it is for the rest of kode, and memory may know what it is about.
func TestAutoRecallForAMessageThatBeginsWithAPath(t *testing.T) {
	t.Parallel()
	req := newRecallFixture(t, 2, false).run(t, "/etc/hosts has the wrong name of the payments server", agent.TurnHooks{})
	if calls, _ := recallCalls(req.Messages); len(calls) != 1 || !strings.Contains(calls[0].Arguments, "payments") {
		t.Errorf("memory is asked %+v", calls)
	}
}

// Whoever begins with a greeting asks the real question second. Memory answers it like
// a first one, and gets it as it was written.
func TestTheFirstRecallIsTheFirstThatFindsSomething(t *testing.T) {
	t.Parallel()
	f := newRecallFixture(t, 0, false)
	f.run(t, "Chào bạn nhé", agent.TurnHooks{})
	if len(f.queries) != 0 {
		t.Fatalf("a greeting was looked up: %q", f.queries)
	}
	f.run(t, "sửa lỗi chính tả trong README", agent.TurnHooks{})
	f.facts = 1
	const question = "Khách được hoàn tiền trong bao lâu?"
	f.run(t, question+"\n\n<attached_files>\nnotes", agent.TurnHooks{})
	f.run(t, "làm tròn số tiền của hóa đơn", agent.TurnHooks{})
	if len(f.asked) != 3 || f.asked[0].Known != nil || f.asked[1].Known != nil || f.asked[2].Known == nil {
		t.Fatalf("asked %+v, want the last one only to be a later recall", f.asked)
	}
	if got := f.asked[1].Question; got != question {
		t.Errorf("the question is %q", got)
	}

	// Where nothing is known at all, the next message is no first one: each of those waits
	// for the server.
	f = newRecallFixture(t, 0, false)
	f.empty = true
	f.run(t, "sửa lỗi chính tả trong README", agent.TurnHooks{})
	f.run(t, question, agent.TurnHooks{})
	if len(f.asked) != 2 || f.asked[1].Known == nil {
		t.Errorf("asked %+v", f.asked)
	}
}

func TestFailedAutoRecallIsShownButNotSent(t *testing.T) {
	t.Parallel()
	f := newRecallFixture(t, -1, false)
	var failed []agent.ToolResult
	req := f.run(t, "payments refund", agent.TurnHooks{
		OnToolDone: func(_ agent.ToolEvent, res agent.ToolResult) { failed = append(failed, res) },
	})
	if len(req.Messages) != 2 || len(failed) != 1 || !failed[0].IsError {
		t.Fatalf("want the failure on screen only: %d messages sent, results %+v", len(req.Messages), failed)
	}
}

func TestAutoRecallRunsOncePerConversation(t *testing.T) {
	t.Parallel()
	f := newRecallFixture(t, 1, false)
	f.run(t, "payments refund", agent.TurnHooks{})
	second := f.run(t, "now the payments ledger", agent.TurnHooks{})
	if calls, _ := recallCalls(second.Messages); len(calls) != 1 || len(f.queries) != 1 {
		t.Fatalf("turn 2 must not recall again: %d calls in history, %d recalls run", len(calls), len(f.queries))
	}

	// A goal for a team is new work, and only its own words are looked for.
	team := f.run(t, "I want a team for this, and you are its lead:\n\n<goal>\nmove the ledger\n</goal>\n\nHow to lead it: spawn members", agent.TurnHooks{})
	if calls, _ := recallCalls(team.Messages); len(calls) != 2 || len(f.queries) != 2 || strings.Contains(f.queries[1], "lead") || !strings.Contains(f.queries[1], "ledger") {
		t.Fatalf("a goal: %d calls, queries %q", len(calls), f.queries)
	}
	f.queries = f.queries[:1]

	// /clear starts a new conversation, which recalls again.
	if err := f.sess.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	cleared := f.run(t, "payments ledger", agent.TurnHooks{})
	if calls, _ := recallCalls(cleared.Messages); len(calls) != 1 || calls[0].ID != "auto_recall_1" || len(f.queries) != 2 {
		t.Fatalf("after /clear want one fresh recall, got %+v (%d run)", calls, len(f.queries))
	}
}

// A long session comes to new subjects, about which something is known too. What
// it has already is not told again, and a short word begins nothing.
func TestAutoRecallFollowsTheSubjectsOfASession(t *testing.T) {
	t.Parallel()
	f := newRecallFixture(t, 0, false)
	f.run(t, "rename the parser package", agent.TurnHooks{})
	f.facts = 1
	f.run(t, "yes, do that", agent.TurnHooks{})
	if len(f.queries) != 1 {
		t.Fatalf("searched for %q", f.queries)
	}
	second := f.run(t, "round the amounts of refunds correctly", agent.TurnHooks{})
	if calls, results := recallCalls(second.Messages); len(calls) != 1 || !strings.Contains(results[0].Content, recalledLine) {
		t.Fatalf("the new subject brought %+v", calls)
	}
	third := f.run(t, "round the amounts of invoices correctly", agent.TurnHooks{})
	if calls, _ := recallCalls(third.Messages); len(calls) != 1 || len(f.queries) != 3 {
		t.Fatalf("told again: %d calls, searched for %q", len(calls), f.queries)
	}
	// A name from code says enough by itself.
	for i, message := range []string{"rename fix_queue", "sửa clientOrderId", "ok làm đi", "xem app.go"} {
		f.run(t, message, agent.TurnHooks{})
		if want := []int{4, 5, 5, 6}[i]; len(f.queries) != want {
			t.Errorf("after %q %d searches, want %d: %q", message, len(f.queries), want, f.queries)
		}
	}
}

func TestAutoRecallRunsOnceAfterResume(t *testing.T) {
	t.Parallel()
	f := newRecallFixture(t, 1, false)
	f.run(t, "payments refund", agent.TurnHooks{})
	saved := f.sess.History()

	// A resumed session (the REPL /resume or kode -p --resume) recalls with
	// its first new message only.
	g := newRecallFixture(t, 1, false)
	g.sess.Restore(g.sess.Prefix(), saved)
	first := g.run(t, "payments ledger", agent.TurnHooks{})
	g.run(t, "payments ledger again", agent.TurnHooks{})

	calls, results := recallCalls(first.Messages)
	if len(g.queries) != 1 || len(calls) != 2 {
		t.Fatalf("want the saved recall plus one new one: %d calls in history, %d recalls run", len(calls), len(g.queries))
	}
	if calls[1].ID != "auto_recall_5" || results[1].Role != llm.RoleTool || first.Messages[len(first.Messages)-3].Content != "payments ledger" {
		t.Fatalf("new recall must follow the new user message with an id from its position: %+v", first.Messages)
	}
}

func TestAutoRecallToolCallIDIsDeterministic(t *testing.T) {
	t.Parallel()
	ids := make([]string, 2)
	for i := range ids {
		f := newRecallFixture(t, 1, false)
		f.sess.AddUserContext("$ ls\nmain.go")
		calls, _ := recallCalls(f.run(t, "payments refund", agent.TurnHooks{}).Messages)
		if len(calls) != 1 {
			t.Fatalf("want one recall, got %+v", calls)
		}
		ids[i] = calls[0].ID + " " + calls[0].Arguments
	}
	if ids[0] != ids[1] || !strings.HasPrefix(ids[0], "auto_recall_1 ") || strings.Contains(ids[0], "main.go") {
		t.Fatalf("ids = %q; want equal ids and a query without the bash-mode context", ids)
	}
}

func TestSubagentsDoNotRecall(t *testing.T) {
	t.Parallel()
	f := newRecallFixture(t, 1, false)
	var mu sync.Mutex
	var subReqs [][]llm.Message
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		sys := req.Messages[0].Content
		last := req.Messages[len(req.Messages)-1]
		reply := llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(sys, "read-only codebase explorer"), strings.Contains(sys, "focused kode task sub-agent"):
			subReqs = append(subReqs, req.Messages)
			return reply
		default:
			if last.Role == llm.RoleTool && strings.HasPrefix(last.ToolCallID, "auto_recall") {
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "c1", Name: "explore_codebase", Arguments: `{"query":"payments refund flow"}`},
					{ID: "c2", Name: "task", Arguments: `{"description":"refund","prompt":"payments refund flow"}`},
				}}}
			}
			return reply
		}
	}}
	router := newFakeModelRouter(client, client, 128000)
	exec := agent.NewExecutorWithSubagents(f.exec, agent.SubagentOptions{Router: router})
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})
	if _, err := loop.RunTurn(context.Background(), "payments refund", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(subReqs) != 2 {
		t.Fatalf("want one request each from the explore and task sub-agents, got %d", len(subReqs))
	}
	for _, msgs := range subReqs {
		if calls, _ := recallCalls(msgs); len(calls) != 0 {
			t.Fatalf("sub-agent recalled memory: %+v", msgs)
		}
	}
	if len(f.queries) != 1 {
		t.Fatalf("only the main agent may recall, ran %d times", len(f.queries))
	}
}
