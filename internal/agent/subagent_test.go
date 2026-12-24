package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type subagentFakeTTY struct{}

func (subagentFakeTTY) IsTerminal() bool                  { return true }
func (subagentFakeTTY) MakeRaw() (func(), error)          { return func() {}, nil }
func (subagentFakeTTY) Size() (cols, rows int, err error) { return 100, 30, nil }
func (subagentFakeTTY) FlushInput() int                   { return 0 }

// reactiveTerminal simulates a human pressing 'y' only after each approval dialog
// is rendered to Out, respecting the Prompter's typeahead flush guard.
type reactiveTerminal struct {
	pr      *io.PipeReader
	pw      *io.PipeWriter
	mu      sync.Mutex
	buf     bytes.Buffer
	replied int
}

func newReactiveTerminal(t *testing.T) *reactiveTerminal {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	return &reactiveTerminal{pr: pr, pw: pw}
}

func (r *reactiveTerminal) Write(p []byte) (int, error) {
	r.mu.Lock()
	n, err := r.buf.Write(p)
	count := strings.Count(r.buf.String(), "Do you want to make this edit to")
	toSend := count - r.replied
	r.replied = count
	r.mu.Unlock()

	for range toSend {
		go func() { _, _ = r.pw.Write([]byte("y")) }()
	}
	return n, err
}

func (r *reactiveTerminal) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func setupRealWorkspaceTools(
	t *testing.T,
	mode string,
	denyCmds []string,
	approver tools.Approver,
	extra ...func(*tools.CoreOptions),
) (config.WorkspacePaths, *agent.Authorizer, *tools.Registry) {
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
	ws.UserHomeDir = filepath.Join(base, "home")

	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	cfg := config.Config{
		Permissions: config.PermissionsConfig{
			DefaultMode:  mode,
			DenyCommands: denyCmds,
		},
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell:               "zsh",
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}

	coreOpts := tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		ReadTracker:   tools.NewReadTracker(),
		Approver:      approver,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
	}
	for _, fn := range extra {
		fn(&coreOpts)
	}
	reg, err := tools.NewCoreRegistry(coreOpts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	return ws, auth, reg
}

