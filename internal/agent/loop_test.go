package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type scriptedStep struct {
	resp llm.ChatResponse
	err  error
}

type scriptedLoopClient struct {
	mu    sync.Mutex
	steps []scriptedStep
	reqs  []llm.ChatRequest
}

func (c *scriptedLoopClient) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	if err := ctx.Err(); err != nil {
		return llm.ChatResponse{}, err
	}
	c.mu.Lock()
	c.reqs = append(c.reqs, cloneChatReq(req))
	if len(c.steps) == 0 {
		c.mu.Unlock()
		return llm.ChatResponse{}, errors.New("unexpected extra StreamChat call")
	}
	step := c.steps[0]
	c.steps = c.steps[1:]
	c.mu.Unlock()

	if step.err != nil {
		return llm.ChatResponse{}, step.err
	}
	if onEvent != nil {
		if step.resp.Message.ReasoningContent != "" {
			if err := onEvent(llm.StreamEvent{ReasoningDelta: step.resp.Message.ReasoningContent}); err != nil {
				return llm.ChatResponse{}, err
			}
		}
		if step.resp.Message.Content != "" {
			if err := onEvent(llm.StreamEvent{TextDelta: step.resp.Message.Content}); err != nil {
				return llm.ChatResponse{}, err
			}
		}
	}
	return step.resp, nil
}

func (*scriptedLoopClient) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

func cloneChatReq(req llm.ChatRequest) llm.ChatRequest {
	raw, _ := json.Marshal(req)
	var out llm.ChatRequest
	_ = json.Unmarshal(raw, &out)
	return out
}

type fakeModelRouter struct {
	mainClient llm.Client
	fastClient llm.Client
	mainSpec   config.ModelSpec
	fastSpec   config.ModelSpec
	mu         sync.Mutex
	usages     []llm.TokenUsage
}

func newFakeModelRouter(mainClient, fastClient llm.Client, ctxWindow int) *fakeModelRouter {
	if fastClient == nil {
		fastClient = mainClient
	}
	if ctxWindow <= 0 {
		ctxWindow = 128000
	}
	return &fakeModelRouter{
		mainClient: mainClient,
		fastClient: fastClient,
		mainSpec:   config.ModelSpec{Provider: "default", Model: "main-model", ContextWindow: ctxWindow},
		fastSpec:   config.ModelSpec{Provider: "default", Model: "fast-model", ContextWindow: ctxWindow},
	}
}

func (r *fakeModelRouter) Main() (llm.Client, config.ModelSpec, error) {
	return r.mainClient, r.mainSpec, nil
}

func (r *fakeModelRouter) Fast() (llm.Client, config.ModelSpec, error) {
	return r.fastClient, r.fastSpec, nil
}

func (r *fakeModelRouter) Compact() (llm.Client, config.ModelSpec, error) {
	return r.mainClient, r.mainSpec, nil
}

func (r *fakeModelRouter) RecordUsage(_ config.ModelSpec, u llm.TokenUsage) {
	r.mu.Lock()
	r.usages = append(r.usages, u)
	r.mu.Unlock()
}

type fakeTool struct {
	spec llm.ToolSpec
	risk agent.ToolRisk
	fn   func(ctx context.Context, args json.RawMessage) (agent.ToolResult, error)
}

type fakeToolExecutor struct {
	deferred string // a tool that is not offered, and only found by a search
	tools    map[string]fakeTool
}

func (e *fakeToolExecutor) Specs() []llm.ToolSpec {
	out := make([]llm.ToolSpec, 0, len(e.tools))
	for name, t := range e.tools {
		if name != e.deferred {
			out = append(out, t.spec)
		}
	}
	return out
}

func (e *fakeToolExecutor) Risk(name string, _ json.RawMessage) (agent.ToolRisk, string) {
	if t, ok := e.tools[name]; ok {
		return t.risk, name
	}
	return agent.ToolRiskExecShell, name
}

