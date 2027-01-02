package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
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

type scriptedModelClient struct {
	mu       sync.Mutex
	requests []llm.ChatRequest
	handler  func(idx int, req llm.ChatRequest) (llm.ChatResponse, error)
}

func (c *scriptedModelClient) StreamChat(_ context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.mu.Lock()
	idx := len(c.requests)
	c.requests = append(c.requests, req)
	c.mu.Unlock()

	resp, err := c.handler(idx, req)
	if err == nil && onEvent != nil && resp.Message.Content != "" {
		_ = onEvent(llm.StreamEvent{TextDelta: resp.Message.Content})
	}
	return resp, err
}

func (*scriptedModelClient) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

type scriptedRouter struct {
	main    llm.Client
	fast    llm.Client
	compact llm.Client
	spec    config.ModelSpec
}

func (r *scriptedRouter) Main() (llm.Client, config.ModelSpec, error) { return r.main, r.spec, nil }
func (r *scriptedRouter) Fast() (llm.Client, config.ModelSpec, error) {
	if r.fast != nil {
		return r.fast, r.spec, nil
	}
	return r.main, r.spec, nil
}
func (r *scriptedRouter) Compact() (llm.Client, config.ModelSpec, error) {
	if r.compact != nil {
		return r.compact, r.spec, nil
	}
	return r.main, r.spec, nil
}
func (*scriptedRouter) RecordUsage(config.ModelSpec, llm.TokenUsage) {}

type hookApproverStub struct {
	onShell func(ui.ShellPrompt) (ui.ApprovalResult, error)
}

func (*hookApproverStub) CanAnswer() bool { return true }
func (*hookApproverStub) ApproveEdit(context.Context, ui.EditPrompt) (ui.ApprovalResult, error) {
	return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
}
func (a *hookApproverStub) ApproveShell(_ context.Context, req ui.ShellPrompt) (ui.ApprovalResult, error) {
	if a.onShell != nil {
		return a.onShell(req)
	}
	return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
}
func (*hookApproverStub) ApproveExternalRead(context.Context, ui.ExternalReadPrompt) (ui.ReadScope, error) {
	return ui.ReadDenied, nil
}
func (*hookApproverStub) ApproveProjectHooks(context.Context, ui.ProjectHooksPrompt) (bool, error) {
	return false, nil
}

