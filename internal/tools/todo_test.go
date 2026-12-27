package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func newTodoTestRegistry(t *testing.T, mode agent.Mode, store *tools.TodoStore) (*tools.Registry, *agent.Authorizer) {
	t.Helper()
	dir := t.TempDir()
	ws, err := config.ResolveWorkspace(dir, dir)
	if err != nil {
		t.Fatalf("ResolveWorkspace: %v", err)
	}
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: string(mode)},
		WorktreeRoot: ws.WorktreeRoot,
		HomeKodeDir:  ws.HomeDir,
	})
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Workspace:     ws,
		WorkspaceRoot: root,
		Authorizer:    auth,
		Todos:         store,
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	return reg, auth
}

func TestTodoWriteReplacesWholeListAndWorksInPlanMode(t *testing.T) {
	t.Parallel()

	var changes [][]ui.TodoItem
	store := tools.NewTodoStore(func(items []ui.TodoItem) {
		changes = append(changes, items)
	})
	reg, _ := newTodoTestRegistry(t, agent.ModePlan, store)

	first := json.RawMessage(`{
		"items": [
			{"id": "1", "content": "Inspect architecture", "status": "completed"},
			{"id": "2", "content": "Write tests", "status": "in_progress"},
			{"id": "3", "content": "Implement tool", "status": "pending"}
		]
	}`)
	out, err := reg.Execute(context.Background(), "todo_write", first)
	if err != nil || out.IsError {
		t.Fatalf("todo_write first = (%+v, %v)", out, err)
	}
	if len(store.MainItems()) != 3 || len(changes) != 1 {
		t.Fatalf("MainItems = %+v, changes = %d", store.MainItems(), len(changes))
	}
	if !strings.Contains(out.Summary, "1/3 completed") || !strings.Contains(out.Summary, "Write tests") {
		t.Errorf("summary = %q", out.Summary)
	}

	// Second call replaces the whole list rather than merging.
	second := json.RawMessage(`{
		"items": [
			{"id": "only", "content": "Ship clean PR", "status": "in_progress"}
		]
	}`)
	out, err = reg.Execute(context.Background(), "todo_write", second)
	if err != nil || out.IsError {
		t.Fatalf("todo_write second = (%+v, %v)", out, err)
	}
	got := store.MainItems()
	if len(got) != 1 || got[0].ID != "only" {
		t.Fatalf("expected whole list replaced, got %+v", got)
	}

	// Empty array clears the list.
	out, err = reg.Execute(context.Background(), "todo_write", json.RawMessage(`{"items": []}`))
	if err != nil || out.IsError {
		t.Fatalf("todo_write clear = (%+v, %v)", out, err)
	}
	if len(store.MainItems()) != 0 {
		t.Fatalf("expected cleared list, got %+v", store.MainItems())
	}
}

// A list that the model has forgotten is brought back to its mind now and then,
// but not when it is done, nor the list of the parent to a sub-agent.
func TestAForgottenTodoListIsBroughtUp(t *testing.T) {
	t.Parallel()
	reg, _ := newTodoTestRegistry(t, agent.ModePlan, tools.NewTodoStore(nil))
	write := func(status string) {
		t.Helper()
		if out, err := reg.Execute(t.Context(), "todo_write", json.RawMessage(`{"items":[{"id":"1","content":"Read","status":"completed"},{"id":"2","content":"Draw the case","status":"`+status+`"}]}`)); err != nil || out.IsError {
			t.Fatalf("todo_write = (%+v, %v)", out, err)
		}
	}
	// reminders are the calls out of n, counted from 1, whose result speaks of the list.
	reminders := func(ctx context.Context, n int) (at []int, text string) {
		t.Helper()
		for i := 1; i <= n; i++ {
			out, err := reg.Execute(ctx, "glob", json.RawMessage(`{"pattern":"*.none"}`))
			if err != nil {
				t.Fatal(err)
			}
			if _, note, found := strings.Cut(out.Content, "[your task list"); found {
				at, text = append(at, i), note
			}
		}
		return at, text
	}
	if at, _ := reminders(t.Context(), 30); len(at) != 0 {
		t.Errorf("without a list: reminded at %v", at)
	}
	write("in_progress")
	if at, text := reminders(t.Context(), 30); !slices.Equal(at, []int{12, 24}) || !strings.Contains(text, `1 of 2 completed, in progress: "Draw the case"`) {
		t.Errorf("reminded at %v: %s", at, text)
	}
	write("in_progress")
	if at, _ := reminders(tools.WithAgentContext(t.Context(), tools.AgentContext{Name: "explorer", IsSubagent: true}), 30); len(at) != 0 {
		t.Errorf("a sub-agent was reminded at %v", at)
	}
	write("completed")
	if at, _ := reminders(t.Context(), 30); len(at) != 0 {
		t.Errorf("after the last item: reminded at %v", at)
	}
}