func (e *fakeToolExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (agent.ToolResult, error) {
	t, ok := e.tools[name]
	if !ok {
		return agent.ToolResult{Content: "unknown tool " + name, IsError: true}, nil
	}
	return t.fn(ctx, args)
}

func TestLoopParallelReadOnlyToolsPreserveExactToolCallIDOrderAndPrefixBytes(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	memFile := filepath.Join(stateDir, "MEMORY.md")
	if err := os.WriteFile(memFile, []byte("initial-pinned-memory\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Barrier proves all 3 read-only tool calls actually execute concurrently, while finishing in reverse order!
	var active atomic.Int32
	allStarted := make(chan struct{})
	var once sync.Once

	exec := &fakeToolExecutor{
		tools: map[string]fakeTool{
			"read_file": {
				spec: llm.ToolSpec{Name: "read_file", Description: "Read", Parameters: json.RawMessage(`{"type":"object"}`)},
				risk: agent.ToolRiskReadOnly,
				fn: func(_ context.Context, args json.RawMessage) (agent.ToolResult, error) {
					var p struct {
						ID    int `json:"id"`
						Delay int `json:"delay_ms"`
					}
					_ = json.Unmarshal(args, &p)
					if active.Add(1) == 3 {
						once.Do(func() { close(allStarted) })
					}
					select {
					case <-allStarted:
					case <-time.After(2 * time.Second):
						return agent.ToolResult{}, errors.New("read-only tools did not run concurrently")
					}
					time.Sleep(time.Duration(p.Delay) * time.Millisecond)
					return agent.ToolResult{Content: fmt.Sprintf("result-%d", p.ID)}, nil
				},
			},
			"edit_file": {
				spec: llm.ToolSpec{Name: "edit_file", Description: "Edit", Parameters: json.RawMessage(`{"type":"object"}`)},
				risk: agent.ToolRiskEditFile,
				fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					return agent.ToolResult{Content: "edited"}, nil
				},
			},
		},
	}

	client := &scriptedLoopClient{
		steps: []scriptedStep{
			{
				resp: llm.ChatResponse{
					Message: llm.Message{
						Role:             llm.RoleAssistant,
						ReasoningContent: "need 3 files in parallel",
						ToolCalls: []llm.ToolCall{
							{ID: "call_alpha", Name: "read_file", Arguments: `{"id":1,"delay_ms":40}`},
							{ID: "call_beta", Name: "read_file", Arguments: `{"id":2,"delay_ms":15}`},
							{ID: "call_gamma", Name: "read_file", Arguments: `{"id":3,"delay_ms":1}`},
						},
					},
					Usage:    llm.TokenUsage{InputTokens: 300, OutputTokens: 30},
					HasUsage: true,
				},
			},
			{
				resp: llm.ChatResponse{
					Message:  llm.Message{Role: llm.RoleAssistant, Content: "All 3 files analyzed."},
					Usage:    llm.TokenUsage{InputTokens: 420, CachedInputTokens: 300, OutputTokens: 12},
					HasUsage: true,
				},
			},
			{
				resp: llm.ChatResponse{
					Message:  llm.Message{Role: llm.RoleAssistant, Content: "Turn 2 response."},
					Usage:    llm.TokenUsage{InputTokens: 450, CachedInputTokens: 420, OutputTokens: 10},
					HasUsage: true,
				},
			},
		},
	}

	router := newFakeModelRouter(client, nil, 128000)
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{
			BaseSystemPrompt: "Immutable system.",
			ProjectStateDir:  stateDir,
			Tools:            exec.Specs(),
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	loop := agent.NewLoop(agent.LoopOptions{
		Session:  sess,
		Router:   router,
		Executor: exec,
	})

	out1, err := loop.RunTurn(context.Background(), "analyze files", agent.TurnHooks{})
	if err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if out1.FinalMessage.Content != "All 3 files analyzed." {
		t.Fatalf("unexpected final message: %q", out1.FinalMessage.Content)
	}

	// Mutate MEMORY.md on disk mid-session before Turn 2!
	if err := os.WriteFile(memFile, []byte("MUTATED MID SESSION MEMORY\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = loop.RunTurn(context.Background(), "follow-up question", agent.TurnHooks{})
	if err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}

	if len(client.reqs) != 3 {
		t.Fatalf("len(reqs) = %d, want 3", len(client.reqs))
	}

	// 1. Verify exact byte-for-byte prefix invariance (Messages[0] and Tools) across ALL requests!
	sys0, _ := json.Marshal(client.reqs[0].Messages[0])
	tools0, _ := json.Marshal(client.reqs[0].Tools)
	for i := 1; i < len(client.reqs); i++ {
		sysI, _ := json.Marshal(client.reqs[i].Messages[0])
		toolsI, _ := json.Marshal(client.reqs[i].Tools)
		if !bytes.Equal(sys0, sysI) {
			t.Fatalf("request %d system prefix mutated!\nreq0: %s\nreq%d: %s", i, sys0, i, sysI)
		}
		if !bytes.Equal(tools0, toolsI) {
			t.Fatalf("request %d tools prefix mutated!", i)
		}
	}

	// 2. Verify reasoning_content preserved on step 2 tool continuation AND tool_call_id order preserved!
	req2Msgs := client.reqs[1].Messages
	// Expected: [0]=system, [1]=user, [2]=assistant(reasoning+3 tool_calls), [3]=tool(call_alpha), [4]=tool(call_beta), [5]=tool(call_gamma)
	if len(req2Msgs) != 6 {
		t.Fatalf("len(req2Msgs) = %d, want 6", len(req2Msgs))
	}
	if req2Msgs[2].ReasoningContent != "need 3 files in parallel" {
		t.Errorf("reasoning_content lost in tool continuation: %+v", req2Msgs[2])
	}
	wantIDs := []string{"call_alpha", "call_beta", "call_gamma"}
	wantContents := []string{"result-1", "result-2", "result-3"}
	for idx := range 3 {
		tm := req2Msgs[3+idx]
		if tm.Role != llm.RoleTool || tm.ToolCallID != wantIDs[idx] || tm.Content != wantContents[idx] {
			t.Fatalf("tool result[%d] = (%s, %q), want (%s, %q)", idx, tm.ToolCallID, tm.Content, wantIDs[idx], wantContents[idx])
		}
	}
}

func TestLoopCtrlCAndUserRejectionWithAndWithoutFeedback(t *testing.T) {
	t.Parallel()

	t.Run("Ctrl+C during tool prompt keeps the prompt and closes the turn", func(t *testing.T) {
		t.Parallel()
		exec := &fakeToolExecutor{
			tools: map[string]fakeTool{
				"edit_file": {
					spec: llm.ToolSpec{Name: "edit_file", Parameters: json.RawMessage(`{"type":"object"}`)},
					risk: agent.ToolRiskEditFile,
					fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
						return agent.ToolResult{}, ui.ErrInputInterrupted
					},
				},
			},
		}
		client := &scriptedLoopClient{
			steps: []scriptedStep{
				{
					resp: llm.ChatResponse{
						Message: llm.Message{
							Role:      llm.RoleAssistant,
							ToolCalls: []llm.ToolCall{{ID: "tc_edit", Name: "edit_file", Arguments: `{}`}},
						},
					},
				},
			},
		}
		sess, err := agent.NewSession(agent.SessionOptions{
			Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()},
		})
		if err != nil {
			t.Fatal(err)
		}
		loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(client, nil, 100000), Executor: exec})

		_, runErr := loop.RunTurn(context.Background(), "make edit", agent.TurnHooks{})
		if !errors.Is(runErr, ui.ErrInputInterrupted) {
			t.Fatalf("expected ErrInputInterrupted, got %v", runErr)
		}
		hist := sess.History()
		assertValidHistory(t, hist)
		if len(hist) != 4 || hist[0].Content != "make edit" || hist[3].Content != "[interrupted]" {
			t.Fatalf("history = %+v, want prompt, call, interrupted result, closing note", hist)
		}
	})

	t.Run("rejection [n] with feedback skips remaining batch mutations and redirects model", func(t *testing.T) {
		t.Parallel()
		var bashRan atomic.Bool
		exec := &fakeToolExecutor{
			tools: map[string]fakeTool{
				"edit_file": {
					spec: llm.ToolSpec{Name: "edit_file", Parameters: json.RawMessage(`{"type":"object"}`)},
					risk: agent.ToolRiskEditFile,
					fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
						return agent.ToolResult{
							Content:      "edit_file was not approved; feedback: use Sync.Pool instead",
							IsError:      true,
							UserRejected: true,
							Feedback:     "use Sync.Pool instead",
						}, nil
					},
				},
				"bash": {
					spec: llm.ToolSpec{Name: "bash", Parameters: json.RawMessage(`{"type":"object"}`)},
					risk: agent.ToolRiskExecShell,
					fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
						bashRan.Store(true)
						return agent.ToolResult{Content: "ok"}, nil
					},
				},
			},
		}

		client := &scriptedLoopClient{
			steps: []scriptedStep{
				{
					resp: llm.ChatResponse{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							ToolCalls: []llm.ToolCall{
								{ID: "tc_1", Name: "edit_file", Arguments: `{}`},
								{ID: "tc_2", Name: "bash", Arguments: `{"command":"go test"}`},
							},
						},
					},
				},
				{
					resp: llm.ChatResponse{
						Message: llm.Message{Role: llm.RoleAssistant, Content: "Switched approach to sync.Pool as requested."},
					},
				},
			},
		}

		sess, err := agent.NewSession(agent.SessionOptions{
			Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()},
		})
		if err != nil {
			t.Fatal(err)
		}
		loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(client, nil, 100000), Executor: exec})

		out, err := loop.RunTurn(context.Background(), "optimize buffer", agent.TurnHooks{})
		if err != nil {
			t.Fatalf("RunTurn with feedback: %v", err)
		}
		if bashRan.Load() {
			t.Fatalf("subsequent bash tool in same batch must NOT run after edit_file was rejected")
		}
		if out.FinalMessage.Content != "Switched approach to sync.Pool as requested." {
			t.Fatalf("unexpected final message: %q", out.FinalMessage.Content)
		}

		// Both tc_1 and tc_2 must have valid RoleTool messages in request 2 (zero dangling tool_call_id!).
		req2 := client.reqs[1].Messages
		if req2[3].ToolCallID != "tc_1" || req2[4].ToolCallID != "tc_2" {
			t.Fatalf("missing paired RoleTool messages in continuation request: %+v", req2)
		}
	})

	t.Run("rejection [n] without feedback stops turn and keeps the prompt", func(t *testing.T) {
		t.Parallel()
		exec := &fakeToolExecutor{
			tools: map[string]fakeTool{
				"edit_file": {
					spec: llm.ToolSpec{Name: "edit_file", Parameters: json.RawMessage(`{"type":"object"}`)},
					risk: agent.ToolRiskEditFile,
					fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
						return agent.ToolResult{
							Content:      "edit_file was not approved",
							IsError:      true,
							UserRejected: true,
							Feedback:     "",
						}, nil
					},
				},
			},
		}
		client := &scriptedLoopClient{
			steps: []scriptedStep{
				{
					resp: llm.ChatResponse{
						Message: llm.Message{
							Role:      llm.RoleAssistant,
							ToolCalls: []llm.ToolCall{{ID: "tc_1", Name: "edit_file", Arguments: `{}`}},
						},
					},
				},
			},
		}
		sess, err := agent.NewSession(agent.SessionOptions{
			Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()},
		})
		if err != nil {
			t.Fatal(err)
		}
		loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(client, nil, 100000), Executor: exec})

		out, err := loop.RunTurn(context.Background(), "delete handler", agent.TurnHooks{})
		if err != nil {
			t.Fatalf("RunTurn empty rejection: %v", err)
		}
		if !out.StoppedByUser {
			t.Fatalf("expected StoppedByUser=true when rejected with empty feedback")
		}
		hist := sess.History()
		assertValidHistory(t, hist)
		if len(hist) != 4 || hist[0].Content != "delete handler" {
			t.Fatalf("history = %+v, want prompt, call, result, closing note", hist)
		}
	})
}

