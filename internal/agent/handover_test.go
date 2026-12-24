package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// probingLoop has a model that calls a tool calls times and then answers "done".
func probingLoop(t *testing.T, calls int) (*agent.Session, *agent.Loop, *[]llm.ChatRequest) {
	t.Helper()
	var reqs []llm.ChatRequest
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		reqs = append(reqs, req)
		results := 0
		for _, m := range req.Messages {
			if m.Role == llm.RoleTool {
				results++
			}
		}
		answer := llm.Message{Role: llm.RoleAssistant, Content: "done"}
		if results < calls {
			answer = llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: fmt.Sprint("c", results), Name: "probe", Arguments: fmt.Sprintf(`{"n":%d}`, results)}}}
		}
		return llm.ChatResponse{Message: answer}
	}}
	exec := &fakeToolExecutor{tools: map[string]fakeTool{"probe": {
		spec: llm.ToolSpec{Name: "probe", Parameters: json.RawMessage(`{"type":"object"}`)},
		risk: agent.ToolRiskReadOnly,
		fn: func(_ context.Context, args json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "probed " + string(args)}, nil
		},
	}}}
	sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{DisableAutoRecall: true})
	return sess, loop, &reqs
}

// A turn that ends between two steps goes on in another loop as if nothing had
// happened: the model gets the same messages, and none that says so.
func TestATurnGoesOnInAnotherLoop(t *testing.T) {
	t.Parallel()
	whole, loop, _ := probingLoop(t, 3)
	if _, err := loop.RunTurn(t.Context(), "look around", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	for stopAt := 1; stopAt <= 4; stopAt++ {
		t.Run(fmt.Sprint("before step ", stopAt), func(t *testing.T) {
			t.Parallel()
			first, loop, reqs := probingLoop(t, 3)
			var saved [][]llm.Message
			out, err := loop.RunTurn(t.Context(), "look around", agent.TurnHooks{BeforeStep: func() bool {
				saved = append(saved, first.History())
				return len(saved) == stopAt
			}})
			if err != nil || !out.HandedOver || out.Notice != "" || len(*reqs) != stopAt-1 {
				t.Fatalf("outcome %+v, err %v, %d requests", out, err, len(*reqs))
			}
			for i, hist := range saved {
				if len(hist) != 1+2*i || hist[0].Content != "look around" {
					t.Errorf("before step %d the history has the roles %v", i+1, roles(hist))
				}
			}

			second, loop, reqs := probingLoop(t, 3)
			second.Restore(second.Prefix(), saved[len(saved)-1])
			out, err = loop.RunTurn(t.Context(), "", agent.TurnHooks{})
			if err != nil || out.HandedOver || out.FinalMessage.Content != "done" || len(*reqs) != 5-stopAt {
				t.Errorf("outcome %+v, err %v, %d requests", out, err, len(*reqs))
			}
			same := func(a, b llm.Message) bool {
				return a.Role == b.Role && a.Content == b.Content && len(a.ToolCalls) == len(b.ToolCalls) && a.ToolCallID == b.ToolCallID
			}
			if got, want := second.History(), whole.History(); !slices.EqualFunc(got, want, same) {
				t.Errorf("history %v, want %v", got, want)
			}
		})
	}
}

// The process of a session can be told to end in the middle of a step. The step is
// done anew then, and nothing says that the turn was interrupted.
func TestATurnThatIsCutOffGoesOnAfterItsLastStep(t *testing.T) {
	t.Parallel()
	for _, goesOn := range []bool{true, false} {
		sess, loop, reqs := probingLoop(t, 3)
		ctx, cut := context.WithCancel(t.Context())
		defer cut()
		out, err := loop.RunTurn(ctx, "look around", agent.TurnHooks{
			OnToolStart: func(agent.ToolEvent) {
				if len(*reqs) == 2 {
					cut()
				}
			},
			GoesOn: func() bool { return goesOn },
		})
		last := sess.History()[len(sess.History())-1]
		if out.HandedOver != goesOn || (err == nil) != goesOn || sess.InTurn() != goesOn {
			t.Errorf("goes on %v: outcome %+v, err %v, the history ends with %+v", goesOn, out, err, last)
		}
		if goesOn && (last.Role != llm.RoleTool || !strings.Contains(last.Content, `{"n":0}`)) {
			t.Errorf("the history ends with %+v", last)
		}
	}
}

func TestOnlyAnOpenTurnCanGoOn(t *testing.T) {
	t.Parallel()
	sess, loop, reqs := probingLoop(t, 0)
	for _, hist := range [][]llm.Message{nil, {{Role: llm.RoleUser, Content: "a"}, {Role: llm.RoleAssistant, Content: "b"}}} {
		sess.Restore(sess.Prefix(), hist)
		if _, err := loop.RunTurn(t.Context(), "", agent.TurnHooks{}); err == nil || !strings.Contains(err.Error(), "no turn to go on with") {
			t.Errorf("with %d messages: %v", len(hist), err)
		}
		if got := sess.History(); len(got) != len(hist) || len(*reqs) != 0 {
			t.Errorf("the history has %d messages after %d requests", len(got), len(*reqs))
		}
	}
}

func TestTheStepCapCanBeChanged(t *testing.T) {
	t.Parallel()
	_, loop, reqs := probingLoop(t, 9)
	loop.SetMaxSteps(2)
	if out, err := loop.RunTurn(t.Context(), "go", agent.TurnHooks{}); err != nil || out.Notice != "[reached maximum 2 steps]" || len(*reqs) != 2 {
		t.Errorf("outcome %+v, err %v, %d requests", out, err, len(*reqs))
	}
}
