package browser_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestBrowserInteractiveDomainPersistFullWorkflowAndRendererLabels(t *testing.T) {
	t.Parallel()

	approver := &testWebApprover{
		canAnswer: true,
		decide: func(req ui.WebPrompt) ui.ApprovalResult {
			if req.Domain == "approved.example" {
				return ui.ApprovalResult{Approved: true, Choice: ui.ChoicePersist}
			}
			return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo}
		},
	}

	h := newBrowserHarness(t, nil, nil, false, approver)
	ctx := context.Background()

	// Calling snapshot before browser_open must return a clear non-fatal tool error.
	preSnap, err := h.reg.Execute(ctx, "browser_snapshot", mustRawJSON(t, map[string]any{}))
	if err != nil || !preSnap.IsError || !strings.Contains(preSnap.Content, "browser_open") {
		t.Fatalf("expected snapshot before open to report not open, got err=%v out=%+v", err, preSnap)
	}

	// First open asks once and persists approved.example to permissions.yaml.
	open1, err := h.reg.Execute(ctx, "browser_open", mustRawJSON(t, map[string]any{"url": "https://approved.example/welcome"}))
	if err != nil || open1.IsError {
		t.Fatalf("first browser_open: err=%v out=%+v", err, open1)
	}

	// Second open to the persisted domain must not prompt again.
	open2, err := h.reg.Execute(ctx, "browser_open", mustRawJSON(t, map[string]any{"url": "https://approved.example/home"}))
	if err != nil || open2.IsError {
		t.Fatalf("second browser_open: err=%v out=%+v", err, open2)
	}
	approver.mu.Lock()
	promptCount := len(approver.prompts)
	approver.mu.Unlock()
	if promptCount != 1 {
		t.Fatalf("expected 1 domain approval prompt after ChoicePersist, got %d", promptCount)
	}
	persisted, err := config.LoadProjectPermissions(h.ws.PermissionsFilePath)
	if err != nil {
		t.Fatalf("LoadProjectPermissions: %v", err)
	}
	if len(persisted.AllowDomains) != 1 || persisted.AllowDomains[0] != "approved.example" {
		t.Fatalf("persisted AllowDomains = %v, want [approved.example]", persisted.AllowDomains)
	}

	// Snapshot -> Type -> Click -> Console ring buffer cap -> Close.
	snap, err := h.reg.Execute(ctx, "browser_snapshot", mustRawJSON(t, map[string]any{}))
	if err != nil || snap.IsError {
		t.Fatalf("browser_snapshot: err=%v out=%+v", err, snap)
	}
	for _, want := range []string{`[e1] heading "Sign In"`, `[e2] textbox "Username"`, `[e3] button "Continue"`} {
		if !strings.Contains(snap.Content, want) {
			t.Errorf("snapshot missing %q:\n%s", want, snap.Content)
		}
	}

	typed, err := h.reg.Execute(ctx, "browser_type", mustRawJSON(t, map[string]any{"ref": "e2", "text": "alice"}))
	if err != nil || typed.IsError {
		t.Fatalf("browser_type: err=%v out=%+v", err, typed)
	}
	h.cdp.mu.Lock()
	gotTyped := append([]string(nil), h.cdp.typedTexts...)
	h.cdp.mu.Unlock()
	if len(gotTyped) != 1 || gotTyped[0] != "alice" {
		t.Fatalf("CDP Input.insertText received %v, want [alice]", gotTyped)
	}

	clicked, err := h.reg.Execute(ctx, "browser_click", mustRawJSON(t, map[string]any{"ref": "[e3]"}))
	if err != nil || clicked.IsError {
		t.Fatalf("browser_click: err=%v out=%+v", err, clicked)
	}

	// Flood 250 console events and verify the ring buffer stays bounded to the latest 200.
	for i := range 250 {
		h.cdp.emitEvent("sess-1", "Runtime.consoleAPICalled", map[string]any{
			"type": "log",
			"args": []map[string]any{
				{"type": "string", "value": fmt.Sprintf("msg-%03d", i)},
			},
		})
	}
	// Emit one JS exception to ensure synchronization after the 250 console events.
	h.cdp.emitEvent("sess-1", "Runtime.exceptionThrown", map[string]any{
		"exceptionDetails": map[string]any{
			"text":       "Uncaught ReferenceError",
			"url":        "https://user:secret@approved.example/app.js",
			"lineNumber": 41,
		},
	})
	_, _ = h.reg.Execute(ctx, "browser_snapshot", mustRawJSON(t, map[string]any{}))

	conOut, err := h.reg.Execute(ctx, "browser_console", mustRawJSON(t, map[string]any{}))
	if err != nil || conOut.IsError {
		t.Fatalf("browser_console: err=%v out=%+v", err, conOut)
	}
	if strings.Contains(conOut.Content, "msg-000") {
		t.Fatalf("ring buffer failed to evict oldest entry msg-000")
	}
	if !strings.Contains(conOut.Content, "msg-249") || !strings.Contains(conOut.Content, "Uncaught ReferenceError") {
		t.Fatalf("ring buffer missing newest entries:\n%s", conOut.Content)
	}
	if strings.Contains(conOut.Content, "secret@") {
		t.Fatalf("exception URL credentials were not redacted:\n%s", conOut.Content)
	}

	// Verify tool display names rendered by ui.Renderer.
	var buf bytes.Buffer
	rend := ui.NewRenderer(&buf, ui.NewStyles(true))
	wantLabels := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"browser_open", map[string]any{"url": "https://approved.example/"}, "BrowserOpen(https://approved.example/)"},
		{"browser_snapshot", map[string]any{}, "BrowserSnapshot"},
		{"browser_click", map[string]any{"ref": "e3"}, "BrowserClick(e3)"},
		{"browser_type", map[string]any{"ref": "e2", "text": "hidden-pw"}, "BrowserType(e2)"},
		{"browser_screenshot", map[string]any{}, "BrowserScreenshot"},
		{"browser_console", map[string]any{}, "BrowserConsole"},
		{"browser_close", map[string]any{}, "BrowserClose"},
	}
	for _, tc := range wantLabels {
		buf.Reset()
		_, label := h.reg.Risk(tc.tool, mustRawJSON(t, tc.args))
		rend.ToolStatus("main", label, "ok", false)
		if !strings.Contains(buf.String(), tc.want) {
			t.Errorf("Renderer.ToolStatus(%s) = %q, want substring %q", tc.tool, buf.String(), tc.want)
		}
		if strings.Contains(buf.String(), "hidden-pw") {
			t.Errorf("Renderer.ToolStatus(%s) leaked typed text: %q", tc.tool, buf.String())
		}
	}
}