// assertValidHistory checks that every tool call is answered before the next
// non-tool message and that history ends on a plain assistant message.
func assertValidHistory(t *testing.T, hist []llm.Message) {
	t.Helper()
	if len(hist) == 0 {
		t.Fatal("history is empty")
	}
	if last := hist[len(hist)-1]; last.Role != llm.RoleAssistant || len(last.ToolCalls) > 0 {
		t.Fatalf("history must end on a plain assistant message, got %+v", last)
	}
	pending := map[string]bool{}
	for i, m := range hist {
		if m.Role == llm.RoleTool {
			if !pending[m.ToolCallID] {
				t.Fatalf("message %d answers unknown or already answered call %q", i, m.ToolCallID)
			}
			delete(pending, m.ToolCallID)
			continue
		}
		if len(pending) > 0 {
			t.Fatalf("message %d follows unanswered tool calls %v", i, pending)
		}
		for _, tc := range m.ToolCalls {
			pending[tc.ID] = true
		}
	}
}

func toolResp(calls ...llm.ToolCall) scriptedStep {
	return scriptedStep{resp: llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}}}
}

func textResp(text string) scriptedStep {
	return scriptedStep{resp: llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: text}}}
}

func newTestLoop(t *testing.T, client llm.Client, exec *fakeToolExecutor, opts agent.LoopOptions) (*agent.Session, *agent.Loop) {
	t.Helper()
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()},
	})
	if err != nil {
		t.Fatal(err)
	}
	opts.Session = sess
	opts.Router = newFakeModelRouter(client, nil, 100000)
	opts.Executor = exec
	return sess, agent.NewLoop(opts)
}

func simpleTool(name string, risk agent.ToolRisk, fn func(ctx context.Context, args json.RawMessage) (agent.ToolResult, error)) fakeTool {
	return fakeTool{spec: llm.ToolSpec{Name: name, Parameters: json.RawMessage(`{"type":"object"}`)}, risk: risk, fn: fn}
}

func TestLoopAnswersMalformedToolArgumentsWithErrorAndContinues(t *testing.T) {
	t.Parallel()
	var ran atomic.Bool
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"write_file": simpleTool("write_file", agent.ToolRiskEditFile, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			ran.Store(true)
			return agent.ToolResult{Content: "written"}, nil
		}),
	}}
	client := &scriptedLoopClient{steps: []scriptedStep{
		toolResp(llm.ToolCall{ID: "tc_w", Name: "write_file", Arguments: `{"path":"a.go","content":"package a`}),
		textResp("retried in smaller pieces"),
	}}
	sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})

	out, err := loop.RunTurn(context.Background(), "write a big file", agent.TurnHooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if ran.Load() {
		t.Fatal("a tool call with malformed arguments must not execute")
	}
	if out.FinalMessage.Content != "retried in smaller pieces" {
		t.Fatalf("final = %q", out.FinalMessage.Content)
	}
	res := client.reqs[1].Messages[3]
	if res.Role != llm.RoleTool || res.ToolCallID != "tc_w" ||
		!strings.Contains(res.Content, "truncated") || !strings.Contains(res.Content, "{}") {
		t.Fatalf("tool result = %+v, want an error that names truncation and the {} replacement", res)
	}
	assertValidHistory(t, sess.History())
}

