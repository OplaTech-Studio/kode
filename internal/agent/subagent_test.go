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

	"github.com/SangTran-127/kode/internal/agent"
	"github.com/SangTran-127/kode/internal/config"
	"github.com/SangTran-127/kode/internal/llm"
	"github.com/SangTran-127/kode/internal/sandbox"
	"github.com/SangTran-127/kode/internal/tools"
	"github.com/SangTran-127/kode/internal/ui"
)

type subagentFakeTTY struct{}

func (subagentFakeTTY) IsTerminal() bool                  { return true }
func (subagentFakeTTY) MakeRaw() (func(), error)          { return func() {}, nil }
func (subagentFakeTTY) Size() (cols, rows int, err error) { return 100, 30, nil }
func (subagentFakeTTY) FlushInput() int                   { return 0 }

// reactiveTerminal simulates a human pressing 'y' only after each approval prompt
// question is rendered to Out, respecting Prompter's typeahead flush guard.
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
	count := strings.Count(r.buf.String(), "apply this edit?")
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
		WorktreeFactory: func(_ context.Context, _ string, childAuth *agent.Authorizer) (agent.ToolExecutor, string, func() error, error) {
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
			return tools.AsAgentExecutor(wtReg), wtDir, wtReg.Close, nil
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

	// 2. Verify UI prompts displayed agent labels, hid [a]uto-edit, and never interleaved mid-prompt!
	rendered := term.String()
	if !strings.Contains(rendered, "[agent: task-1]") || !strings.Contains(rendered, "[agent: task-2]") {
		t.Errorf("expected both [agent: task-1] and [agent: task-2] prompt headers:\n%s", rendered)
	}
	if strings.Contains(rendered, "[a]uto-edit") {
		t.Errorf("sub-agent prompts must not offer [a]uto-edit:\n%s", rendered)
	}
	// Check prompt serialization: between every "[agent: task-" header and its "apply this edit?"
	// question + answered "y\r\n", no OTHER "[agent: task-" header may appear!
	segments := strings.Split(rendered, "[agent: task-")
	for _, seg := range segments[1:] {
		qIdx := strings.Index(seg, "apply this edit?")
		if qIdx < 0 {
			t.Fatalf("prompt block missing approval question (interleaved output!):\n%s", rendered)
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
		WorktreeFactory: func(_ context.Context, _ string, childAuth *agent.Authorizer) (agent.ToolExecutor, string, func() error, error) {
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
			cleanup := func() error {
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
	var exploreSkillResult string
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
		Router: router,
		SkillsLoader: func() []agent.SkillSummary {
			return []agent.SkillSummary{{Name: "main-only", Description: "from the main checkout"}}
		},
		WorktreeFactory: func(context.Context, string, *agent.Authorizer) (agent.ToolExecutor, string, func() error, error) {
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
	if len(exploreTools) == 0 || slices.Contains(exploreTools, "skill") {
		t.Fatalf("explore tools = %v, want read-only tools without skill", exploreTools)
	}
	if strings.Contains(exploreSkillResult, "SKILL BODY") || !strings.Contains(exploreSkillResult, "forbidden") {
		t.Fatalf("explore must not run the skill tool, got %q", exploreSkillResult)
	}
}