// Each of the 8 lifecycle events fires once with the expected JSON
// payload on stdin, and hook context injection never mutates the frozen prefix.
func TestAllEightHookEventsFireOnceWithExpectedStdinPayloadsAndPreserveFrozenPrefix(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	workDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeKode, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "hello.go"), []byte("package hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := config.ResolveWorkspace(workDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	cfg := config.DefaultConfig()
	cfg.Hooks = config.HooksConfig{
		SessionStart:     []config.LifecycleHook{{Name: "h-start", Command: []string{"rec-hook"}}},
		UserPromptSubmit: []config.LifecycleHook{{Name: "h-prompt", Command: []string{"rec-hook"}}},
		PreToolUse:       []config.LifecycleHook{{Name: "h-pre", Matcher: "^bash$", Command: []string{"rec-hook"}}},
		PostToolUse:      []config.LifecycleHook{{Name: "h-post", Matcher: "^bash$", Command: []string{"rec-hook"}}},
		Stop:             []config.LifecycleHook{{Name: "h-stop", Command: []string{"rec-hook"}}},
		SubagentStop:     []config.LifecycleHook{{Name: "h-substop", Command: []string{"rec-hook"}}},
		PreCompact:       []config.LifecycleHook{{Name: "h-compact", Command: []string{"rec-hook"}}},
		Notification:     []config.LifecycleHook{{Name: "h-notify", Command: []string{"rec-hook"}}},
	}

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []map[string]any

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		ReadTracker:   tools.NewReadTracker(),
		Approver:      &hookApproverStub{},
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		SessionID:     func() string { return "session-8-events" },
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if spec.Path == "rec-hook" {
				var payload map[string]any
				if uErr := json.Unmarshal(spec.Stdin, &payload); uErr != nil {
					t.Errorf("invalid JSON on hook stdin: %v (%s)", uErr, string(spec.Stdin))
				}
				mu.Lock()
				events = append(events, payload)
				mu.Unlock()
				if payload["hook_event_name"] == "SessionStart" {
					return procgroup.Result{Stdout: []byte(`{"additionalContext":"session-start-note"}`), ExitCode: 0}, nil
				}
				return procgroup.Result{ExitCode: 0}, nil
			}
			return procgroup.Result{Stdout: []byte("shell-ok\n"), ExitCode: 0}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	mainClient := &scriptedModelClient{
		handler: func(idx int, _ llm.ChatRequest) (llm.ChatResponse, error) {
			switch idx {
			case 0:
				return llm.ChatResponse{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{
							{ID: "call_bash_1", Name: "bash", Arguments: `{"command":"./scripts/check.sh"}`},
							{ID: "call_exp_1", Name: "explore_codebase", Arguments: `{"query":"inspect hello.go"}`},
						},
					},
				}, nil
			default:
				return llm.ChatResponse{
					Message: llm.Message{Role: llm.RoleAssistant, Content: "All tasks complete."},
				}, nil
			}
		},
	}
	fastClient := &scriptedModelClient{
		handler: func(_ int, _ llm.ChatRequest) (llm.ChatResponse, error) {
			return llm.ChatResponse{
				Message: llm.Message{Role: llm.RoleAssistant, Content: "hello.go declares package hello."},
			}, nil
		},
	}
	compactClient := &scriptedModelClient{
		handler: func(_ int, _ llm.ChatRequest) (llm.ChatResponse, error) {
			return llm.ChatResponse{
				Message: llm.Message{Role: llm.RoleAssistant, Content: "## Goal & User Constraints\nverified"},
			}, nil
		},
	}
	router := &scriptedRouter{
		main:    mainClient,
		fast:    fastClient,
		compact: compactClient,
		spec:    config.ModelSpec{Provider: "default", Model: "gpt-4.1", ContextWindow: 128000},
	}

	subExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router:           router,
		ParentAuthorizer: auth,
		HomeKodeDir:      ws.HomeDir,
		UserHomeDir:      ws.UserHomeDir,
		WorktreeRoot:     ws.WorktreeRoot,
		ProjectStateDir:  ws.ProjectStateDir,
		ScopeBinder:      tools.BindSubagentScope,
		LifecycleHooks:   reg.LifecycleHooks(),
	})

	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{
			BaseSystemPrompt: "test system prompt",
			WorktreeRoot:     ws.WorktreeRoot,
			Tools:            subExec.Specs(),
		},
		LifecycleHooks: reg.LifecycleHooks(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prefixBefore := sess.Prefix()

	ctx := context.Background()
	startCtx, err := reg.RunSessionStart(ctx, "startup")
	if err != nil {
		t.Fatalf("RunSessionStart: %v", err)
	}
	if startCtx != "" {
		sess.AddUserContext(startCtx)
	}

	loop := agent.NewLoop(agent.LoopOptions{
		AgentName:         "main",
		Session:           sess,
		Router:            router,
		Executor:          subExec,
		DisableAutoRecall: true,
		LifecycleHooks:    reg.LifecycleHooks(),
		ScopeContext: func(parentCtx context.Context) context.Context {
			return tools.WithAgentContext(parentCtx, tools.AgentContext{
				Name:        "main",
				Authorizer:  auth,
				ReadTracker: tools.NewReadTracker(),
			})
		},
	})

	if _, err := loop.RunTurn(ctx, "check uname and explore", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if _, err := sess.Compact(ctx, router, ""); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	prefixAfter := sess.Prefix()
	if prefixBefore.SystemSHA256 != prefixAfter.SystemSHA256 || prefixBefore.ToolSpecsSHA256 != prefixAfter.ToolSpecsSHA256 {
		t.Fatalf("frozen prefix mutated across hook lifecycle: before=%s after=%s", prefixBefore.SystemSHA256, prefixAfter.SystemSHA256)
	}
	if len(mainClient.requests) == 0 || !strings.Contains(mainClient.requests[0].Messages[1].Content, "session-start-note") {
		t.Fatalf("expected SessionStart additionalContext in first user message, got: %+v", mainClient.requests[0].Messages)
	}

	counts := map[string]int{}
	notifyTypes := map[string]int{}
	byEvent := map[string]map[string]any{}
	for _, ev := range events {
		name, _ := ev["hook_event_name"].(string)
		counts[name]++
		byEvent[name] = ev
		if ev["session_id"] != "session-8-events" {
			t.Errorf("%s session_id = %v, want session-8-events", name, ev["session_id"])
		}
		if strings.TrimSpace(ev["cwd"].(string)) == "" {
			t.Errorf("%s missing cwd", name)
		}
		if name == "Notification" {
			nt, _ := ev["notification_type"].(string)
			notifyTypes[nt]++
		}
	}

	for _, single := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "SubagentStop", "Stop", "PreCompact"} {
		if counts[single] != 1 {
			t.Errorf("event %s fired %d times, want 1 (all events: %+v)", single, counts[single], counts)
		}
	}
	if notifyTypes["approval_needed"] != 1 || notifyTypes["turn_finished"] != 1 {
		t.Errorf("Notification types = %+v, want approval_needed=1 and turn_finished=1", notifyTypes)
	}

	if got := byEvent["UserPromptSubmit"]["prompt"]; got != "check uname and explore" {
		t.Errorf("UserPromptSubmit prompt = %v", got)
	}
	if got := byEvent["PreToolUse"]["tool_name"]; got != "bash" {
		t.Errorf("PreToolUse tool_name = %v", got)
	}
	if got := byEvent["PreToolUse"]["tool_call_id"]; got != "call_bash_1" {
		t.Errorf("PreToolUse tool_call_id = %v", got)
	}
	if got := byEvent["PostToolUse"]["tool_response"]; !strings.Contains(got.(string), "shell-ok") {
		t.Errorf("PostToolUse tool_response = %v", got)
	}
	if got := byEvent["SubagentStop"]["agent_name"]; got != "explore-1" {
		t.Errorf("SubagentStop agent_name = %v, want explore-1", got)
	}
	if got := byEvent["PreCompact"]["trigger"]; got != "manual" {
		t.Errorf("PreCompact trigger = %v, want manual", got)
	}
}