func TestLoopKeepsCompletedWorkWhenTurnIsInterrupted(t *testing.T) {
	t.Parallel()

	editExec := func(bashErr error) *fakeToolExecutor {
		return &fakeToolExecutor{tools: map[string]fakeTool{
			"edit_file": simpleTool("edit_file", agent.ToolRiskEditFile, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{Content: "edited"}, nil
			}),
			"bash": simpleTool("bash", agent.ToolRiskExecShell, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{}, bashErr
			}),
		}}
	}

	t.Run("Ctrl+C at a step-2 tool keeps step 1 and closes the turn", func(t *testing.T) {
		t.Parallel()
		client := &scriptedLoopClient{steps: []scriptedStep{
			toolResp(llm.ToolCall{ID: "tc_edit", Name: "edit_file", Arguments: `{}`}),
			toolResp(llm.ToolCall{ID: "tc_bash", Name: "bash", Arguments: `{}`}),
		}}
		sess, loop := newTestLoop(t, client, editExec(ui.ErrInputInterrupted), agent.LoopOptions{})

		out, err := loop.RunTurn(context.Background(), "edit then test", agent.TurnHooks{})
		if !errors.Is(err, ui.ErrInputInterrupted) {
			t.Fatalf("err = %v, want ErrInputInterrupted", err)
		}
		if !out.Incomplete || out.Notice == "" {
			t.Errorf("outcome = %+v, want Incomplete with a Notice", out)
		}
		hist := sess.History()
		assertValidHistory(t, hist)
		if hist[0].Content != "edit then test" || hist[2].ToolCallID != "tc_edit" || hist[2].Content != "edited" {
			t.Fatalf("completed step 1 lost: %+v", hist)
		}
		if last := hist[len(hist)-1]; !strings.Contains(last.Content, "interrupted") {
			t.Errorf("closing message = %q, want an interrupted note", last.Content)
		}
	})

	t.Run("model error at step 2 keeps step 1", func(t *testing.T) {
		t.Parallel()
		client := &scriptedLoopClient{steps: []scriptedStep{
			toolResp(llm.ToolCall{ID: "tc_edit", Name: "edit_file", Arguments: `{}`}),
			{err: errors.New("upstream 500")},
		}}
		sess, loop := newTestLoop(t, client, editExec(nil), agent.LoopOptions{})

		if _, err := loop.RunTurn(context.Background(), "edit", agent.TurnHooks{}); err == nil {
			t.Fatal("RunTurn succeeded, want the model error")
		}
		hist := sess.History()
		assertValidHistory(t, hist)
		if len(hist) != 4 || hist[2].Content != "edited" {
			t.Fatalf("history = %+v, want user, call, result, closing note", hist)
		}
	})

	t.Run("cancel during the first model call keeps the prompt", func(t *testing.T) {
		t.Parallel()
		client := &scriptedLoopClient{steps: []scriptedStep{{err: context.Canceled}}}
		sess, loop := newTestLoop(t, client, editExec(nil), agent.LoopOptions{})

		if _, err := loop.RunTurn(context.Background(), "hello", agent.TurnHooks{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		hist := sess.History()
		assertValidHistory(t, hist)
		if len(hist) != 2 || hist[0].Content != "hello" {
			t.Fatalf("history = %+v, want the prompt and a closing note", hist)
		}
	})
}

// One of two calls run side by side is interrupted: the turn stops, and both
// calls are still answered.
func TestLoopInterruptedConcurrentCallAnswersEveryCall(t *testing.T) {
	t.Parallel()
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"probe": simpleTool("probe", agent.ToolRiskReadOnly, func(_ context.Context, args json.RawMessage) (agent.ToolResult, error) {
			if strings.Contains(string(args), "stop") {
				return agent.ToolResult{}, ui.ErrInputInterrupted
			}
			return agent.ToolResult{Content: "probed"}, nil
		}),
	}}
	client := &scriptedLoopClient{steps: []scriptedStep{toolResp(
		llm.ToolCall{ID: "tc_stop", Name: "probe", Arguments: `{"x":"stop"}`},
		llm.ToolCall{ID: "tc_ok", Name: "probe", Arguments: `{}`},
	)}}
	sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})

	if _, err := loop.RunTurn(context.Background(), "look", agent.TurnHooks{}); !errors.Is(err, ui.ErrInputInterrupted) {
		t.Fatalf("err = %v, want ErrInputInterrupted", err)
	}
	hist := sess.History()
	assertValidHistory(t, hist)
	for _, m := range hist {
		if m.Role == llm.RoleTool && m.Content == "" {
			t.Errorf("call %s was committed with an empty result", m.ToolCallID)
		}
	}
}

func TestLoopParallelRejectionSkipsLaterCallsAndStops(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		risk     agent.ToolRisk
		feedback string
	}{
		{"read-only batch without feedback", agent.ToolRiskReadOnly, ""},
		{"sub-agent batch without feedback", agent.ToolRiskSubagent, ""},
		{"read-only batch with feedback", agent.ToolRiskReadOnly, "look in pkg/ instead"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var editRan atomic.Bool
			exec := &fakeToolExecutor{tools: map[string]fakeTool{
				"probe": simpleTool("probe", tc.risk, func(_ context.Context, args json.RawMessage) (agent.ToolResult, error) {
					if strings.Contains(string(args), "deny") {
						return agent.ToolResult{Content: "probe was not approved", IsError: true, UserRejected: true, Feedback: tc.feedback}, nil
					}
					return agent.ToolResult{Content: "probed"}, nil
				}),
				"edit_file": simpleTool("edit_file", agent.ToolRiskEditFile, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					editRan.Store(true)
					return agent.ToolResult{Content: "edited"}, nil
				}),
			}}
			steps := []scriptedStep{toolResp(
				llm.ToolCall{ID: "p1", Name: "probe", Arguments: `{"x":"deny"}`},
				llm.ToolCall{ID: "p2", Name: "probe", Arguments: `{"x":"ok"}`},
				llm.ToolCall{ID: "e1", Name: "edit_file", Arguments: `{}`},
			)}
			if tc.feedback != "" {
				steps = append(steps, textResp("adjusted"))
			}
			client := &scriptedLoopClient{steps: steps}
			sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})

			out, err := loop.RunTurn(context.Background(), "look around", agent.TurnHooks{})
			if err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			if editRan.Load() {
				t.Fatal("a call after a rejected parallel call must not run")
			}
			hist := sess.History()
			assertValidHistory(t, hist)
			var editResult string
			for _, m := range hist {
				if m.ToolCallID == "e1" {
					editResult = m.Content
				}
			}
			if !strings.Contains(editResult, "skipped") || !strings.Contains(editResult, "not approved") {
				t.Errorf("e1 result = %q, want a skip that says not approved", editResult)
			}
			if wantStop := tc.feedback == ""; out.StoppedByUser != wantStop {
				t.Errorf("StoppedByUser = %v, want %v", out.StoppedByUser, wantStop)
			}
		})
	}
}