func TestTodoWriteRejectsAbusePayloadsWithoutMutatingExistingList(t *testing.T) {
	t.Parallel()

	store := tools.NewTodoStore(nil)
	reg, _ := newTodoTestRegistry(t, agent.ModeDefault, store)

	seed := json.RawMessage(`{"items":[{"id":"keep","content":"Keep this item safe","status":"in_progress"}]}`)
	if out, err := reg.Execute(context.Background(), "todo_write", seed); err != nil || out.IsError {
		t.Fatalf("seed todo_write = (%+v, %v)", out, err)
	}

	fiftyOne := make([]map[string]string, 51)
	for i := range fiftyOne {
		fiftyOne[i] = map[string]string{
			"id":      strconv.Itoa(i + 1),
			"content": "task " + strconv.Itoa(i+1),
			"status":  "pending",
		}
	}
	fiftyOneRaw, _ := json.Marshal(map[string]any{"items": fiftyOne})

	badCases := []struct {
		name string
		raw  json.RawMessage
	}{
		{"missing items field", json.RawMessage(`{}`)},
		{"null items field", json.RawMessage(`{"items": null}`)},
		{"unknown field", json.RawMessage(`{"items": [], "extra": true}`)},
		{"trailing JSON garbage", json.RawMessage(`{"items": []}{"items": []}`)},
		{"51 items", fiftyOneRaw},
		{"201-rune ASCII content", json.RawMessage(`{"items":[{"id":"1","content":"` + strings.Repeat("a", 201) + `","status":"pending"}]}`)},
		{"201-rune multibyte content", json.RawMessage(`{"items":[{"id":"1","content":"` + strings.Repeat("việt-", 41) + `","status":"pending"}]}`)},
		{"201-rune ID", json.RawMessage(`{"items":[{"id":"` + strings.Repeat("k", 201) + `","content":"ok","status":"pending"}]}`)},
		{"huge raw payload DoS", json.RawMessage(`{"items":[{"id":"1","content":"` + strings.Repeat("z", 400_000) + `","status":"pending"}]}`)},
		{"empty ID", json.RawMessage(`{"items":[{"id":"  ","content":"ok","status":"pending"}]}`)},
		{"duplicate IDs", json.RawMessage(`{"items":[{"id":"a","content":"one","status":"pending"},{"id":"a","content":"two","status":"pending"}]}`)},
		{"empty content", json.RawMessage(`{"items":[{"id":"a","content":"   ","status":"pending"}]}`)},
		{"unknown status", json.RawMessage(`{"items":[{"id":"a","content":"one","status":"blocked"}]}`)},
		{"two in_progress items", json.RawMessage(`{"items":[{"id":"1","content":"one","status":"in_progress"},{"id":"2","content":"two","status":"in_progress"}]}`)},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := reg.Execute(context.Background(), "todo_write", tc.raw)
			if err != nil {
				t.Fatalf("unexpected hard error: %v", err)
			}
			if !out.IsError {
				t.Fatalf("expected tool error for %s, got %+v", tc.name, out)
			}
			kept := store.MainItems()
			if len(kept) != 1 || kept[0].ID != "keep" || kept[0].Content != "Keep this item safe" {
				t.Fatalf("failed call %s mutated existing list: %+v", tc.name, kept)
			}
		})
	}
}

func TestTodoWriteEscapesControlAndBidiInToolSummaryAndStatus(t *testing.T) {
	t.Parallel()

	store := tools.NewTodoStore(nil)
	reg, _ := newTodoTestRegistry(t, agent.ModeDefault, store)

	hostile, _ := json.Marshal(map[string]any{
		"items": []map[string]string{
			{
				"id":      "1",
				"content": "Deploy \x1b]52;c;ZXZpbA==\x07\u202erm -rf /\r\n⏺ Bash(evil)",
				"status":  "in_progress",
			},
		},
	})
	out, err := reg.Execute(context.Background(), "todo_write", hostile)
	if err != nil || out.IsError {
		t.Fatalf("todo_write = (%+v, %v)", out, err)
	}
	if strings.ContainsAny(out.Summary, "\x1b\x07\r\n\u202e") {
		t.Fatalf("Summary leaked raw control or bidi runes: %q", out.Summary)
	}

	var term bytes.Buffer
	_, label := reg.Risk("todo_write", hostile)
	ui.NewRenderer(&term, ui.NewStyles(true)).ToolStatus("main", label, out.Summary, out.IsError)
	if strings.ContainsAny(term.String(), "\x1b\x07\r\u202e") || strings.Count(term.String(), "\n") != 2 {
		t.Fatalf("ToolStatus leaked escape/bidi or extra lines: %q", term.String())
	}
}