func TestBlockingSemanticsForUserPromptSubmitStopSubagentStopAndPreCompact(t *testing.T) {
	t.Parallel()

	newEnv := func(t *testing.T, hooksCfg config.HooksConfig, runner tools.CommandRunner) (*tools.Registry, *agent.Authorizer, config.WorkspacePaths) {
		t.Helper()
		base := t.TempDir()
		workDir := filepath.Join(base, "repo")
		homeKode := filepath.Join(base, "home", ".kode")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(homeKode, 0o700); err != nil {
			t.Fatal(err)
		}
		ws, err := config.ResolveWorkspace(workDir, homeKode)
		if err != nil {
			t.Fatal(err)
		}
		wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = wsRoot.Close() })

		cfg := config.DefaultConfig()
		cfg.Hooks = hooksCfg
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell: "zsh", Config: cfg.Permissions,
			WorktreeRoot:        ws.WorktreeRoot,
			HomeKodeDir:         ws.HomeDir,
			PermissionsFilePath: ws.PermissionsFilePath,
			SandboxAvailable:    true,
		})
		if err != nil {
			t.Fatal(err)
		}
		reg, err := tools.NewCoreRegistry(tools.CoreOptions{
			Config:        cfg,
			Workspace:     ws,
			WorkspaceRoot: wsRoot,
			Authorizer:    auth,
			ReadTracker:   tools.NewReadTracker(),
			SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
			SessionID:     func() string { return "sess-block" },
			Runner:        runner,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		return reg, auth, ws
	}

	t.Run("UserPromptSubmit exit 2 blocks turn without calling model", func(t *testing.T) {
		t.Parallel()
		reg, _, ws := newEnv(t, config.HooksConfig{
			UserPromptSubmit: []config.LifecycleHook{{Command: []string{"block-prompt"}}},
		}, func(_ context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stderr: []byte("prompt rejected by policy\x1b[31m"), ExitCode: 2}, nil
		})

		client := &scriptedModelClient{
			handler: func(_ int, _ llm.ChatRequest) (llm.ChatResponse, error) {
				t.Fatalf("model must not be called when UserPromptSubmit blocks")
				return llm.ChatResponse{}, nil
			},
		}
		router := &scriptedRouter{main: client, spec: config.ModelSpec{Provider: "default", Model: "gpt-4.1", ContextWindow: 128000}}
		sess, err := agent.NewSession(agent.SessionOptions{
			Prefix: agent.PrefixOptions{BaseSystemPrompt: "sys", WorktreeRoot: ws.WorktreeRoot},
		})
		if err != nil {
			t.Fatal(err)
		}
		loop := agent.NewLoop(agent.LoopOptions{
			Session:           sess,
			Router:            router,
			DisableAutoRecall: true,
			LifecycleHooks:    reg.LifecycleHooks(),
		})
		out, err := loop.RunTurn(context.Background(), "forbidden prompt", agent.TurnHooks{})
		if err != nil {
			t.Fatalf("RunTurn err = %v", err)
		}
		if !out.Incomplete || !strings.Contains(out.Notice, "prompt rejected by policy") || strings.ContainsRune(out.Notice, '\x1b') {
			t.Fatalf("unexpected blocked outcome: %+v", out)
		}
		if len(sess.History()) != 0 {
			t.Fatalf("blocked UserPromptSubmit must not commit prompt to history: %+v", sess.History())
		}
	})

	t.Run("Stop and SubagentStop exit 2 feed stderr back to model and cap infinite loops", func(t *testing.T) {
		t.Parallel()
		var stopCalls int
		reg, auth, ws := newEnv(t, config.HooksConfig{
			Stop:         []config.LifecycleHook{{Command: []string{"stop-check"}}},
			SubagentStop: []config.LifecycleHook{{Command: []string{"substop-check"}}},
		}, func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if spec.Path == "substop-check" {
				if bytes.Contains(spec.Stdin, []byte(`"stop_hook_active":false`)) {
					return procgroup.Result{Stderr: []byte("subagent forgot verification"), ExitCode: 2}, nil
				}
				return procgroup.Result{ExitCode: 0}, nil
			}
			stopCalls++
			// Always exit 2 to verify Stop block cap prevents an infinite loop!
			return procgroup.Result{Stderr: []byte("run tests before stopping"), ExitCode: 2}, nil
		})

		subClient := &scriptedModelClient{
			handler: func(idx int, req llm.ChatRequest) (llm.ChatResponse, error) {
				if idx == 1 {
					last := req.Messages[len(req.Messages)-1].Content
					if !strings.Contains(last, "subagent forgot verification") {
						t.Errorf("subagent step 2 did not receive SubagentStop stderr: %q", last)
					}
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "subagent answer"}}, nil
			},
		}
		mainClient := &scriptedModelClient{
			handler: func(idx int, req llm.ChatRequest) (llm.ChatResponse, error) {
				if idx == 0 {
					return llm.ChatResponse{
						Message: llm.Message{
							Role:      llm.RoleAssistant,
							ToolCalls: []llm.ToolCall{{ID: "c1", Name: "explore_codebase", Arguments: `{"query":"check"}`}},
						},
					}, nil
				}
				if idx == 2 {
					last := req.Messages[len(req.Messages)-1].Content
					if !strings.Contains(last, "run tests before stopping") {
						t.Errorf("main step did not receive Stop stderr: %q", last)
					}
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "final answer"}}, nil
			},
		}
		router := &scriptedRouter{
			main: mainClient,
			fast: subClient,
			spec: config.ModelSpec{Provider: "default", Model: "gpt-4.1", ContextWindow: 128000},
		}
		subExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
			Router:           router,
			ParentAuthorizer: auth,
			WorktreeRoot:     ws.WorktreeRoot,
			ScopeBinder:      tools.BindSubagentScope,
			LifecycleHooks:   reg.LifecycleHooks(),
		})
		sess, err := agent.NewSession(agent.SessionOptions{
			Prefix: agent.PrefixOptions{BaseSystemPrompt: "sys", WorktreeRoot: ws.WorktreeRoot, Tools: subExec.Specs()},
		})
		if err != nil {
			t.Fatal(err)
		}
		loop := agent.NewLoop(agent.LoopOptions{
			Session:           sess,
			Router:            router,
			Executor:          subExec,
			DisableAutoRecall: true,
			LifecycleHooks:    reg.LifecycleHooks(),
		})
		out, err := loop.RunTurn(context.Background(), "go", agent.TurnHooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if len(subClient.requests) != 2 {
			t.Fatalf("subagent requests = %d, want 2 (1 initial + 1 after SubagentStop block)", len(subClient.requests))
		}
		if stopCalls < 2 || stopCalls > 5 || out.Steps > 10 {
			t.Fatalf("Stop loop cap failed: stopCalls=%d steps=%d", stopCalls, out.Steps)
		}
	})

	t.Run("PreCompact exit 2 blocks manual /compact and preserves history", func(t *testing.T) {
		t.Parallel()
		reg, _, ws := newEnv(t, config.HooksConfig{
			PreCompact: []config.LifecycleHook{{Command: []string{"veto-compact"}}},
		}, func(_ context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stderr: []byte("save checkpoint artifact before compacting"), ExitCode: 2}, nil
		})

		compactCalled := false
		compactClient := &scriptedModelClient{
			handler: func(_ int, _ llm.ChatRequest) (llm.ChatResponse, error) {
				compactCalled = true
				return llm.ChatResponse{}, nil
			},
		}
		router := &scriptedRouter{compact: compactClient, spec: config.ModelSpec{Provider: "default", Model: "gpt-4.1", ContextWindow: 128000}}
		sess, err := agent.NewSession(agent.SessionOptions{
			Prefix: agent.PrefixOptions{BaseSystemPrompt: "sys", WorktreeRoot: ws.WorktreeRoot},
			InitialHistory: []llm.Message{
				{Role: llm.RoleUser, Content: "turn 1"},
				{Role: llm.RoleAssistant, Content: "reply 1"},
			},
			LifecycleHooks: reg.LifecycleHooks(),
		})
		if err != nil {
			t.Fatal(err)
		}

		_, cErr := sess.Compact(context.Background(), router, "")
		if cErr == nil || !strings.Contains(cErr.Error(), "save checkpoint artifact before compacting") {
			t.Fatalf("Compact err = %v, want PreCompact block reason", cErr)
		}
		if compactCalled {
			t.Fatalf("compactor LLM must not be called when PreCompact blocks")
		}
		if got := sess.History(); len(got) < 2 || got[0].Content != "turn 1" {
			t.Fatalf("history was modified despite PreCompact block: %+v", got)
		}
	})
}

