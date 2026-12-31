package agent_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const pkgRule = "pkg-rule: wrap every returned error"

// withSubdirRules wires the production subdirectory rule loader into the registry.
func withSubdirRules(t *testing.T) func(*tools.CoreOptions) {
	t.Helper()
	return func(o *tools.CoreOptions) {
		tracker, err := memory.NewSubdirTracker(memory.SubdirTrackerOptions{Workspace: o.Workspace, WorkspaceRoot: o.WorkspaceRoot})
		if err != nil {
			t.Fatal(err)
		}
		o.SubdirRules = tracker.LoadOnce
	}
}

func writePkgWithRules(t *testing.T, worktree string) {
	t.Helper()
	mustMkdir(t, filepath.Join(worktree, "pkg"))
	mustWrite(t, filepath.Join(worktree, "pkg", "AGENTS.md"), pkgRule+"\n")
	// Large enough that batch pruning stubs its read_file result.
	mustWrite(t, filepath.Join(worktree, "pkg", "a.go"), "package pkg\n\n"+strings.Repeat("// filler line for pruning\n", 40))
}

func readCall(id string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: "read_file", Arguments: `{"path":"pkg/a.go"}`}
}

func toolResultFor(t *testing.T, msgs []llm.Message, id string) string {
	t.Helper()
	for _, m := range msgs {
		if m.Role == llm.RoleTool && m.ToolCallID == id {
			return m.Content
		}
	}
	t.Fatalf("no tool result for %s", id)
	return ""
}

// Each agent has its own record of delivered subdirectory rules: an explore
// sub-agent reading a directory first must not stop the main agent from
// receiving that directory's AGENTS.md when it reads there itself.
func TestSubagentReadDoesNotHideSubdirRulesFromMainAgent(t *testing.T) {
	t.Parallel()

	ws, auth, reg := setupRealWorkspaceTools(t, "acceptEdits", nil, nil, withSubdirRules(t))
	writePkgWithRules(t, ws.WorktreeRoot)

	fast := &scriptedLoopClient{steps: []scriptedStep{
		toolResp(readCall("exp_read")),
		textResp("a.go holds filler comments."),
	}}
	mainClient := &scriptedLoopClient{steps: []scriptedStep{
		toolResp(llm.ToolCall{ID: "main_exp", Name: "explore_codebase", Arguments: `{"query":"what is in pkg"}`}),
		toolResp(readCall("main_read")),
		textResp("done"),
	}}
	router := newFakeModelRouter(mainClient, fast, 128000)
	fullExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router:           router,
		ParentAuthorizer: auth,
		WorktreeRoot:     ws.WorktreeRoot,
		ScopeBinder:      tools.BindSubagentScope,
	})
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main.", Tools: fullExec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: fullExec})
	if _, err := loop.RunTurn(context.Background(), "look at pkg", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	if len(fast.reqs) != 2 || !strings.Contains(toolResultFor(t, fast.reqs[1].Messages, "exp_read"), pkgRule) {
		t.Fatalf("explore sub-agent did not receive pkg/AGENTS.md")
	}
	if got := toolResultFor(t, sess.History(), "main_read"); !strings.Contains(got, "<subdir_rules") || !strings.Contains(got, pkgRule) {
		t.Fatalf("main agent read pkg/a.go without its subdir rules:\n%s", got)
	}

	// Rules travel in tool results only: every main request carries the same
	// system message, which never contains them.
	first := mainClient.reqs[0].Messages[0]
	for i, req := range mainClient.reqs {
		if req.Messages[0].Role != first.Role || req.Messages[0].Content != first.Content {
			t.Fatalf("system prefix changed at request %d", i)
		}
	}
	if strings.Contains(first.Content, pkgRule) {
		t.Fatal("subdir rules leaked into the system prefix")
	}
}

// Pruning, compaction, /clear and /resume drop the tool results that carried
// subdirectory rules, so the next read in that directory must deliver them again.
func TestSubdirRulesAreDeliveredAgainAfterHistoryIsRewritten(t *testing.T) {
	t.Parallel()

	ws, _, reg := setupRealWorkspaceTools(t, "acceptEdits", nil, nil, withSubdirRules(t))
	writePkgWithRules(t, ws.WorktreeRoot)

	usage := func(step scriptedStep, input int) scriptedStep {
		step.resp.Usage, step.resp.HasUsage = llm.TokenUsage{InputTokens: input}, true
		return step
	}
	client := &scriptedLoopClient{steps: []scriptedStep{
		toolResp(readCall("r1")),
		usage(textResp("first"), 6500), // 65% of the window: the next turn prunes
		toolResp(readCall("r2")),
		usage(textResp("second"), 1000),
		textResp("checkpoint summary"), // /compact
		toolResp(readCall("r3")),
		textResp("third"),
		toolResp(readCall("r4")), // after /clear
		textResp("fourth"),
		toolResp(readCall("r5")), // after /resume
		textResp("fifth"),
	}}
	router := newFakeModelRouter(client, client, 10000)
	exec := tools.AsAgentExecutor(reg)
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main.", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})
	ctx := context.Background()

	var pruned bool
	hooks := agent.TurnHooks{OnBudgetAction: func(a agent.BudgetAction) { pruned = pruned || a.Kind == agent.BudgetActionPruned }}
	for _, prompt := range []string{"read once", "read again"} {
		if _, err := loop.RunTurn(ctx, prompt, hooks); err != nil {
			t.Fatalf("RunTurn %q: %v", prompt, err)
		}
	}
	if !pruned {
		t.Fatal("second turn did not prune; the test no longer exercises pruning")
	}
	if got := toolResultFor(t, sess.History(), "r2"); !strings.Contains(got, pkgRule) {
		t.Fatalf("rules not delivered again after pruning:\n%s", got)
	}

	if _, err := sess.Compact(ctx, router, ""); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if _, err := loop.RunTurn(ctx, "read after compact", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn after compact: %v", err)
	}
	if got := toolResultFor(t, sess.History(), "r3"); !strings.Contains(got, pkgRule) {
		t.Fatalf("rules not delivered again after compaction:\n%s", got)
	}

	// /clear and /resume replace the history the same way.
	if err := sess.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	if _, err := loop.RunTurn(ctx, "read after clear", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn after clear: %v", err)
	}
	if got := toolResultFor(t, sess.History(), "r4"); !strings.Contains(got, pkgRule) {
		t.Fatalf("rules not delivered again after /clear:\n%s", got)
	}
	sess.Restore(sess.Prefix(), nil)
	if _, err := loop.RunTurn(ctx, "read after resume", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn after resume: %v", err)
	}
	if got := toolResultFor(t, sess.History(), "r5"); !strings.Contains(got, pkgRule) {
		t.Fatalf("rules not delivered again after /resume:\n%s", got)
	}
}