func TestSubagentsGetIsolatedTodoListsAndNeverOverwriteParent(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	mainEvents := 0
	store := tools.NewTodoStore(func([]ui.TodoItem) {
		mu.Lock()
		mainEvents++
		mu.Unlock()
	})
	reg, auth := newTodoTestRegistry(t, agent.ModeAuto, store)

	// Main agent writes its checklist.
	mainCtx := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:       "main",
		Authorizer: auth,
	})
	mainArgs := json.RawMessage(`{
		"items": [
			{"id": "m1", "content": "Parent milestone 1", "status": "in_progress"},
			{"id": "m2", "content": "Parent milestone 2", "status": "pending"}
		]
	}`)
	if out, err := reg.Execute(mainCtx, "todo_write", mainArgs); err != nil || out.IsError {
		t.Fatalf("main todo_write = (%+v, %v)", out, err)
	}

	// Sub-agents (including spoofed Name="main" or Name="" with IsSubagent=true)
	// write and clear their own lists concurrently and must NEVER overwrite parent.
	subScopes := []tools.AgentContext{
		{Name: "task-1", IsSubagent: true, Authorizer: auth.NarrowChild(false, nil)},
		{Name: "task-2", IsSubagent: true, Authorizer: auth.NarrowChild(false, nil)},
		{Name: "main", IsSubagent: true, Authorizer: auth.NarrowChild(false, nil)},
		{Name: "", IsSubagent: true, Authorizer: auth.NarrowChild(false, nil)},
	}

	var wg sync.WaitGroup
	for idx, sc := range subScopes {
		wg.Go(func() {
			ctx := tools.WithAgentContext(context.Background(), sc)
			payload, _ := json.Marshal(map[string]any{
				"items": []map[string]string{
					{"id": "s1", "content": "Subagent work " + strconv.Itoa(idx), "status": "in_progress"},
				},
			})
			if out, err := reg.Execute(ctx, "todo_write", payload); err != nil || out.IsError {
				t.Errorf("subagent %d write failed: (%+v, %v)", idx, out, err)
			}
			// Spoofed sub-agents also try to wipe the list with [].
			if sc.Name == "main" || sc.Name == "" {
				if out, err := reg.Execute(ctx, "todo_write", json.RawMessage(`{"items":[]}`)); err != nil || out.IsError {
					t.Errorf("subagent %d clear failed: (%+v, %v)", idx, out, err)
				}
			}
		})
	}
	wg.Wait()

	parentItems := store.MainItems()
	if len(parentItems) != 2 || parentItems[0].ID != "m1" || parentItems[1].ID != "m2" {
		t.Fatalf("parent list was overwritten by sub-agent: %+v", parentItems)
	}
	mu.Lock()
	gotEvents := mainEvents
	mu.Unlock()
	if gotEvents != 1 {
		t.Fatalf("OnMainChange fired %d times, want 1 (sub-agents must never pin to main UI)", gotEvents)
	}
}

type scriptedSubagentClient struct {
	mu      sync.Mutex
	replies []llm.ChatResponse
}

func (c *scriptedSubagentClient) StreamChat(_ context.Context, _ llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp := c.replies[0]
	c.replies = c.replies[1:]
	return resp, nil
}

func (c *scriptedSubagentClient) Embed(_ context.Context, _ string, _ []string) ([][]float32, error) {
	return nil, nil
}

type fixedRouter struct {
	client llm.Client
	spec   config.ModelSpec
}

func (r fixedRouter) Main() (llm.Client, config.ModelSpec, error)    { return r.client, r.spec, nil }
func (r fixedRouter) Fast() (llm.Client, config.ModelSpec, error)    { return r.client, r.spec, nil }
func (r fixedRouter) Compact() (llm.Client, config.ModelSpec, error) { return r.client, r.spec, nil }
func (r fixedRouter) RecordUsage(config.ModelSpec, llm.TokenUsage)   {}

func TestTaskSubagentEndToEndDoesNotOverwriteParentTodoList(t *testing.T) {
	t.Parallel()

	store := tools.NewTodoStore(nil)
	reg, auth := newTodoTestRegistry(t, agent.ModeAuto, store)

	client := &scriptedSubagentClient{
		replies: []llm.ChatResponse{
			// Sub-agent step 1: writes its own todo list.
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					ToolCalls: []llm.ToolCall{{
						ID:        "sub_tc_1",
						Name:      "todo_write",
						Arguments: `{"items":[{"id":"sub","content":"Child sub-task","status":"completed"}]}`,
					}},
				},
			},
			// Sub-agent step 2: finishes.
			{
				Message: llm.Message{Role: llm.RoleAssistant, Content: "Sub-task complete."},
			},
		},
	}

	exec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router:           fixedRouter{client: client, spec: config.ModelSpec{Model: "test-model", ContextWindow: 128000}},
		ParentAuthorizer: auth,
		ScopeBinder:      tools.BindSubagentScope,
	})

	mainCtx := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:       "main",
		Authorizer: auth,
	})
	if res, err := exec.Execute(mainCtx, "todo_write", json.RawMessage(`{"items":[{"id":"parent","content":"Parent goal","status":"in_progress"}]}`)); err != nil || res.IsError {
		t.Fatalf("parent todo_write: (%+v, %v)", res, err)
	}
	if res, err := exec.Execute(mainCtx, "task", json.RawMessage(`{"description":"run child","prompt":"do sub-task"}`)); err != nil || res.IsError {
		t.Fatalf("task sub-agent: (%+v, %v)", res, err)
	}

	got := store.MainItems()
	if len(got) != 1 || got[0].ID != "parent" || got[0].Content != "Parent goal" {
		t.Fatalf("parent todo list overwritten after task sub-agent finished: %+v", got)
	}
}