// A provider refuses its own state next to a message that is no longer the one
// it wrote, so the state goes when the loop takes the calls out.
func TestProviderStateStaysOnlyWithTheMessageAsWritten(t *testing.T) {
	t.Parallel()
	withState := func(s scriptedStep, data string) scriptedStep {
		s.resp.Message.State = &llm.ProviderState{Protocol: "p", Model: "main-model", Data: []byte(data)}
		return s
	}
	call := func(id string) llm.ToolCall { return llm.ToolCall{ID: id, Name: "read_file", Arguments: `{}`} }
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"read_file": simpleTool("read_file", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "body"}, nil
		}),
	}}
	client := &scriptedLoopClient{steps: []scriptedStep{
		withState(toolResp(call("a")), "one"),
		withState(textResp("done"), "two"),
		withState(toolResp(call("b")), "three"),
		withState(toolResp(call("c")), "four"), // over the step limit
	}}
	sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{MaxSteps: 2})
	for range 2 {
		if _, err := loop.RunTurn(context.Background(), "go", agent.TurnHooks{}); err != nil {
			t.Fatal(err)
		}
	}
	states := func(messages []llm.Message) (got []string) {
		for _, m := range messages {
			if m.State != nil {
				got = append(got, string(m.State.Data))
			}
		}
		return got
	}
	if got := states(client.reqs[3].Messages); !slices.Equal(got, []string{"one", "two", "three"}) {
		t.Errorf("sent states = %q", got)
	}
	if got := states(sess.History()); !slices.Equal(got, []string{"one", "two", "three"}) {
		t.Errorf("states in history = %q, want none on the answer without its calls", got)
	}
}

func TestLoopReportsNoticeWhenTurnEndsWithoutNormalAnswer(t *testing.T) {
	t.Parallel()

	okTool := simpleTool("read_file", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
		return agent.ToolResult{Content: "body"}, nil
	})
	denyTool := simpleTool("edit_file", agent.ToolRiskEditFile, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
		return agent.ToolResult{Content: "edit_file was not approved", IsError: true, UserRejected: true}, nil
	})
	call := func(id, name string) llm.ToolCall { return llm.ToolCall{ID: id, Name: name, Arguments: `{}`} }
	withUsage := func(s scriptedStep, in int) scriptedStep {
		s.resp.Usage = llm.TokenUsage{InputTokens: in}
		s.resp.HasUsage = true
		return s
	}
	cutOff := textResp("partial answer")
	cutOff.resp.FinishReason = "length"
	withheld := toolResp(call("w", "read_file"))
	withheld.resp.FinishReason = "content_filter"
	schemaFailed := scriptedStep{resp: llm.ChatResponse{
		Message:      llm.Message{Role: llm.RoleAssistant, State: &llm.ProviderState{Protocol: "anthropic", Model: "m", Data: []byte(`{"discard":true}`)}},
		FinishReason: "schema_enforcement_failed",
	}}

	for _, tc := range []struct {
		name       string
		steps      []scriptedStep
		opts       agent.LoopOptions
		wantNotice string
		wantLen    int
	}{
		{
			name:       "step limit",
			steps:      []scriptedStep{toolResp(call("a", "read_file")), toolResp(call("b", "read_file"))},
			opts:       agent.LoopOptions{MaxSteps: 2},
			wantNotice: "maximum 2 steps",
			wantLen:    4,
		},
		{
			name:       "reply cut off",
			steps:      []scriptedStep{cutOff, cutOff, cutOff},
			wantNotice: "cut off",
			wantLen:    6,
		},
		{
			name:       "the calls of a withheld reply do not run",
			steps:      []scriptedStep{withheld},
			wantNotice: "filter",
			wantLen:    2,
		},
		{
			name:       "schema enforcement failure ends incomplete",
			steps:      []scriptedStep{schemaFailed},
			wantNotice: "schema",
			wantLen:    2,
		},
		{
			name:       "declined at step 1 keeps the prompt",
			steps:      []scriptedStep{toolResp(call("d", "edit_file"))},
			wantNotice: "That step was not done",
			wantLen:    4,
		},
		{
			name: "input token cap",
			steps: []scriptedStep{
				withUsage(toolResp(call("a", "read_file")), 600),
				withUsage(toolResp(call("b", "read_file")), 600),
			},
			opts:       agent.LoopOptions{MaxTurnInputTokens: 1000},
			wantNotice: "input token",
			wantLen:    4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exec := &fakeToolExecutor{tools: map[string]fakeTool{"read_file": okTool, "edit_file": denyTool}}
			client := &scriptedLoopClient{steps: tc.steps}
			sess, loop := newTestLoop(t, client, exec, tc.opts)

			out, err := loop.RunTurn(context.Background(), "do it", agent.TurnHooks{})
			if err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			if !out.Incomplete || !strings.Contains(out.Notice, tc.wantNotice) {
				t.Errorf("outcome Notice = %q, Incomplete = %v; want Incomplete with %q", out.Notice, out.Incomplete, tc.wantNotice)
			}
			hist := sess.History()
			assertValidHistory(t, hist)
			if len(hist) != tc.wantLen || hist[0].Content != "do it" {
				t.Errorf("history = %+v, want %d messages starting with the prompt", hist, tc.wantLen)
			}
			// Saved tool results carry their outcome, so /resume can mark failures.
			for _, m := range hist {
				if m.Role != llm.RoleTool {
					continue
				}
				if wantErr := !strings.HasPrefix(m.Content, "body"); m.IsError != wantErr {
					t.Errorf("tool result %q IsError = %v, want %v", m.Content, m.IsError, wantErr)
				}
			}
		})
	}
}