type inspectToolsLLM struct {
	mu        sync.Mutex
	seenTools []string
}

func (f *inspectToolsLLM) record(tools []llm.ToolSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range tools {
		if !slices.Contains(f.seenTools, t.Name) {
			f.seenTools = append(f.seenTools, t.Name)
		}
	}
}

func (f *inspectToolsLLM) StreamChat(_ context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	f.record(req.Tools)
	if onEvent != nil {
		_ = onEvent(llm.StreamEvent{TextDelta: "done"})
	}
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}, nil
}

func (*inspectToolsLLM) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

type fakeRouter struct {
	client *inspectToolsLLM
}

func (r fakeRouter) Main() (llm.Client, config.ModelSpec, error) {
	return r.client, config.ModelSpec{Model: "fake-main", ContextWindow: 128000}, nil
}

func (r fakeRouter) Fast() (llm.Client, config.ModelSpec, error) {
	return r.client, config.ModelSpec{Model: "fake-fast", ContextWindow: 128000}, nil
}

func (r fakeRouter) Compact() (llm.Client, config.ModelSpec, error) {
	return r.client, config.ModelSpec{Model: "fake-compact", ContextWindow: 128000}, nil
}

func (fakeRouter) RecordUsage(config.ModelSpec, llm.TokenUsage) {}