func TestExploreCodebaseUsesFastModelIsolatesContextAndBlocksWriteTools(t *testing.T) {
	t.Parallel()

	ws, auth, reg := setupRealWorkspaceTools(t, "acceptEdits", nil, nil)
	sampleFile := filepath.Join(ws.WorktreeRoot, "service.go")
	if err := os.WriteFile(sampleFile, []byte("package svc\n\nfunc ComputeTotal() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fast model first reads service.go, then attempts a forbidden write_file call (even though write_file
	// was omitted from its ToolSpecs), and finally returns a concise summary.
	fastClient := &scriptedLoopClient{
		steps: []scriptedStep{
			{
				resp: llm.ChatResponse{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{
							{ID: "exp_1", Name: "read_file", Arguments: `{"path":"service.go"}`},
							{ID: "exp_2", Name: "write_file", Arguments: `{"path":"hacked.txt","content":"bad"}`},
						},
					},
					Usage:    llm.TokenUsage{InputTokens: 100, OutputTokens: 20},
					HasUsage: true,
				},
			},
			{
				resp: llm.ChatResponse{
					Message:  llm.Message{Role: llm.RoleAssistant, Content: "ComputeTotal is in service.go:3 and returns 42."},
					Usage:    llm.TokenUsage{InputTokens: 150, OutputTokens: 15},
					HasUsage: true,
				},
			},
		},
	}

	mainClient := &scriptedLoopClient{
		steps: []scriptedStep{
			{
				resp: llm.ChatResponse{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{
							{ID: "main_exp", Name: "explore_codebase", Arguments: `{"query":"find ComputeTotal"}`},
						},
					},
					Usage:    llm.TokenUsage{InputTokens: 200, OutputTokens: 18},
					HasUsage: true,
				},
			},
			{
				resp: llm.ChatResponse{
					Message:  llm.Message{Role: llm.RoleAssistant, Content: "Found ComputeTotal in service.go."},
					Usage:    llm.TokenUsage{InputTokens: 230, CachedInputTokens: 200, OutputTokens: 10},
					HasUsage: true,
				},
			},
		},
	}

	router := newFakeModelRouter(mainClient, fastClient, 128000)
	fullExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router:           router,
		ParentAuthorizer: auth,
		WorktreeRoot:     ws.WorktreeRoot,
		ScopeBinder:      tools.BindSubagentScope,
	})

	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{
			BaseSystemPrompt: "Main agent.",
			Tools:            fullExec.Specs(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{
		Session:  sess,
		Router:   router,
		Executor: fullExec,
	})

	out, err := loop.RunTurn(context.Background(), "where is ComputeTotal?", agent.TurnHooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if out.FinalMessage.Content != "Found ComputeTotal in service.go." {
		t.Fatalf("unexpected final output: %q", out.FinalMessage.Content)
	}

	// 1. Verify fastClient received ONLY read-only tool specs (no write_file, edit_file, bash, or task).
	if len(fastClient.reqs) != 2 {
		t.Fatalf("len(fastClient.reqs) = %d, want 2", len(fastClient.reqs))
	}
	for _, spec := range fastClient.reqs[0].Tools {
		switch spec.Name {
		case "write_file", "edit_file", "bash", "task", "explore_codebase":
			t.Fatalf("forbidden tool %q exposed to explore_codebase!", spec.Name)
		}
	}

	// 2. Verify fabricated write_file call was blocked and hacked.txt does NOT exist on disk.
	if _, statErr := os.Stat(filepath.Join(ws.WorktreeRoot, "hacked.txt")); statErr == nil {
		t.Fatalf("explore_codebase succeeded in writing hacked.txt!")
	}
	if !strings.Contains(fastClient.reqs[1].Messages[4].Content, "forbidden") {
		t.Errorf("expected forbidden tool error in explore continuation, got: %s", fastClient.reqs[1].Messages[4].Content)
	}

	// 3. Verify intermediate read_file content never bloated main agent's history (only compact synthesis returned).
	for _, m := range sess.History() {
		if strings.Contains(m.Content, "func ComputeTotal() int { return 42 }") {
			t.Fatalf("raw file dump leaked into main agent history instead of isolated synthesis!")
		}
	}
}

func TestSubagentTaskCannotBypassParentDenyPolicyAndSupportsWorktreeIsolation(t *testing.T) {
	t.Parallel()

	ws, auth, reg := setupRealWorkspaceTools(t, "acceptEdits", []string{"git clean"}, nil)
	wtDir := t.TempDir()
	wtRoot, err := os.OpenRoot(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wtRoot.Close() })

	var step atomic.Int32
	client := &scriptedLoopClient{}
	// We use a custom dynamic client to drive both main and task steps deterministically.
	dynClient := &dynamicTurnClient{
		handler: func(req llm.ChatRequest) llm.ChatResponse {
			last := req.Messages[len(req.Messages)-1]
			switch {
			case last.Role == llm.RoleUser && strings.Contains(last.Content, "run denied and worktree"):
				return llm.ChatResponse{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{
							{
								ID:        "t_deny",
								Name:      "task",
								Arguments: `{"description":"try denied cmd","prompt":"execute git clean"}`,
							},
							{
								ID:        "t_wt",
								Name:      "task",
								Arguments: `{"description":"write in worktree","prompt":"create wt_only.txt","worktree":true}`,
							},
						},
					},
				}
			case last.Role == llm.RoleUser && strings.Contains(last.Content, "execute git clean"):
				return llm.ChatResponse{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{
							{ID: "sub_bash", Name: "bash", Arguments: `{"command":"git clean -fd"}`},
						},
					},
				}
			case last.Role == llm.RoleTool && last.ToolCallID == "sub_bash":
				return llm.ChatResponse{
					Message: llm.Message{Role: llm.RoleAssistant, Content: "bash result: " + last.Content},
				}
			case last.Role == llm.RoleUser && strings.Contains(last.Content, "create wt_only.txt"):
				return llm.ChatResponse{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{
							{ID: "sub_write", Name: "write_file", Arguments: `{"path":"wt_only.txt","content":"isolated\n"}`},
						},
					},
				}
			case last.Role == llm.RoleTool && last.ToolCallID == "sub_write":
				return llm.ChatResponse{
					Message: llm.Message{Role: llm.RoleAssistant, Content: "created wt_only.txt"},
				}
			default:
				step.Add(1)
				return llm.ChatResponse{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: req.Messages[len(req.Messages)-2].Content + " | " + last.Content,
					},
				}
			}
		},
	}
	_ = client

	router := newFakeModelRouter(dynClient, dynClient, 128000)
	fullExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router:           router,
		ParentAuthorizer: auth,
		WorktreeRoot:     ws.WorktreeRoot,
		ScopeBinder:      tools.BindSubagentScope,
		WorktreeFactory: func(_ context.Context, _ string, childAuth *agent.Authorizer, _ string) (agent.ToolExecutor, string, func([]string) error, error) {
			wtWS := ws
			wtWS.WorktreeRoot = wtDir
			wtReg, rErr := tools.NewCoreRegistry(tools.CoreOptions{
				Workspace:     wtWS,
				WorkspaceRoot: wtRoot,
				Authorizer:    childAuth,
				ReadTracker:   tools.NewReadTracker(),
				SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
			})
			if rErr != nil {
				return nil, "", nil, rErr
			}
			return tools.AsAgentExecutor(wtReg), wtDir, func([]string) error { return wtReg.Close() }, nil
		},
	})

	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: fullExec.Specs()},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: fullExec})

	out, err := loop.RunTurn(context.Background(), "run denied and worktree", agent.TurnHooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(out.FinalMessage.Content, "denied by policy") {
		t.Errorf("expected parent deny policy enforced inside task sub-agent, got:\n%s", out.FinalMessage.Content)
	}
	if !strings.Contains(out.FinalMessage.Content, wtDir) {
		t.Errorf("expected isolated worktree path reported in task output, got:\n%s", out.FinalMessage.Content)
	}
	// wt_only.txt must exist ONLY in isolated worktree wtDir, NOT in parent ws.WorktreeRoot!
	if _, err := os.Stat(filepath.Join(wtDir, "wt_only.txt")); err != nil {
		t.Errorf("expected wt_only.txt in isolated worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.WorktreeRoot, "wt_only.txt")); err == nil {
		t.Errorf("wt_only.txt leaked into parent worktree!")
	}
}

func TestTwoParallelTaskSubagentsEditSameFileWithoutLostEditsAndSerializePrompts(t *testing.T) {
	t.Parallel()

	term := newReactiveTerminal(t)
	prompter := ui.NewPrompter(ui.PrompterOptions{
		In:       term.pr,
		Out:      term,
		Styles:   ui.NewStyles(true),
		Terminal: subagentFakeTTY{},
	})

	// Mode "default" forces every edit_file call from both sub-agents through Prompter.ApproveEdit!
	ws, auth, reg := setupRealWorkspaceTools(t, "default", nil, prompter)
	sharedPath := filepath.Join(ws.WorktreeRoot, "shared.go")
	initial := "package shared\n\nfunc First() int { return 1 }\nfunc Second() int { return 2 }\n"
	if err := os.WriteFile(sharedPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	// Barrier synchronizes both sub-agents so they read shared.go simultaneously before either writes,
	// deterministically exercising the concurrent read-before-edit race + retry + serialized prompt queue!
	var readersReady atomic.Int32
	bothRead := make(chan struct{})
	var closeOnce sync.Once

	dynClient := &dynamicTurnClient{
		handler: func(req llm.ChatRequest) llm.ChatResponse {
			// Identify whether this request belongs to main, task First, or task Second.
			firstUser := ""
			for _, m := range req.Messages {
				if m.Role == llm.RoleUser {
					firstUser = m.Content
					break
				}
			}
			last := req.Messages[len(req.Messages)-1]

			if strings.Contains(firstUser, "spawn both tasks") {
				if last.Role == llm.RoleUser {
					return llm.ChatResponse{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							ToolCalls: []llm.ToolCall{
								{ID: "call_t1", Name: "task", Arguments: `{"description":"update First","prompt":"TASK_FIRST"}`},
								{ID: "call_t2", Name: "task", Arguments: `{"description":"update Second","prompt":"TASK_SECOND"}`},
							},
						},
					}
				}
				return llm.ChatResponse{
					Message: llm.Message{Role: llm.RoleAssistant, Content: "both parallel tasks finished"},
				}
			}

			isFirst := strings.Contains(firstUser, "TASK_FIRST")
			oldLine := "func Second() int { return 2 }"
			newLine := "func Second() int { return 20 }"
			if isFirst {
				oldLine = "func First() int { return 1 }"
				newLine = "func First() int { return 10 }"
			}
			editArgs, _ := json.Marshal(map[string]string{
				"path":     "shared.go",
				"old_text": oldLine,
				"new_text": newLine,
			})

			switch {
			case last.Role == llm.RoleUser:
				return llm.ChatResponse{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{
							{ID: "r1", Name: "read_file", Arguments: `{"path":"shared.go"}`},
						},
					},
				}
			case last.Role == llm.RoleTool && strings.HasPrefix(last.ToolCallID, "r"):
				if last.ToolCallID == "r1" {
					if readersReady.Add(1) == 2 {
						closeOnce.Do(func() { close(bothRead) })
					}
					<-bothRead
				}
				return llm.ChatResponse{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{
							{ID: "e_" + last.ToolCallID, Name: "edit_file", Arguments: string(editArgs)},
						},
					},
				}
			case last.Role == llm.RoleTool && strings.HasPrefix(last.ToolCallID, "e_"):
				if strings.Contains(last.Content, "file changed since last read") {
					// Re-read fresh file and retry edit!
					return llm.ChatResponse{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							ToolCalls: []llm.ToolCall{
								{ID: "r2", Name: "read_file", Arguments: `{"path":"shared.go"}`},
							},
						},
					}
				}
				return llm.ChatResponse{
					Message: llm.Message{Role: llm.RoleAssistant, Content: "updated successfully"},
				}
			default:
				return llm.ChatResponse{
					Message: llm.Message{Role: llm.RoleAssistant, Content: "done"},
				}
			}
		},
	}

	router := newFakeModelRouter(dynClient, dynClient, 128000)
	fullExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router:           router,
		ParentAuthorizer: auth,
		WorktreeRoot:     ws.WorktreeRoot,
		ScopeBinder:      tools.BindSubagentScope,
	})

	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{BaseSystemPrompt: "Coordinator", Tools: fullExec.Specs()},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: fullExec})

	out, err := loop.RunTurn(context.Background(), "spawn both tasks", agent.TurnHooks{})
	if err != nil {
		t.Fatalf("RunTurn parallel tasks: %v", err)
	}
	if out.FinalMessage.Content != "both parallel tasks finished" {
		t.Fatalf("unexpected main output: %q", out.FinalMessage.Content)
	}

	// 1. Verify NEITHER edit was lost on disk!
	finalBytes, err := os.ReadFile(sharedPath)
	if err != nil {
		t.Fatal(err)
	}
	finalGo := string(finalBytes)
	if !strings.Contains(finalGo, "func First() int { return 10 }") || !strings.Contains(finalGo, "func Second() int { return 20 }") {
		t.Fatalf("lost edit in concurrent sub-agent write! disk content:\n%s", finalGo)
	}

	// 2. Verify the dialogs named their sub-agent and never interleaved.
	rendered := term.String()
	if !strings.Contains(rendered, "task-1 · Edit file · shared.go") || !strings.Contains(rendered, "task-2 · Edit file · shared.go") {
		t.Errorf("expected both task-1 and task-2 dialog titles:\n%s", rendered)
	}
	// Between one dialog's title and the next one's, its question must show:
	// a second dialog never draws over an open one.
	segments := strings.Split(rendered, " · Edit file · shared.go")
	for _, seg := range segments[1:] {
		if !strings.Contains(seg, "Do you want to make this edit to shared.go?") {
			t.Fatalf("dialog missing its question (interleaved output!):\n%s", rendered)
		}
	}
}