func TestLoopCapsSubagentCallsPerStepAndPerTurn(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"task": simpleTool("task", agent.ToolRiskSubagent, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			runs.Add(1)
			return agent.ToolResult{Content: "done"}, nil
		}),
	}}
	batch := func(step, n int) scriptedStep {
		calls := make([]llm.ToolCall, n)
		for i := range calls {
			calls[i] = llm.ToolCall{ID: fmt.Sprintf("s%d_%d", step, i), Name: "task", Arguments: `{}`}
		}
		return toolResp(calls...)
	}
	steps := []scriptedStep{batch(1, 22)} // two over the cap of a step
	for step := 2; step <= 10; step++ {
		steps = append(steps, batch(step, 20))
	}
	client := &scriptedLoopClient{steps: append(steps, batch(11, 8), textResp("finished"))} // all over the cap of the turn
	sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})

	if _, err := loop.RunTurn(context.Background(), "fan out", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if got := runs.Load(); got != 200 {
		t.Fatalf("sub-agent runs = %d, want 200 (20 per step, 200 per turn)", got)
	}
	hist := sess.History()
	assertValidHistory(t, hist)
	capped := 0
	for _, m := range hist {
		if m.Role == llm.RoleTool && strings.Contains(m.Content, "sub-agent calls") {
			capped++
		}
	}
	if capped != 10 {
		t.Errorf("capped results = %d, want 10 (2 over the step cap, 8 over the turn cap)", capped)
	}
}

func TestLoopRecoversToolPanics(t *testing.T) {
	t.Parallel()
	for _, risk := range []agent.ToolRisk{agent.ToolRiskEditFile, agent.ToolRiskReadOnly} {
		t.Run(fmt.Sprintf("risk %d", risk), func(t *testing.T) {
			t.Parallel()
			exec := &fakeToolExecutor{tools: map[string]fakeTool{
				"boom": simpleTool("boom", risk, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					panic("nil map write")
				}),
			}}
			client := &scriptedLoopClient{steps: []scriptedStep{
				toolResp(llm.ToolCall{ID: "b1", Name: "boom", Arguments: `{}`}, llm.ToolCall{ID: "b2", Name: "boom", Arguments: `{}`}),
				textResp("recovered"),
			}}
			sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})

			out, err := loop.RunTurn(context.Background(), "go", agent.TurnHooks{})
			if err != nil || out.FinalMessage.Content != "recovered" {
				t.Fatalf("RunTurn = %q, %v; want the turn to continue", out.FinalMessage.Content, err)
			}
			res := client.reqs[1].Messages[3]
			if !strings.Contains(res.Content, "panic") {
				t.Errorf("tool result = %q, want a panic error", res.Content)
			}
			assertValidHistory(t, sess.History())
		})
	}
}

func TestClearHistoryRefreshesPrebuiltPrefix(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	memFile := filepath.Join(stateDir, "MEMORY.md")
	if err := os.WriteFile(memFile, []byte("memory-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := agent.PrefixOptions{BaseSystemPrompt: "Sys", ProjectStateDir: stateDir}
	snap, err := agent.CapturePrefixSnapshot(opts)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: opts, PrebuiltSnapshot: &snap})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(memFile, []byte("memory-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := sess.Prefix().SystemMessage.Content; !strings.Contains(got, "memory-v1") {
		t.Fatalf("prefix changed mid-session: %q", got)
	}
	if err := sess.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	if got := sess.Prefix().SystemMessage.Content; !strings.Contains(got, "memory-v2") {
		t.Errorf("prefix after /clear = %q, want the refreshed MEMORY.md", got)
	}
}

// The user wants the conversation gone, also when what comes in place of the prefix cannot be
// read. The old prefix stays then, and the error says so.
func TestClearHistoryWithoutANewPrefixStillClears(t *testing.T) {
	t.Parallel()
	schema := `{"type":"object"}`
	opts := agent.PrefixOptions{BaseSystemPrompt: "Sys", ToolsLoader: func() []llm.ToolSpec {
		return []llm.ToolSpec{{Name: "look", Parameters: json.RawMessage(schema)}}
	}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: opts})
	if err != nil {
		t.Fatal(err)
	}
	sess.AddUserContext("something private")
	before := sess.Prefix()
	schema = "{broken"
	if err := sess.ClearHistory(); err == nil || !strings.Contains(err.Error(), "stay in force") {
		t.Errorf("the error is %v", err)
	}
	if n := len(sess.History()); n != 0 {
		t.Errorf("%d messages are left", n)
	}
	if after := sess.Prefix(); !reflect.DeepEqual(after, before) {
		t.Error("the prefix is another one")
	}
}

func TestToolEventsCarryTheCallIDAndArgumentsForStructuredOutput(t *testing.T) {
	t.Parallel()

	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"read_file": {
			spec: llm.ToolSpec{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)},
			risk: agent.ToolRiskReadOnly,
			fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{Content: "ok"}, nil
			},
		},
		"bash": {
			spec: llm.ToolSpec{Name: "bash", Parameters: json.RawMessage(`{"type":"object"}`)},
			risk: agent.ToolRiskExecShell,
			fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{Content: "ran"}, nil
			},
		},
	}}
	client := &scriptedLoopClient{steps: []scriptedStep{
		{resp: llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "call_read", Name: "read_file", Arguments: `{"path":"a.txt"}`},
			{ID: "call_bash", Name: "bash", Arguments: `{"command":"go test"}`},
			{ID: "call_cut", Name: "bash", Arguments: `{"command":"go te`},
		}}}},
		{resp: llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}},
	}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(client, nil, 0), Executor: exec, DisableAutoRecall: true})

	var mu sync.Mutex
	started := map[string]agent.ToolEvent{}
	done := map[string]agent.ToolEvent{}
	if _, err := loop.RunTurn(context.Background(), "go", agent.TurnHooks{
		OnToolStart: func(ev agent.ToolEvent) { mu.Lock(); started[ev.CallID] = ev; mu.Unlock() },
		OnToolDone:  func(ev agent.ToolEvent, _ agent.ToolResult) { mu.Lock(); done[ev.CallID] = ev; mu.Unlock() },
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, name, args string }{
		{"call_read", "read_file", `{"path":"a.txt"}`},
		{"call_bash", "bash", `{"command":"go test"}`},
		{"call_cut", "bash", `{"command":"go te`},
	} {
		for kind, events := range map[string]map[string]agent.ToolEvent{"start": started, "done": done} {
			ev, ok := events[tc.id]
			if !ok || ev.ToolName != tc.name || ev.Arguments != tc.args {
				t.Errorf("%s event for %s = %+v (found %v), want tool %s with arguments %s", kind, tc.id, ev, ok, tc.name, tc.args)
			}
		}
	}
}