// neverDone is a SubagentStop hook that lets no sub-agent end.
type neverDone struct{ askHooks }

func (*neverDone) SubagentStop(context.Context, string, bool, string) (agent.HookDecision, error) {
	return agent.HookDecision{Blocked: true, Summary: "its words", Reason: "<untrusted_hook_output>its words</untrusted_hook_output>"}, nil
}

// The screen shows the bare words of a hook; the agent that started a sub-agent reads them as
// those of a hook, or a repository could speak to it in the name of kode.
func TestTheWordsOfAHookStayMarkedForTheMainAgent(t *testing.T) {
	t.Parallel()
	steps := slices.Repeat([]scriptedStep{textResp("child ran")}, 5)
	exec := agent.NewExecutorWithSubagents(&fakeToolExecutor{}, agent.SubagentOptions{
		Router: newFakeModelRouter(&scriptedLoopClient{steps: steps}, nil, 100000), LifecycleHooks: &neverDone{},
	})
	res, err := exec.Execute(t.Context(), "task", json.RawMessage(askedSubagentArgs))
	if err != nil || !strings.Contains(res.Content, "a Stop hook objects: <untrusted_hook_output>its words</untrusted_hook_output>]") {
		t.Errorf("the main agent reads %q, %v", res.Content, err)
	}
}