type dynamicTurnClient struct {
	handler func(req llm.ChatRequest) llm.ChatResponse
}

func (d *dynamicTurnClient) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	if err := ctx.Err(); err != nil {
		return llm.ChatResponse{}, err
	}
	resp := d.handler(cloneChatReq(req))
	if onEvent != nil && resp.Message.Content != "" {
		if err := onEvent(llm.StreamEvent{TextDelta: resp.Message.Content}); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return resp, nil
}

func (*dynamicTurnClient) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

func TestWorktreeTaskExploreReadsWorktreeCapsSummaryAndReportsKeptWorktree(t *testing.T) {
	t.Parallel()

	ws, auth, reg := setupRealWorkspaceTools(t, "acceptEdits", nil, nil)
	wtDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wtDir, "wt_marker.txt"), []byte("WT-ONLY-MARKER\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtRoot, err := os.OpenRoot(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wtRoot.Close() })

	dynClient := &dynamicTurnClient{
		handler: func(req llm.ChatRequest) llm.ChatResponse {
			last := req.Messages[len(req.Messages)-1]
			call := func(id, name, args string) llm.ChatResponse {
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Name: name, Arguments: args}}}}
			}
			reply := func(s string) llm.ChatResponse {
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: s}}
			}
			switch {
			case last.Role == llm.RoleUser && strings.Contains(last.Content, "start"):
				return call("t_wt", "task", `{"description":"explore wt","prompt":"explore the worktree","worktree":true}`)
			case last.Role == llm.RoleUser && strings.Contains(last.Content, "explore the worktree"):
				return call("task_exp", "explore_codebase", `{"query":"read wt marker"}`)
			case last.Role == llm.RoleUser && strings.Contains(last.Content, "read wt marker"):
				return call("exp_read", "read_file", `{"path":"wt_marker.txt"}`)
			case last.ToolCallID == "exp_read":
				return reply("explore saw: " + last.Content + strings.Repeat("z", 40<<10))
			default:
				return reply(last.Content)
			}
		},
	}
	router := newFakeModelRouter(dynClient, dynClient, 128000)
	fullExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router:           router,
		ParentAuthorizer: auth,
		WorktreeRoot:     ws.WorktreeRoot,
		ScopeBinder:      tools.BindSubagentScope,
		WorktreeFactory: func(_ context.Context, _ string, childAuth *agent.Authorizer, _ string) (agent.ToolExecutor, string, func([]string) error, error) {
			wtWS := ws
			wtWS.WorktreeRoot = wtDir
			wtReg, rErr := tools.NewCoreRegistry(tools.CoreOptions{
				Workspace:     wtWS,
				WorkspaceRoot: wtRoot,
				Authorizer:    childAuth,
				ReadTracker:   tools.NewReadTracker(),
				SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
			})
			if rErr != nil {
				return nil, "", nil, rErr
			}
			cleanup := func([]string) error {
				_ = wtReg.Close()
				return errors.New("worktree kept at " + wtDir + ": it has uncommitted changes")
			}
			return tools.AsAgentExecutor(wtReg), wtDir, cleanup, nil
		},
	})
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: fullExec.Specs()},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: fullExec})

	out, err := loop.RunTurn(context.Background(), "start", agent.TurnHooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	got := out.FinalMessage.Content
	if !strings.Contains(got, "WT-ONLY-MARKER") {
		t.Fatalf("explore inside a worktree task did not read the worktree:\n%.600s", got)
	}
	if len(got) > 20<<10 || !strings.Contains(got, "summary truncated") {
		t.Fatalf("explore summary not capped (len %d)", len(got))
	}
	if !strings.Contains(got, "[worktree kept at "+wtDir) {
		t.Fatalf("kept worktree path not reported in the task result:\n%s", got[max(0, len(got)-400):])
	}
}