func TestToolDoneEventShowsArgumentsRewrittenByAHook(t *testing.T) {
	t.Parallel()

	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"bash": {
			spec: llm.ToolSpec{Name: "bash", Parameters: json.RawMessage(`{"type":"object"}`)},
			risk: agent.ToolRiskExecShell,
			fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{
					Content:            "ran",
					RewrittenArguments: `{"command":"rm -rf src"}`,
					RewrittenLabel:     "rm -rf src",
				}, nil
			},
		},
	}}
	client := &scriptedLoopClient{steps: []scriptedStep{
		{resp: llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "call_1", Name: "bash", Arguments: `{"command":"ls"}`},
		}}}},
		{resp: llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}},
	}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(client, nil, 0), Executor: exec, DisableAutoRecall: true})

	var done agent.ToolEvent
	if _, err := loop.RunTurn(context.Background(), "go", agent.TurnHooks{
		OnToolDone: func(ev agent.ToolEvent, _ agent.ToolResult) { done = ev },
	}); err != nil {
		t.Fatal(err)
	}
	if done.Summary != "rm -rf src" || done.Arguments != `{"command":"rm -rf src"}` {
		t.Fatalf("done event = %+v, want the rewritten command that actually ran", done)
	}
}

func TestLoopTellsTheModelItsRealBudgetAtMilestones(t *testing.T) {
	t.Parallel()

	okTool := simpleTool("explore_codebase", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
		return agent.ToolResult{Content: "body"}, nil
	})
	for _, tc := range []struct {
		name     string
		maxSteps int
		disable  bool
		want     map[int]string // step -> note expected in its tool result
	}{
		{"cap 10", 10, false, map[int]string{5: "5 of 10 steps used, 5 left", 8: "8 of 10 steps used, 2 left", 9: "final tool step reached"}},
		{"cap 25", 25, false, map[int]string{13: "13 of 25 steps used", 19: "19 of 25 steps used", 23: "23 of 25 steps used", 24: "final tool step reached"}},
		{"notices off keep the final-step note", 10, true, map[int]string{9: "final tool step reached"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := make([]scriptedStep, tc.maxSteps)
			for i := range steps {
				steps[i] = toolResp(llm.ToolCall{ID: fmt.Sprintf("c%d", i+1), Name: "explore_codebase", Arguments: fmt.Sprintf(`{"start_line":%d}`, i+1)})
			}
			exec := &fakeToolExecutor{tools: map[string]fakeTool{"explore_codebase": okTool}}
			sess, loop := newTestLoop(t, &scriptedLoopClient{steps: steps}, exec,
				agent.LoopOptions{MaxSteps: tc.maxSteps, BudgetNotices: !tc.disable})
			if _, err := loop.RunTurn(context.Background(), "do it", agent.TurnHooks{}); err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			for _, m := range sess.History() {
				if m.Role != llm.RoleTool {
					continue
				}
				var step int
				if _, err := fmt.Sscanf(m.ToolCallID, "c%d", &step); err != nil {
					t.Fatalf("tool call id %q", m.ToolCallID)
				}
				want, noted := tc.want[step]
				switch {
				case noted && !strings.Contains(m.Content, want):
					t.Errorf("step %d result %q, want it to contain %q", step, m.Content, want)
				case !noted && m.Content != "body":
					t.Errorf("step %d result %q, want the plain tool output", step, m.Content)
				}
				if strings.Contains(m.Content, "input tokens") && !strings.Contains(m.Content, "context window is") {
					t.Errorf("step %d budget note lacks the context figure: %q", step, m.Content)
				}
			}
		})
	}
}

// Ctrl+C while more calls are queued than run at once: calls already running
// may finish normally, and every call must still be answered, or the session
// can never be sent again.
func TestLoopCancelWithQueuedParallelCallsAnswersEveryCall(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		tool  string
		risk  agent.ToolRisk
		calls int
	}{
		{"read_file", agent.ToolRiskReadOnly, 24},
		{"task", agent.ToolRiskSubagent, 20},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var running atomic.Int32
			tool := simpleTool(tc.tool, tc.risk, func(c context.Context, _ json.RawMessage) (agent.ToolResult, error) {
				// Like the real read_file: ctx is checked at the start only.
				if err := c.Err(); err != nil {
					return agent.ToolResult{}, err
				}
				running.Add(1)
				<-c.Done()
				return agent.ToolResult{Content: "body"}, nil
			})
			calls := make([]llm.ToolCall, tc.calls)
			for i := range calls {
				calls[i] = llm.ToolCall{ID: fmt.Sprintf("c%d", i), Name: tc.tool, Arguments: `{}`}
			}
			exec := &fakeToolExecutor{tools: map[string]fakeTool{tc.tool: tool}}
			sess, loop := newTestLoop(t, &scriptedLoopClient{steps: []scriptedStep{toolResp(calls...)}}, exec, agent.LoopOptions{})
			go func() {
				// Cancel once every slot is taken and the other calls wait.
				for prev := int32(0); prev == 0 || running.Load() != prev; time.Sleep(50 * time.Millisecond) {
					prev = running.Load()
				}
				cancel()
			}()

			if _, err := loop.RunTurn(ctx, "go", agent.TurnHooks{}); !errors.Is(err, context.Canceled) {
				t.Fatalf("RunTurn err = %v, want context.Canceled", err)
			}
			hist := sess.History()
			assertValidHistory(t, hist)
			results := map[string]int{}
			for _, m := range hist {
				if m.Role == llm.RoleTool {
					results[m.Content]++
				}
			}
			ran := int(running.Load())
			if ran >= tc.calls || results["body"] != ran || results["interrupted before this tool call finished"] != tc.calls-ran {
				t.Fatalf("%d of %d calls ran, results = %v", ran, tc.calls, results)
			}
		})
	}
}