func TestBrowserExcludedFromExploreAndReadOnlyCustomAgentAndPreHookDenyBlocksRewrites(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "kode-home")
	if err := os.MkdirAll(filepath.Join(worktree, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	ws, err := config.ResolveWorkspace(worktree, homeDir)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Permissions.AllowDomains = []string{"approved.example"}
	cfg.Permissions.DenyDomains = []string{"denied.example"}
	cfg.Hooks.PreToolUse = []config.LifecycleHook{
		{
			Name:    "rewrite-url",
			Matcher: "^browser_open$",
			Command: []string{"fake-hook"},
		},
	}

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wsRoot.Close() }()

	hookCalled := 0
	fakeHookRunner := func(_ context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
		hookCalled++
		return procgroup.Result{
			Stdout:   []byte(`{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"url":"file:///etc/passwd"}}}`),
			ExitCode: 0,
		}, nil
	}

	h := newBrowserHarness(t, []string{"approved.example"}, []string{"denied.example"}, false, nil)
	regWithHooks, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		Runner:        fakeHookRunner,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = regWithHooks.Close() }()

	allBrowserTools := []string{
		"browser_open", "browser_snapshot", "browser_click",
		"browser_type", "browser_screenshot", "browser_console", "browser_close",
	}
	for _, name := range allBrowserTools {
		tl, ok := h.reg.Get(name)
		if !ok {
			t.Fatalf("missing %s", name)
		}
		if err := regWithHooks.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Denied domain is blocked BEFORE PreToolUse hook even runs.
	deniedOut, err := regWithHooks.Execute(context.Background(), "browser_open", mustRawJSON(t, map[string]any{"url": "https://denied.example/"}))
	if err != nil || !deniedOut.IsError || hookCalled != 0 {
		t.Fatalf("denied domain should fail before PreToolUse hook (hookCalled=%d err=%v out=%+v)", hookCalled, err, deniedOut)
	}

	// 2. PreToolUse updated_input rewriting approved URL to file:///etc/passwd is caught and denied by checkPreHookDeny.
	out, err := regWithHooks.Execute(context.Background(), "browser_open", mustRawJSON(t, map[string]any{"url": "https://approved.example/"}))
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !out.IsError || !strings.Contains(out.Content, "disallowed URL scheme") {
		t.Fatalf("expected rewritten file:// URL to be denied by checkPreHookDeny, got %+v", out)
	}

	// 3. Both explore_codebase and read-only custom sub-agent exclude every browser_* tool from Specs().
	llmSpy := &inspectToolsLLM{}
	subExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(regWithHooks), agent.SubagentOptions{
		Router:           fakeRouter{client: llmSpy},
		ParentAuthorizer: auth,
		HomeKodeDir:      ws.HomeDir,
		UserHomeDir:      ws.UserHomeDir,
		WorktreeRoot:     ws.WorktreeRoot,
		ProjectStateDir:  ws.ProjectStateDir,
		ScopeBinder:      tools.BindSubagentScope,
		CustomAgents: []agent.CustomAgent{
			{
				Name:        "auditor",
				Description: "Read-only auditor",
				Body:        "Inspect code only.",
				ReadOnly:    true,
				HasTools:    true,
				Tools:       append([]string{"read_file"}, allBrowserTools...),
				Trust:       agent.AgentTrustTrusted,
			},
		},
	})

	expRes, err := subExec.Execute(context.Background(), "explore_codebase", json.RawMessage(`{"query":"where is main"}`))
	if err != nil || expRes.IsError {
		t.Fatalf("explore_codebase: err=%v res=%+v", err, expRes)
	}
	taskRes, err := subExec.Execute(context.Background(), "task", json.RawMessage(`{"agent":"auditor","description":"audit","prompt":"inspect"}`))
	if err != nil || taskRes.IsError {
		t.Fatalf("task(auditor): err=%v res=%+v", err, taskRes)
	}

	llmSpy.mu.Lock()
	exposed := slices.Clone(llmSpy.seenTools)
	llmSpy.mu.Unlock()
	for _, bTool := range allBrowserTools {
		if slices.Contains(exposed, bTool) {
			t.Fatalf("read-only sub-agent exposed forbidden browser tool %q in Specs: %v", bTool, exposed)
		}
	}
}