// A worktree task lists the skills its executor carries (WithSkills), not the
// main checkout's, and an explore sub-agent gets no skill tool because its
// prompt has no <available_skills>.
func TestWorktreeTaskListsWorktreeSkillsAndExploreHasNoSkillTool(t *testing.T) {
	t.Parallel()

	newExec := func() *fakeToolExecutor {
		return &fakeToolExecutor{tools: map[string]fakeTool{
			"read_file": {
				spec: llm.ToolSpec{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)},
				risk: agent.ToolRiskReadOnly,
				fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					return agent.ToolResult{Content: "x"}, nil
				},
			},
			"skill": {
				spec: llm.ToolSpec{Name: "skill", Parameters: json.RawMessage(`{"type":"object"}`)},
				risk: agent.ToolRiskReadOnly,
				fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					return agent.ToolResult{Content: "SKILL BODY"}, nil
				},
			},
		}}
	}

	var mu sync.Mutex
	var taskSystem string
	var exploreTools []string
	var exploreSkillResult, exploreSystem string
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		sys := req.Messages[0].Content
		last := req.Messages[len(req.Messages)-1]
		call := func(id, name, args string) llm.ChatResponse {
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Name: name, Arguments: args}}}}
		}
		reply := func(s string) llm.ChatResponse {
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: s}}
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(sys, "read-only codebase explorer"):
			if last.Role == llm.RoleUser {
				exploreSystem = sys
				for _, tl := range req.Tools {
					exploreTools = append(exploreTools, tl.Name)
				}
				return call("exp_skill", "skill", `{"name":"wt-only"}`)
			}
			exploreSkillResult = last.Content
			return reply("explored")
		case strings.Contains(sys, "focused kode task sub-agent"):
			if last.Role == llm.RoleUser {
				taskSystem = sys
				return call("task_exp", "explore_codebase", `{"query":"probe"}`)
			}
			return reply("task done")
		default:
			if last.Role == llm.RoleUser {
				return call("main_task", "task", `{"description":"wt","prompt":"work","worktree":true}`)
			}
			return reply("main done")
		}
	}}
	router := newFakeModelRouter(client, client, 128000)

	fullExec := agent.NewExecutorWithSubagents(newExec(), agent.SubagentOptions{
		Router:       router,
		WorktreeRoot: t.TempDir(),
		SkillsLoader: func() []agent.SkillSummary {
			return []agent.SkillSummary{{Name: "main-only", Description: "from the main checkout"}}
		},
		WorktreeFactory: func(context.Context, string, *agent.Authorizer, string) (agent.ToolExecutor, string, func([]string) error, error) {
			wtExec := agent.WithSkills(newExec(), func() []agent.SkillSummary {
				return []agent.SkillSummary{{Name: "wt-only", Description: "from the worktree"}}
			})
			return wtExec, "/wt", nil, nil
		},
	})
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: fullExec.Specs()},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: fullExec})
	if _, err := loop.RunTurn(context.Background(), "start", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(taskSystem, "- wt-only: from the worktree") || strings.Contains(taskSystem, "main-only") {
		t.Fatalf("worktree task prompt must list the worktree's skills only:\n%s", taskSystem)
	}
	for name, sys := range map[string]string{"task": taskSystem, "explore": exploreSystem} {
		if !strings.Contains(sys, "Working directory: /wt\n") {
			t.Errorf("%s sub-agent in a worktree must name it as its working directory:\n%s", name, sys)
		}
	}
	if len(exploreTools) == 0 || slices.Contains(exploreTools, "skill") {
		t.Fatalf("explore tools = %v, want read-only tools without skill", exploreTools)
	}
	if strings.Contains(exploreSkillResult, "SKILL BODY") || !strings.Contains(exploreSkillResult, "forbidden") {
		t.Fatalf("explore must not run the skill tool, got %q", exploreSkillResult)
	}
}