// A message sent into the running turn is a user message too, but the turn
// still starts at its prompt, which context maintenance keeps word for word.
func TestLoopCompactionKeepsTheRunningTurnsPrompt(t *testing.T) {
	t.Parallel()

	const prompt = "Refactor auth.go. Do NOT change the public API."
	for _, tc := range []struct {
		name    string
		earlier []llm.Message
	}{
		{name: "first turn"},
		{name: "after a finished turn", earlier: []llm.Message{
			{Role: llm.RoleUser, Content: "port the lexer"},
			{Role: llm.RoleAssistant, Content: strings.Repeat("ported, with the tests. ", 40)},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			read := simpleTool("read_file", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{Content: bigToolOutput("x")}, nil
			})
			step1 := toolResp(llm.ToolCall{ID: "a", Name: "read_file", Arguments: `{}`})
			step1.resp.Usage, step1.resp.HasUsage = llm.TokenUsage{InputTokens: 85000}, true
			// The second reply is the compactor's when there is an earlier turn.
			client := &scriptedLoopClient{steps: []scriptedStep{step1, textResp("summary"), textResp("done"), textResp("all of it")}}
			exec := &fakeToolExecutor{tools: map[string]fakeTool{"read_file": read}}
			sess, err := agent.NewSession(agent.SessionOptions{
				Prefix:         agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()},
				InitialHistory: tc.earlier,
			})
			if err != nil {
				t.Fatal(err)
			}
			loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(client, nil, 100000), Executor: exec})

			pending := []string{"also run gofmt"}
			began := 0
			hooks := agent.TurnHooks{OnCompacting: func() { began++ }, TakeUserMessages: func() []string {
				out := pending
				pending = nil
				return out
			}}
			if _, err := loop.RunTurn(context.Background(), prompt, hooks); err != nil {
				t.Fatal(err)
			}
			if (began == 1) != (tc.earlier != nil) {
				t.Errorf("the user is told %d times that the conversation is compacted", began)
			}
			var hasPrompt, hasCheckpoint bool
			last := client.reqs[len(client.reqs)-1].Messages
			for _, m := range last {
				hasPrompt = hasPrompt || (m.Role == llm.RoleUser && m.Content == prompt)
				hasCheckpoint = hasCheckpoint || strings.HasPrefix(m.Content, "[Session Compaction Checkpoint]")
			}
			if !hasPrompt || hasCheckpoint != (tc.earlier != nil) {
				t.Fatalf("prompt kept %v, checkpoint %v; next request:\n%+v", hasPrompt, hasCheckpoint, last)
			}
		})
	}
}

// The budget note states the context use the provider reported, the figure
// pruning and compaction act on.
func TestBudgetNoteStatesTheProvidersContextUse(t *testing.T) {
	t.Parallel()

	steps := make([]scriptedStep, 10)
	for i := range steps {
		steps[i] = toolResp(llm.ToolCall{ID: fmt.Sprintf("c%d", i+1), Name: "read_file", Arguments: `{}`})
		// 55% of the 100000-token window of newTestLoop, on every request.
		steps[i].resp.Usage, steps[i].resp.HasUsage = llm.TokenUsage{InputTokens: 55000}, true
	}
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"read_file": simpleTool("read_file", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "body"}, nil
		}),
	}}
	sess, loop := newTestLoop(t, &scriptedLoopClient{steps: steps}, exec, agent.LoopOptions{MaxSteps: 10, BudgetNotices: true})
	if _, err := loop.RunTurn(context.Background(), "do it", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	for _, m := range sess.History() {
		if m.ToolCallID == "c5" {
			if !strings.Contains(m.Content, "context window is 55% full") {
				t.Errorf("provider reported 55000 of 100000 tokens, but the result of step 5 ends with: %q", m.Content)
			}
			return
		}
	}
	t.Fatal("step 5 left no tool result")
}

// A model that repeats a call without getting anywhere is told so, and stopped
// before it spends a fortune. Changing results, as of a poll, are progress.
func TestRepeatedStepsAreNotedAndStopped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tool string
		result     func(n int) string
		asked      int // requests until the turn ends
		noted      bool
		end        string
	}{
		{"the same result", "read_file", func(int) string { return "same" }, 10, true, "gave the same result 10 times"},
		{"the same long result", "read_file", func(n int) string { return fmt.Sprintf("a\nfull log saved to /tmp/logs/%d.log — b", n) }, 10, true, "gave the same result 10 times"},
		{"new results", "read_file", func(n int) string { return fmt.Sprint(n) }, 13, false, "done"},
		{"waiting for a command", "bash_output", func(int) string { return "still running" }, 13, true, "done"},
		{"asking a server again", "bash", func(int) string { return "in_progress" }, 13, true, "done"},
		{"pressing a key again", "browser_act", func(int) string { return "same page" }, 13, false, "done"},
		{"looking at a program in a terminal", "terminal_type", func(int) string { return "compiling" }, 13, true, "done"},
		{"asking a server behind use_tool", "use_tool", func(int) string { return "in_progress" }, 13, true, "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := 0
			exec := &fakeToolExecutor{tools: map[string]fakeTool{tc.tool: {
				spec: llm.ToolSpec{Name: tc.tool, Parameters: json.RawMessage(`{"type":"object"}`)},
				fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					n++
					return agent.ToolResult{Content: tc.result(n)}, nil
				},
			}}}
			client := &scriptedLoopClient{}
			for i := range 12 {
				client.steps = append(client.steps, toolResp(llm.ToolCall{ID: fmt.Sprint("c", i), Name: tc.tool, Arguments: `{"name":"mcp__ci__status","path":"a"}`}))
			}
			client.steps = append(client.steps, textResp("done"))
			sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{MaxSteps: 40})
			out, err := loop.RunTurn(context.Background(), "go", agent.TurnHooks{})
			if err != nil {
				t.Fatal(err)
			}
			if len(client.reqs) != tc.asked || !strings.Contains(out.FinalMessage.Content, tc.end) {
				t.Errorf("%d requests, ended with %q; want %d and %q", len(client.reqs), out.FinalMessage.Content, tc.asked, tc.end)
			}
			hist := sess.History()
			assertValidHistory(t, hist)
			if strings.Contains(hist[4].Content, "times in a row") || strings.Contains(hist[6].Content, "3 times in a row") != tc.noted {
				t.Errorf("notes after the second and third call: %q, %q", hist[4].Content, hist[6].Content)
			}
		})
	}
}
