package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// taskRunner calls the task tool with a scripted model behind it.
type taskRunner struct {
	exec  *agent.SubagentExecutor
	model *scriptedLoopClient
	auth  *agent.Authorizer
	dir   string
}

func (r *taskRunner) setMode(t *testing.T, mode agent.Mode) {
	t.Helper()
	if err := r.auth.SetMode(mode); err != nil {
		t.Fatal(err)
	}
}

func newTaskRunner(t *testing.T, set func(*agent.SubagentOptions)) *taskRunner {
	t.Helper()
	ws, auth, reg := setupRealWorkspaceTools(t, "acceptEdits", nil, nil)
	model := &scriptedLoopClient{}
	opts := agent.SubagentOptions{
		Router:           newFakeModelRouter(model, model, 128000),
		ParentAuthorizer: auth,
		WorktreeRoot:     ws.WorktreeRoot,
		ScopeBinder:      tools.BindSubagentScope,
	}
	if set != nil {
		set(&opts)
	}
	return &taskRunner{exec: agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), opts), model: model, auth: auth, dir: ws.WorktreeRoot}
}

func (r *taskRunner) run(t *testing.T, args map[string]any, steps ...scriptedStep) agent.ToolResult {
	t.Helper()
	if args["description"] == nil {
		args["description"] = "label"
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	r.model.steps = steps
	res, err := r.exec.Execute(t.Context(), "task", raw)
	if err != nil {
		t.Fatal(err)
	}
	if left := len(r.model.steps); left != 0 {
		t.Fatalf("%d scripted answers were not asked for; the result is %+v", left, res)
	}
	return res
}

func callStep(name, args string) scriptedStep {
	return toolResp(llm.ToolCall{ID: "c-" + name, Name: name, Arguments: args})
}

func TestResumedTaskGoesOnWhereItStopped(t *testing.T) {
	t.Parallel()
	r := newTaskRunner(t, nil)
	if err := os.WriteFile(filepath.Join(r.dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	first := r.run(t, map[string]any{"prompt": "make it two"},
		callStep("read_file", `{"path":"a.txt"}`),
		callStep("edit_file", `{"path":"a.txt","old_text":"one","new_text":"two"}`),
		textResp("it is two"))
	if want := "it is two\n[task-1 changed a.txt; resume \"task-1\" to follow up]"; first.IsError || first.Content != want {
		t.Fatalf("first result = %q, want %q", first.Content, want)
	}
	before := r.model.reqs[len(r.model.reqs)-1]

	// The file was read in the first turn, so the edit needs no second read.
	second := r.run(t, map[string]any{"prompt": "now three", "resume": "task-1"},
		callStep("edit_file", `{"path":"a.txt","old_text":"two","new_text":"three"}`),
		textResp("it is three"))
	if second.IsError || !strings.HasPrefix(second.Content, "it is three\n[task-1 changed a.txt;") {
		t.Fatalf("second result = %+v", second)
	}
	if raw, err := os.ReadFile(filepath.Join(r.dir, "a.txt")); err != nil || string(raw) != "three\n" {
		t.Errorf("a.txt = %q, %v", raw, err)
	}
	after := r.model.reqs[len(r.model.reqs)-2]
	wantStart, _ := json.Marshal(before.Messages)
	gotStart, _ := json.Marshal(after.Messages[:len(before.Messages)])
	if string(gotStart) != string(wantStart) {
		t.Errorf("the follow-up starts differently, so nothing of it is cached:\n%s\nbefore:\n%s", gotStart, wantStart)
	}
	if last := after.Messages[len(after.Messages)-1]; last.Role != llm.RoleUser || last.Content != "now three" {
		t.Errorf("the task was sent %+v, want the prompt as it is", last)
	}

	third := r.run(t, map[string]any{"prompt": "what did you do?", "resume": "task-1"}, textResp("I counted"))
	if want := "I counted\n[task-1 changed no files with its file tools; resume \"task-1\" to follow up]"; third.Content != want {
		t.Errorf("third result = %q, want %q", third.Content, want)
	}
}

func TestResumeNamesAFinishedTaskOfTheSession(t *testing.T) {
	t.Parallel()
	r := newTaskRunner(t, func(o *agent.SubagentOptions) {
		o.CustomAgents = []agent.CustomAgent{{Name: "reviewer", Description: "Reviews", Body: "Review it.", ReadOnly: true}}
	})
	refused := func(args map[string]any, want string) {
		t.Helper()
		if res := r.run(t, args); !res.IsError || !strings.Contains(res.Content, want) {
			t.Errorf("task(%v) = %+v, want it refused with %q", args, res, want)
		}
	}
	refused(map[string]any{"prompt": "p", "resume": "task-1"}, `no finished task "task-1" to resume; start a new one`)

	if res := r.run(t, map[string]any{"prompt": "p", "agent": "reviewer"}, textResp("fine")); res.Content != "fine\n[reviewer-1 ran read-only; resume \"reviewer-1\" to follow up]" {
		t.Fatalf("reviewer = %q", res.Content)
	}
	r.run(t, map[string]any{"prompt": "p"}, textResp("done"))
	refused(map[string]any{"prompt": "p", "resume": "task-9"}, "there is reviewer-1, task-2")
	refused(map[string]any{"prompt": "p", "resume": "task-2", "agent": "reviewer"}, "task-2 goes on as the agent")
	refused(map[string]any{"prompt": "p", "resume": "task-2", "worktree": true}, "task-2 goes on as the agent")

	// The refusals left it there, and a repeated agent is no other agent.
	if res := r.run(t, map[string]any{"prompt": "p", "resume": "reviewer-1", "agent": "reviewer"}, textResp("still fine")); res.IsError {
		t.Errorf("reviewer-1 = %+v", res)
	}
	if res := r.run(t, map[string]any{"prompt": "p", "resume": "task-2"}, textResp("again")); res.IsError {
		t.Errorf("task-2 = %+v", res)
	}
	for range 7 {
		r.run(t, map[string]any{"prompt": "p"}, textResp("done"))
	}
	refused(map[string]any{"prompt": "p", "resume": "reviewer-1"}, "there is task-2, task-3")

	r.exec.ForgetTasks(t.Context())
	refused(map[string]any{"prompt": "p", "resume": "task-2"}, "start a new one")
}

// A task that the main agent waits for has its conversation in use, and nobody to
// tell it more: only one in the background is sent what comes while it runs.
func TestTaskInTheForegroundCannotBeResumedWhileItRuns(t *testing.T) {
	t.Parallel()
	var r *taskRunner
	var inner agent.ToolResult
	answer := func(llm.ChatRequest) llm.ChatResponse { return textResp("first").resp }
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse { return answer(req) }}
	r = newTaskRunner(t, func(o *agent.SubagentOptions) { o.Router = newFakeModelRouter(client, client, 128000) })
	r.run(t, map[string]any{"prompt": "p"})
	answer = func(llm.ChatRequest) llm.ChatResponse {
		inner, _ = r.exec.Execute(context.Background(), "task", json.RawMessage(`{"prompt":"p","resume":"task-1"}`))
		return textResp("second").resp
	}
	if res := r.run(t, map[string]any{"prompt": "p", "resume": "task-1"}); res.IsError {
		t.Fatalf("resume = %+v", res)
	}
	if !inner.IsError || !strings.Contains(inner.Content, `no finished task "task-1"`) {
		t.Errorf("resuming a running task = %+v", inner)
	}
}

// Plan mode began or ended since the task last ran: what it may do now counts.
func TestResumedTaskFollowsTheModeOfTheSession(t *testing.T) {
	t.Parallel()
	r := newTaskRunner(t, nil)
	write := callStep("write_file", `{"path":"new.txt","content":"x\n"}`)
	r.setMode(t, agent.ModePlan)
	res := r.run(t, map[string]any{"prompt": "look"}, write, textResp("blocked"))
	if _, err := os.Stat(filepath.Join(r.dir, "new.txt")); err == nil || !strings.Contains(res.Content, "ran read-only") {
		t.Fatalf("in plan mode: %+v, %v", res, err)
	}
	r.setMode(t, agent.ModeAcceptEdits)
	res = r.run(t, map[string]any{"prompt": "go", "resume": "task-1"}, write, textResp("written"))
	if !strings.Contains(res.Content, "changed new.txt;") {
		t.Errorf("after plan mode: %+v", res)
	}
	r.setMode(t, agent.ModePlan)
	res = r.run(t, map[string]any{"prompt": "more", "resume": "task-1"}, callStep("write_file", `{"path":"other.txt","content":"x\n"}`), textResp("blocked"))
	if _, err := os.Stat(filepath.Join(r.dir, "other.txt")); err == nil || !strings.Contains(res.Content, "ran read-only") {
		t.Errorf("back in plan mode: %+v, %v", res, err)
	}
}

func TestResumedTaskReturnsToItsWorktree(t *testing.T) {
	t.Parallel()
	var opened []string
	var gone error
	r := newTaskRunner(t, func(o *agent.SubagentOptions) {
		o.CustomAgents = []agent.CustomAgent{{Name: "reviewer", Description: "Reviews", Body: "Review it.", ReadOnly: true}}
		o.WorktreeFactory = func(_ context.Context, name string, _ *agent.Authorizer, reopen string) (agent.ToolExecutor, string, func([]string) error, error) {
			opened = append(opened, name+" "+reopen)
			if gone != nil {
				return nil, "", nil, gone
			}
			return &fakeToolExecutor{}, "/wt/" + name, func([]string) error { return errors.New("worktree kept") }, nil
		}
	})
	for i, args := range []map[string]any{
		{"prompt": "p", "worktree": true},
		{"prompt": "p", "resume": "task-1"},
		{"prompt": "p", "resume": "task-1", "worktree": true},
	} {
		want := "[worktree: /wt/task-1]\ndone\n[task-1 changed no files with its file tools; resume \"task-1\" to follow up]\n[worktree kept]"
		if res := r.run(t, args, textResp("done")); res.Content != want {
			t.Errorf("call %d = %q, want %q", i, res.Content, want)
		}
	}
	if want := []string{"task-1 ", "task-1 /wt/task-1", "task-1 /wt/task-1"}; !slices.Equal(opened, want) {
		t.Errorf("worktrees opened: %q, want %q", opened, want)
	}
	// Nothing that cannot change files needs a worktree.
	if res := r.run(t, map[string]any{"prompt": "p", "worktree": true, "agent": "reviewer"}); !res.IsError || !strings.Contains(res.Content, `read-only custom agent "reviewer" cannot run with worktree=true`) {
		t.Errorf("read-only agent with a worktree = %+v", res)
	}
	r.setMode(t, agent.ModePlan)
	if res := r.run(t, map[string]any{"prompt": "p", "resume": "task-1"}); !res.IsError || !strings.Contains(res.Content, "read-only task cannot run with worktree=true") {
		t.Errorf("resumed in plan mode = %+v", res)
	}
	r.setMode(t, agent.ModeAcceptEdits)
	gone = errors.New("its worktree is gone")
	if res := r.run(t, map[string]any{"prompt": "p", "resume": "task-1"}); !res.IsError || res.Content != "task: task-1 cannot go on: its worktree is gone; start a new task" {
		t.Errorf("without its worktree = %+v", res)
	}
}

func TestTaskResultNamesTheFilesItChanged(t *testing.T) {
	t.Parallel()
	r := newTaskRunner(t, nil)
	for _, name := range []string{"gone.txt", "old.txt"} {
		if err := os.WriteFile(filepath.Join(r.dir, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res := r.run(t, map[string]any{"prompt": "p"},
		callStep("read_file", `{"path":"gone.txt"}`),
		callStep("delete_file", `{"path":"gone.txt"}`),
		callStep("move_file", `{"path":"old.txt","new_path":"d/new.txt"}`),
		callStep("write_file", `{"path":"made.txt","content":"x\n"}`),
		callStep("write_file", `{"path":"../outside.txt","content":"x\n"}`),
		textResp("done"))
	if !strings.Contains(res.Content, "[task-1 changed d/new.txt, gone.txt, made.txt, old.txt;") {
		t.Errorf("result = %q", res.Content)
	}

	steps := make([]scriptedStep, 0, 24)
	for i := range 22 {
		steps = append(steps, callStep("write_file", fmt.Sprintf(`{"path":"many/%02d.txt","content":"x\n"}`, i)))
	}
	res = r.run(t, map[string]any{"prompt": "p"}, append(steps, textResp("done"))...)
	if !strings.Contains(res.Content, "many/19.txt and 2 more files;") || strings.Contains(res.Content, "many/20.txt") {
		t.Errorf("result = %q", res.Content)
	}
}

// Whoever cleans up after a task has to know all it did there, also in the turns
// before.
func TestCleanUpOfAWorktreeKnowsTheChangesOfEveryTurn(t *testing.T) {
	t.Parallel()
	var told [][]string
	r := newTaskRunner(t, func(o *agent.SubagentOptions) {
		_, _, reg := setupRealWorkspaceTools(t, "acceptEdits", nil, nil)
		o.WorktreeFactory = func(context.Context, string, *agent.Authorizer, string) (agent.ToolExecutor, string, func([]string) error, error) {
			return tools.AsAgentExecutor(reg), "/wt", func(changed []string) error { told = append(told, changed); return nil }, nil
		}
	})
	r.run(t, map[string]any{"prompt": "p", "worktree": true}, callStep("write_file", `{"path":"b.txt","content":"x\n"}`), textResp("done"))
	res := r.run(t, map[string]any{"prompt": "p", "resume": "task-1"}, callStep("write_file", `{"path":"a.txt","content":"x\n"}`), textResp("done"))
	r.run(t, map[string]any{"prompt": "p", "resume": "task-1"}, textResp("done"))
	if want := [][]string{{"b.txt"}, {"a.txt", "b.txt"}, {"a.txt", "b.txt"}}; !reflect.DeepEqual(told, want) {
		t.Errorf("told %q, want %q", told, want)
	}
	if !strings.Contains(res.Content, "[task-1 changed a.txt;") {
		t.Errorf("the second result = %q", res.Content)
	}
}

// Every sub-agent has the cap of a turn for itself, so many of them need one
// they share.
func TestSubagentsOfATurnShareATokenCap(t *testing.T) {
	t.Parallel()
	const turnCap = 1000
	r := newTaskRunner(t, func(o *agent.SubagentOptions) { o.MaxTurnInputTokens = turnCap })
	spending := func(tokens int, step scriptedStep) scriptedStep {
		step.resp.Usage, step.resp.HasUsage = llm.TokenUsage{InputTokens: tokens, OutputTokens: 1}, true
		return step
	}
	task := func(n int) scriptedStep {
		return toolResp(llm.ToolCall{ID: fmt.Sprint("t", n), Name: "task", Arguments: fmt.Sprintf(`{"description":"d","prompt":"child %d"}`, n)})
	}
	look := callStep("glob", `{"pattern":"*.go"}`)
	r.model.steps = []scriptedStep{
		task(1), spending(900, textResp("one")),
		task(2), spending(1000, look), // its own cap
		task(3), spending(900, textResp("three")),
		task(4), spending(250, look), // the shared cap: 900 + 1000 + 900 + 250
		task(5), // refused before it asks the model
		textResp("all done"),
	}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: r.exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(r.model, r.model, 128000), Executor: r.exec, MaxTurnInputTokens: turnCap})
	out, err := loop.RunTurn(t.Context(), "go", agent.TurnHooks{})
	if err != nil || out.FinalMessage.Content != "all done" {
		t.Fatalf("turn = %+v, %v", out, err)
	}
	var results []string
	for _, m := range sess.History() {
		if m.Role == llm.RoleTool {
			results = append(results, m.Content)
		}
	}
	for i, want := range []string{
		"one\n",
		"this turn sent 1000 input tokens (cached ones count by their price), over the cap of 1000]",
		"three\n",
		"the sub-agents of this turn sent 3050 input tokens together, over their cap of 3000]\n[task-4 did not finish",
		"task: [stopped: the sub-agents of this turn sent 3050 input tokens together, over their cap of 3000] Do the rest yourself.",
	} {
		if i >= len(results) || !strings.Contains(results[i], want) {
			t.Fatalf("result %d lacks %q; all results:\n%s", i+1, want, strings.Join(results, "\n---\n"))
		}
	}

	// The next turn starts with a fresh cap.
	r.model.steps = []scriptedStep{task(6), spending(900, textResp("six")), textResp("fine")}
	if out, err := loop.RunTurn(t.Context(), "again", agent.TurnHooks{}); err != nil || out.FinalMessage.Content != "fine" {
		t.Errorf("next turn = %+v, %v", out, err)
	}
}

func TestTaskForAModelOfTheUser(t *testing.T) {
	t.Parallel()
	plain, r := newTaskRunner(t, nil), newTaskRunner(t, func(o *agent.SubagentOptions) { o.Tiers = true })
	offers := func(r *taskRunner) bool {
		i := slices.IndexFunc(r.exec.Specs(), func(s llm.ToolSpec) bool { return s.Name == "task" })
		return strings.Contains(string(r.exec.Specs()[i].Parameters), `"strong"`)
	}
	if offers(plain) || !offers(r) {
		t.Error("only a session with a strong model offers the choice, as each word of a schema is paid for")
	}
	asked := func(args map[string]any) string {
		r.run(t, args, textResp("done"))
		return r.model.reqs[len(r.model.reqs)-1].Model
	}
	if got := asked(map[string]any{"prompt": "p", "model": "fast"}); got != "fast-model" {
		t.Errorf("fast asked %s", got)
	}
	if got := asked(map[string]any{"prompt": "p", "resume": "task-1"}); got != "fast-model" {
		t.Errorf("the task went on with %s", got)
	}
	if got := asked(map[string]any{"prompt": "p", "resume": "task-1", "model": "main"}); got != "main-model" {
		t.Errorf("a named model asked %s", got)
	}
	if res := r.run(t, map[string]any{"prompt": "p", "model": "opus"}); !res.IsError || !strings.Contains(res.Content, `model "opus" must be main, strong or fast`) {
		t.Errorf("an unknown model gives %+v", res)
	}
}

// A task that changed nothing leaves no worktree behind, and cannot go on without it.
func TestATaskWhoseWorktreeIsGoneIsNotOfferedToGoOn(t *testing.T) {
	t.Parallel()
	r := newTaskRunner(t, func(o *agent.SubagentOptions) {
		o.WorktreeFactory = func(context.Context, string, *agent.Authorizer, string) (agent.ToolExecutor, string, func([]string) error, error) {
			dir := t.TempDir()
			return &fakeToolExecutor{}, dir, func([]string) error { return os.RemoveAll(dir) }, nil
		}
	})
	first := r.run(t, map[string]any{"prompt": "look", "worktree": true}, textResp("nothing to change"))
	if strings.Contains(first.Content, "resume") || !strings.Contains(first.Content, "is removed, so start a new task") {
		t.Errorf("the main agent is told %q", first.Content)
	}
	if again := r.run(t, map[string]any{"prompt": "go on", "resume": "task-1"}); !again.IsError || strings.Contains(again.Content, "there is task-1") {
		t.Errorf("to go on with it: %+v", again)
	}
}

func TestTaskPropagatesCallerAsParentScope(t *testing.T) {
	t.Parallel()
	var seenParent string
	r := newTaskRunner(t, func(o *agent.SubagentOptions) {
		o.ScopeBinder = func(ctx context.Context, scope agent.SubagentScope) context.Context {
			seenParent = scope.Parent
			return tools.BindSubagentScope(ctx, scope)
		}
	})
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "sys", Tools: r.exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	r.model.steps = []scriptedStep{
		callStep("task", `{"description":"check","prompt":"go"}`),
		textResp("sub done"),
		textResp("all done"),
	}
	loop := agent.NewLoop(agent.LoopOptions{
		AgentName: "caller-1", Session: sess, Router: newFakeModelRouter(r.model, r.model, 128000), Executor: r.exec,
	})
	if _, err := loop.RunTurn(t.Context(), "start", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	if seenParent != "caller-1" {
		t.Errorf("SubagentScope.Parent = %q, want %q", seenParent, "caller-1")
	}
}