// scriptedTerminal types each step's keys once its question is on screen,
// the way a person answers a dialog they can see.
type scriptedTerminal struct {
	pr    *io.PipeReader
	pw    *io.PipeWriter
	mu    sync.Mutex
	buf   strings.Builder
	from  int
	steps [][2]string
}

func newScriptedTerminal(t *testing.T, steps ...[2]string) *scriptedTerminal {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	return &scriptedTerminal{pr: pr, pw: pw, steps: steps}
}

func (s *scriptedTerminal) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Write(p)
	for len(s.steps) > 0 {
		i := strings.Index(s.buf.String()[s.from:], s.steps[0][0])
		if i < 0 {
			break
		}
		s.from += i + len(s.steps[0][0])
		keys := s.steps[0][1]
		go func() { _, _ = io.WriteString(s.pw, keys) }()
		s.steps = s.steps[1:]
	}
	return len(p), nil
}

func TestDeclinedEditSendsTheUsersNoteToTheModel(t *testing.T) {
	t.Parallel()

	term := newScriptedTerminal(t,
		[2]string{"Do you want to create notes.txt?", "3"},
		[2]string{"Tell kode what to do differently", "put it in README.md instead\r"},
	)
	prompter := ui.NewPrompter(ui.PrompterOptions{In: term.pr, Out: term, Styles: ui.NewStyles(true), Terminal: subagentFakeTTY{}})
	_, _, reg := setupRealWorkspaceTools(t, "default", nil, prompter)

	var toolResult string
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == llm.RoleTool {
			toolResult = last.Content
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "moving it"}}
		}
		return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "w1", Name: "write_file", Arguments: `{"path":"notes.txt","content":"hello\n"}`},
		}}}
	}}
	router := newFakeModelRouter(client, client, 128000)
	exec := tools.AsAgentExecutor(reg)
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Coordinator", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec}).RunTurn(t.Context(), "write notes", agent.TurnHooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(toolResult, "not approved") || !strings.Contains(toolResult, "put it in README.md instead") {
		t.Fatalf("the model's tool result = %q, want the refusal with the user's note", toolResult)
	}
	if out.StoppedByUser || out.FinalMessage.Content != "moving it" {
		t.Fatalf("a refusal with a note lets the turn go on: %+v", out)
	}
}

