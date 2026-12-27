package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A call that was shown to begin is shown to end, also when the user stops it.
func TestAStoppedCallIsReportedAsDone(t *testing.T) {
	t.Parallel()
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"bash": simpleTool("bash", agent.ToolRiskExecShell, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{}, ui.ErrInputInterrupted
		}),
	}}
	client := &scriptedLoopClient{steps: []scriptedStep{toolResp(llm.ToolCall{ID: "a", Name: "bash", Arguments: `{}`})}}
	_, loop := newTestLoop(t, client, exec, agent.LoopOptions{DisableAutoRecall: true})
	started := 0
	var done []agent.ToolResult
	_, err := loop.RunTurn(t.Context(), "run it", agent.TurnHooks{
		OnToolStart: func(agent.ToolEvent) { started++ },
		OnToolDone:  func(_ agent.ToolEvent, res agent.ToolResult) { done = append(done, res) },
	})
	if !errors.Is(err, ui.ErrInputInterrupted) || started != 1 || len(done) != 1 || !done[0].IsError || done[0].Summary != "stopped" {
		t.Errorf("%v: %d started, done %+v", err, started, done)
	}
}

// The provider counts the thoughts of an answer, but most do not get them back with
// the next request, which is not near the end of the window for them.
func TestThoughtsThatAreNotSentBackDoNotFillTheWindow(t *testing.T) {
	t.Parallel()
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"read_file": simpleTool("read_file", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: bigToolOutput("x")}, nil
		}),
	}}
	step := toolResp(llm.ToolCall{ID: "a", Name: "read_file", Arguments: `{}`})
	step.resp.Message.ReasoningContent = strings.Repeat("hmm ", 90_000)
	step.resp.Usage, step.resp.HasUsage = llm.TokenUsage{InputTokens: 1000, OutputTokens: 90_000}, true
	client := &scriptedLoopClient{steps: []scriptedStep{step, textResp("done")}}
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix:         agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()},
		InitialHistory: []llm.Message{{Role: llm.RoleUser, Content: "port the lexer"}, {Role: llm.RoleAssistant, Content: strings.Repeat("ported. ", 100)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(client, nil, 100_000), Executor: exec})
	var actions []agent.BudgetAction
	out, err := loop.RunTurn(t.Context(), "port the parser", agent.TurnHooks{OnBudgetAction: func(a agent.BudgetAction) { actions = append(actions, a) }})
	if err != nil || out.FinalMessage.Content != "done" || len(actions) != 0 {
		t.Errorf("%q, %v, %+v; want no summary of a conversation of 2%% of the window", out.FinalMessage.Content, err, actions)
	}
}

// cutClient says something and is then cut off, and answers the next request.
type cutClient struct {
	llm.Client
	sent []llm.ChatRequest
}

func (c *cutClient) StreamChat(_ context.Context, req llm.ChatRequest, say func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.sent = append(c.sent, req)
	if len(c.sent) > 1 {
		return textResp("the second is B").resp, nil
	}
	for _, part := range []string{"The first ", "is A."} {
		if err := say(llm.StreamEvent{TextDelta: part}); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return llm.ChatResponse{}, context.Canceled
}

// Stopped in the middle of an answer, the model still knows what it had said.
func TestWhatWasSaidBeforeAStopIsKept(t *testing.T) {
	t.Parallel()
	client := &cutClient{}
	sess, loop := newTestLoop(t, client, &fakeToolExecutor{}, agent.LoopOptions{DisableAutoRecall: true})
	shown := agent.TurnHooks{OnStreamDelta: func(llm.StreamEvent) error { return nil }}
	if _, err := loop.RunTurn(t.Context(), "name two", shown); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if hist := sess.History(); hist[len(hist)-1].Content != "The first is A.\n\n[interrupted]" {
		t.Errorf("the conversation ends with %q", hist[len(hist)-1].Content)
	}
	if _, err := loop.RunTurn(t.Context(), "and the second?", shown); err != nil {
		t.Fatal(err)
	}
	sent := client.sent[1].Messages
	if n := len(sent); sent[n-2].Role != llm.RoleAssistant || sent[n-2].Content != "The first is A." || !strings.Contains(sent[n-1].Content, "stopped before it finished") {
		t.Errorf("the model gets\n%s", roleTexts(sent))
	}
}