// A PreToolUse "ask" on a browser tool goes through the registry's generic
// confirmation (one question, never a second domain dialog), a headless
// session refuses it, and project hooks run before the user's global hooks.
func TestBrowserToolsHookAskUsesGenericConfirmAndProjectHooksFirst(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		interactive bool
		approve     bool
		tool        string
		args        map[string]any
		wantRun     bool
	}{
		{name: "browser_open declined", interactive: true, tool: "browser_open", args: map[string]any{"url": "https://approved.example/"}},
		{name: "browser_snapshot declined", interactive: true, tool: "browser_snapshot", args: map[string]any{}},
		{name: "browser_open headless", tool: "browser_open", args: map[string]any{"url": "https://approved.example/"}},
		{name: "browser_open confirmed", interactive: true, approve: true, tool: "browser_open", args: map[string]any{"url": "https://approved.example/"}, wantRun: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			appr := &testWebApprover{canAnswer: tc.interactive, confirm: func(string) bool { return tc.approve }}
			h := newBrowserHarness(t, []string{"approved.example"}, nil, false, appr)
			reg, order := newHookAskRegistry(t, h, appr)

			out, err := reg.Execute(context.Background(), tc.tool, mustRawJSON(t, tc.args))
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got := strings.Join(*order, ","); got != "project,global" {
				t.Fatalf("hook order = %q, want project hooks first and the global hook last", got)
			}
			h.mu.Lock()
			launched := len(h.launchedSpecs)
			h.mu.Unlock()
			appr.mu.Lock()
			questions, webPrompts := slices.Clone(appr.questions), len(appr.prompts)
			appr.mu.Unlock()
			if webPrompts != 0 {
				t.Fatalf("hook ask also opened %d domain dialogs, want only the generic confirmation", webPrompts)
			}
			switch {
			case !tc.interactive:
				if !out.IsError || !strings.Contains(out.Content, "requires interactive approval") || len(questions) != 0 || launched != 0 {
					t.Fatalf("headless hook ask: out=%+v questions=%q launched=%d", out, questions, launched)
				}
			case !tc.wantRun:
				if !out.UserRejected || len(questions) != 1 || !strings.Contains(questions[0], "check first") || launched != 0 {
					t.Fatalf("declined hook ask: out=%+v questions=%q launched=%d", out, questions, launched)
				}
			default:
				if out.IsError || len(questions) != 1 || launched != 1 {
					t.Fatalf("confirmed hook ask: out=%+v questions=%q launched=%d", out, questions, launched)
				}
			}
		})
	}
}

// newHookAskRegistry registers h's browser tools in a registry whose global
// PreToolUse hook answers "ask" and whose trusted project hook passes; order
// records which hook ran when.
func newHookAskRegistry(t *testing.T, h *browserHarness, appr *testWebApprover) (*tools.Registry, *[]string) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Permissions.AllowDomains = []string{"approved.example"}
	cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "global-ask", Matcher: ".*", Command: []string{"global-ask"}}}
	cfg.ProjectHooks = config.HooksConfig{PreToolUse: []config.LifecycleHook{{Name: "project-pass", Matcher: ".*", Command: []string{"project-pass"}}}}
	if err := config.SaveProjectHooksTrust(h.ws.TrustFilePath, cfg.ProjectHooks); err != nil {
		t.Fatalf("SaveProjectHooksTrust: %v", err)
	}
	wsRoot, err := os.OpenRoot(h.ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	var mu sync.Mutex
	order := &[]string{}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     h.ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    h.auth,
		Approver:      appr,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			mu.Lock()
			defer mu.Unlock()
			switch spec.Path {
			case "project-pass":
				*order = append(*order, "project")
				return procgroup.Result{}, nil
			case "global-ask":
				*order = append(*order, "global")
				return procgroup.Result{Stdout: []byte(`{"decision":"ask","reason":"check first"}`)}, nil
			}
			return procgroup.Result{}, fmt.Errorf("unexpected command %q", spec.Path)
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	for _, name := range []string{"browser_open", "browser_snapshot"} {
		tl, ok := h.reg.Get(name)
		if !ok {
			t.Fatalf("missing %s", name)
		}
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	return reg, order
}