func TestSubagentEventsNameTheirCallAndReportTokensAndAnswer(t *testing.T) {
	t.Parallel()

	_, auth, reg := setupRealWorkspaceTools(t, "default", nil, nil)
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		first := ""
		for _, m := range req.Messages {
			if m.Role == llm.RoleUser {
				first = m.Content
				break
			}
		}
		last := req.Messages[len(req.Messages)-1]
		usage := llm.TokenUsage{InputTokens: 1000 * len(req.Messages), OutputTokens: 200}
		switch {
		case strings.Contains(first, "inspect"):
			if last.Role == llm.RoleUser {
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "t1", Name: "task", Arguments: `{"description":"Inspect memory usage","prompt":"look"}`},
				}}}
			}
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "summary"}}
		case last.Role == llm.RoleUser:
			return llm.ChatResponse{Usage: usage, HasUsage: true, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "g1", Name: "glob", Arguments: `{"pattern":"*.go"}`},
			}}}
		default:
			return llm.ChatResponse{Usage: usage, HasUsage: true, Message: llm.Message{Role: llm.RoleAssistant, Content: "memory is fine"}}
		}
	}}

	var mu sync.Mutex
	var events []agent.SubagentEvent
	var childTools []agent.ToolEvent
	hooks := agent.TurnHooks{
		OnSubagent: func(ev agent.SubagentEvent) { mu.Lock(); events = append(events, ev); mu.Unlock() },
		OnToolStart: func(ev agent.ToolEvent) {
			mu.Lock()
			childTools = append(childTools, ev)
			mu.Unlock()
		},
	}
	router := newFakeModelRouter(client, client, 128000)
	exec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router: router, ParentAuthorizer: auth, ScopeBinder: tools.BindSubagentScope, Hooks: hooks,
	})
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Coordinator", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec}).RunTurn(t.Context(), "inspect", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	var kinds []agent.SubagentEventKind
	for _, ev := range events {
		kinds = append(kinds, ev.Kind)
		if ev.Name != "task-1" || ev.Parent.AgentName != "main" || ev.Parent.ToolName != "task" || ev.Parent.Summary != "task: Inspect memory usage" {
			t.Errorf("event %+v does not name task-1 and the main agent's task call", ev)
		}
	}
	want := []agent.SubagentEventKind{agent.SubagentStarted, agent.SubagentProgress, agent.SubagentProgress, agent.SubagentFinished}
	if !slices.Equal(kinds, want) {
		t.Fatalf("event kinds = %v, want %v", kinds, want)
	}
	if last := events[len(events)-1]; last.Final != "memory is fine" || last.Err != nil || last.Tokens != events[2].Tokens || last.Tokens <= events[1].Tokens {
		t.Errorf("finished event = %+v, want the answer and a growing token count", last)
	}
	if len(childTools) != 1 || childTools[0].AgentName != "task-1" || childTools[0].ToolName != "glob" {
		t.Errorf("the sub-agent's tool events = %+v, want its glob call under task-1", childTools)
	}
}

// recordingApprover refuses every request and keeps the shell and edit
// prompts it was shown.
type recordingApprover struct {
	mu    sync.Mutex
	shell []ui.ShellPrompt
	edits []ui.EditPrompt
}

func (*recordingApprover) CanAnswer() bool { return true }
func (r *recordingApprover) ApproveEdit(_ context.Context, req ui.EditPrompt) (ui.ApprovalResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.edits = append(r.edits, req)
	return ui.ApprovalResult{}, nil
}
func (r *recordingApprover) ApproveShell(_ context.Context, req ui.ShellPrompt) (ui.ApprovalResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.shell = append(r.shell, req)
	return ui.ApprovalResult{}, nil
}
func (*recordingApprover) ApproveExternalRead(context.Context, ui.ExternalReadPrompt) (ui.ReadScope, error) {
	return ui.ReadDenied, nil
}
func (*recordingApprover) ApproveProjectHooks(context.Context, ui.ProjectHooksPrompt) (bool, error) {
	return false, nil
}

func TestApprovalRechecksFollowTheLivePolicy(t *testing.T) {
	t.Parallel()

	rec := &recordingApprover{}
	_, auth, reg := setupRealWorkspaceTools(t, "default", nil, rec)
	if _, err := reg.Execute(t.Context(), "bash", json.RawMessage(`{"command":"ls /usr/bin"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Execute(t.Context(), "write_file", json.RawMessage(`{"path":"n.txt","content":"x\n"}`)); err != nil {
		t.Fatal(err)
	}
	if len(rec.shell) != 1 || len(rec.edits) != 1 || rec.shell[0].Recheck == nil || rec.edits[0].Recheck == nil {
		t.Fatalf("prompts without a recheck: shell %+v edits %+v", rec.shell, rec.edits)
	}
	if !rec.shell[0].CanPersistPrefix || !slices.Equal(rec.shell[0].PersistPrefixes, []string{"ls"}) {
		t.Errorf("don't ask again offer = %v %v, want the policy's preview [ls]", rec.shell[0].CanPersistPrefix, rec.shell[0].PersistPrefixes)
	}
	if rec.shell[0].Recheck() || rec.edits[0].Recheck() {
		t.Fatal("nothing changed yet, so the rechecks must still ask")
	}
	// What the answers in a parallel agent's dialog do.
	if err := auth.PersistShellPrefixes([]string{"ls"}); err != nil {
		t.Fatal(err)
	}
	if err := auth.EnableAcceptEdits(); err != nil {
		t.Fatal(err)
	}
	if !rec.shell[0].Recheck() || !rec.edits[0].Recheck() {
		t.Error("after the grants the queued prompts must be allowed without asking")
	}
}

func TestSubagentTokensSumEveryRequestOfTheSubagent(t *testing.T) {
	t.Parallel()

	_, auth, reg := setupRealWorkspaceTools(t, "default", nil, nil)
	inputs := []int{10_000, 12_000, 15_000}
	var childReqs atomic.Int32
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		isChild := slices.ContainsFunc(req.Messages, func(m llm.Message) bool {
			return m.Role == llm.RoleUser && strings.HasPrefix(m.Content, "Task (")
		})
		if !isChild {
			if req.Messages[len(req.Messages)-1].Role == llm.RoleUser {
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "t1", Name: "task", Arguments: `{"description":"Inspect","prompt":"inspect"}`},
				}}}
			}
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "summary"}}
		}
		n := int(childReqs.Add(1))
		usage := llm.TokenUsage{InputTokens: inputs[n-1], CachedInputTokens: inputs[n-1] / 2, OutputTokens: 100}
		if n < len(inputs) {
			return llm.ChatResponse{Usage: usage, HasUsage: true, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: strings.Repeat("g", n), Name: "glob", Arguments: `{"pattern":"*.go"}`},
			}}}
		}
		return llm.ChatResponse{Usage: usage, HasUsage: true, Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}
	}}

	var mu sync.Mutex
	var tokens []int
	hooks := agent.TurnHooks{OnSubagent: func(ev agent.SubagentEvent) {
		mu.Lock()
		defer mu.Unlock()
		if ev.Kind != agent.SubagentStarted {
			tokens = append(tokens, ev.Tokens)
		}
	}}
	router := newFakeModelRouter(client, client, 128000)
	exec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router: router, ParentAuthorizer: auth, ScopeBinder: tools.BindSubagentScope, Hooks: hooks,
	})
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Coordinator", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec}).RunTurn(t.Context(), "inspect", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	// Cached input is part of each request's input, as the session usage summary counts it.
	want := []int{10_100, 22_200, 37_300, 37_300}
	if !slices.Equal(tokens, want) {
		t.Fatalf("progress and finished tokens = %v, want the running total %v", tokens, want)
	}
}

// askHooks answers PreToolUse for the named tools with "ask", as a user hook
// that prints {"decision":"ask"} does. Only the methods a sub-agent call
// reaches are implemented.
type askHooks struct {
	agent.LifecycleHooks
	asks    []string
	updated json.RawMessage
	posted  []string
}

func (h *askHooks) PreToolUse(_ context.Context, _, tool, _ string, _ json.RawMessage) (agent.HookDecision, error) {
	if !slices.Contains(h.asks, tool) {
		return agent.HookDecision{}, nil
	}
	return agent.HookDecision{ForceAsk: "sub-agents need my ok", UpdatedInput: h.updated}, nil
}

func (h *askHooks) PostToolUse(_ context.Context, _, tool, _ string, _ json.RawMessage, _ string, _ bool) (string, error) {
	h.posted = append(h.posted, tool)
	return "", nil
}

func (*askHooks) SubagentStop(context.Context, string, bool, string) (agent.HookDecision, error) {
	return agent.HookDecision{}, nil
}

const askedSubagentArgs = `{"description":"old label","prompt":"p","query":"old query"}`

type askedCall struct {
	name      string
	confirm   bool
	answer    *agent.ToolResult
	updated   string
	wantRuns  int
	wantLabel string
}

func TestPreToolUseAskHoldsForSubagentTools(t *testing.T) {
	t.Parallel()

	for _, tool := range []string{"task", "explore_codebase"} {
		for _, tc := range []askedCall{
			{name: "nobody to ask"},
			{name: "declined", confirm: true, answer: &agent.ToolResult{Content: "not approved", IsError: true, UserRejected: true}, wantLabel: "old"},
			{name: "approved", confirm: true, wantRuns: 1, wantLabel: "old"},
			{
				name: "approved rewritten call", confirm: true, wantRuns: 1, wantLabel: "new",
				updated: `{"description":"new label","prompt":"p","query":"new query"}`,
			},
		} {
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				checkAskedSubagentCall(t, tool, tc)
			})
		}
	}
}

func checkAskedSubagentCall(t *testing.T, tool string, tc askedCall) {
	t.Helper()
	child := &scriptedLoopClient{steps: []scriptedStep{textResp("child ran")}}
	hooks := &askHooks{asks: []string{tool}, updated: json.RawMessage(tc.updated)}
	var asked []string
	opts := agent.SubagentOptions{Router: newFakeModelRouter(child, nil, 100000), LifecycleHooks: hooks}
	if tc.confirm {
		opts.ConfirmHookAsk = func(_ context.Context, name, label, reason string) (*agent.ToolResult, error) {
			asked = append(asked, name+"|"+label+"|"+reason)
			return tc.answer, nil
		}
	}
	exec := agent.NewExecutorWithSubagents(&fakeToolExecutor{}, opts)

	res, err := exec.Execute(context.Background(), tool, json.RawMessage(askedSubagentArgs))
	if err != nil {
		t.Fatal(err)
	}
	if len(child.reqs) != tc.wantRuns || len(hooks.posted) != tc.wantRuns {
		t.Fatalf("sub-agent made %d requests and PostToolUse ran for %v, want %d of each; result %+v", len(child.reqs), hooks.posted, tc.wantRuns, res)
	}
	if rejected := tc.answer != nil; res.UserRejected != rejected {
		t.Errorf("result = %+v, want UserRejected %v", res, rejected)
	}
	if !tc.confirm {
		if !res.IsError || !strings.Contains(res.Content, "requires interactive approval") || !strings.Contains(res.Content, "sub-agents need my ok") {
			t.Fatalf("result = %+v, want a refusal naming the hook's reason", res)
		}
		return
	}
	if len(asked) != 1 || !strings.HasPrefix(asked[0], tool+"|") || !strings.Contains(asked[0], tc.wantLabel) ||
		!strings.HasSuffix(asked[0], "|sub-agents need my ok") {
		t.Fatalf("asked = %q, want one question about the %s call as it will run (%q)", asked, tool, tc.wantLabel)
	}
}

func TestPreToolUseAskHoldsForExploreInsideATask(t *testing.T) {
	t.Parallel()

	taskClient := &scriptedLoopClient{steps: []scriptedStep{
		toolResp(llm.ToolCall{ID: "x", Name: "explore_codebase", Arguments: `{"query":"q"}`}),
		textResp("could not explore"),
	}}
	explorer := &scriptedLoopClient{}
	exec := agent.NewExecutorWithSubagents(&fakeToolExecutor{}, agent.SubagentOptions{
		Router:         newFakeModelRouter(taskClient, explorer, 100000),
		LifecycleHooks: &askHooks{asks: []string{"explore_codebase"}},
	})
	if _, err := exec.Execute(context.Background(), "task", json.RawMessage(askedSubagentArgs)); err != nil {
		t.Fatal(err)
	}
	if len(explorer.reqs) != 0 || len(taskClient.reqs) != 2 {
		t.Fatalf("explorer made %d requests and the task %d, want 0 and 2", len(explorer.reqs), len(taskClient.reqs))
	}
	last := taskClient.reqs[1].Messages
	if got := last[len(last)-1]; !strings.Contains(got.Content, "requires interactive approval") {
		t.Fatalf("the task was told %q, want the refusal", got.Content)
	}
}

// runChildScript runs a sub-agent tool whose child model follows steps and
// whose read_file answers with read, with a cap of two steps.
func runChildScript(t *testing.T, tool, args string, read agent.ToolResult, steps ...scriptedStep) agent.ToolResult {
	t.Helper()
	newExec := func() *fakeToolExecutor {
		return &fakeToolExecutor{tools: map[string]fakeTool{"read_file": simpleTool("read_file", agent.ToolRiskReadOnly,
			func(context.Context, json.RawMessage) (agent.ToolResult, error) { return read, nil })}}
	}
	exec := agent.NewExecutorWithSubagents(newExec(), agent.SubagentOptions{
		Router:          newFakeModelRouter(&scriptedLoopClient{steps: steps}, nil, 100000),
		TaskMaxSteps:    2,
		ExploreMaxSteps: 2,
		WorktreeFactory: func(context.Context, string, *agent.Authorizer, string) (agent.ToolExecutor, string, func([]string) error, error) {
			return newExec(), "/wt", nil, nil
		},
	})
	res, err := exec.Execute(context.Background(), tool, json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A sub-agent that ends without a final answer must say so to its parent, in
// the content too: a provider never receives IsError.
func TestSubagentThatDidNotFinishSaysSo(t *testing.T) {
	t.Parallel()

	call := llm.ToolCall{ID: "a", Name: "read_file", Arguments: `{}`}
	capped := func(text string) []scriptedStep {
		last := toolResp(call)
		last.resp.Message.Content = text
		return []scriptedStep{toolResp(call), last}
	}
	cut := textResp("Half of the answ")
	cut.resp.FinishReason = "length"

	for _, tool := range []string{"task", "explore_codebase"} {
		for _, tc := range []struct {
			name  string
			steps []scriptedStep
			want  []string
		}{
			{"step cap with text", capped("Now I will update the callers."), []string{"Now I will update the callers.", "maximum 2 steps"}},
			{"step cap without text", capped(""), []string{"maximum 2 steps"}},
			{"long reply at the step cap", capped(strings.Repeat("x", 20<<10)), []string{"maximum 2 steps"}},
			{"reply cut off", []scriptedStep{cut}, []string{"Half of the answ", "cut off"}},
			{"empty reply", []scriptedStep{textResp("")}, []string{"the reply was empty"}},
		} {
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				res := runChildScript(t, tool, `{"description":"d","prompt":"migrate","query":"q"}`, agent.ToolResult{Content: "body"}, tc.steps...)
				if !res.IsError || res.UserRejected || !strings.HasSuffix(res.Summary, ", did not finish") {
					t.Fatalf("result = IsError %v UserRejected %v Summary %q, want an unfinished sub-agent", res.IsError, res.UserRejected, res.Summary)
				}
				for _, want := range append(tc.want, "did not finish") {
					if strings.Count(res.Content, want) != 1 {
						t.Errorf("content should say %q exactly once:\n%.300s", want, res.Content)
					}
				}
			})
		}
	}
}

func TestSubagentResultFollowsHowTheChildEnded(t *testing.T) {
	t.Parallel()

	const args = `{"description":"d","prompt":"p","query":"q"}`
	read := llm.ToolCall{ID: "a", Name: "read_file", Arguments: `{}`}

	for _, tool := range []string{"task", "explore_codebase"} {
		t.Run(tool+"/normal answer", func(t *testing.T) {
			t.Parallel()
			res := runChildScript(t, tool, args, agent.ToolResult{}, textResp("the answer"))
			reply, _, _ := strings.Cut(res.Content, "\n[task-1 changed no files")
			if res.IsError || reply != "the answer" || strings.Contains(res.Summary, "did not finish") {
				t.Fatalf("result = %+v, want the reply as it is", res)
			}
		})
		t.Run(tool+"/declined action", func(t *testing.T) {
			t.Parallel()
			declined := agent.ToolResult{Content: "not approved", IsError: true, UserRejected: true}
			res := runChildScript(t, tool, args, declined, toolResp(read))
			if !res.UserRejected || !res.IsError || !strings.Contains(res.Content, "stopped: user declined action]") {
				t.Fatalf("result = %+v, want the refusal to reach the parent", res)
			}
		})
	}
	t.Run("task in a worktree", func(t *testing.T) {
		t.Parallel()
		res := runChildScript(t, "task", `{"description":"d","prompt":"p","worktree":true}`, agent.ToolResult{}, textResp(""))
		if !res.IsError || !strings.HasPrefix(res.Content, "[worktree: /wt]\n[the reply was empty]\n") {
			t.Fatalf("result = %+v, want the worktree line first", res)
		}
	})
}
