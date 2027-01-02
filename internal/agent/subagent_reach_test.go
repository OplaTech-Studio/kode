package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// reachRig is a session whose sub-agents call the tool "work", which runs work
// with the executor, so that a test can act on a sub-agent while it runs.
func reachRig(t *testing.T, reply func(req llm.ChatRequest) string, work func(ctx context.Context, exec *agent.SubagentExecutor) error) (*agent.SubagentExecutor, *[]agent.SubagentEvent) {
	t.Helper()
	var exec *agent.SubagentExecutor
	events := &[]agent.SubagentEvent{}
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		if text := reply(req); text != "" {
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: text}}
		}
		return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "on it", ToolCalls: []llm.ToolCall{{ID: "w", Name: "work", Arguments: `{}`}}}}
	}}
	fake := &fakeToolExecutor{tools: map[string]fakeTool{
		"work": simpleTool("work", agent.ToolRiskReadOnly, func(ctx context.Context, _ json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "worked"}, work(ctx, exec)
		}),
	}}
	exec = agent.NewExecutorWithSubagents(fake, agent.SubagentOptions{
		Router: newFakeModelRouter(client, client, 128000), WorktreeRoot: t.TempDir(),
		Hooks: agent.TurnHooks{OnSubagent: func(ev agent.SubagentEvent) { *events = append(*events, ev) }},
	})
	return exec, events
}

func lastText(req llm.ChatRequest) string { return req.Messages[len(req.Messages)-1].Content }

const lookTask = `{"description":"d","prompt":"look around"}`

func mustContain(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("got %q, want %q in it", text, want)
		}
	}
}

// stopRig is a reachRig whose sub-agent is stopped by the user as it works,
// unless it is told to go on.
func stopRig(t *testing.T, name string) (*agent.SubagentExecutor, *[]agent.SubagentEvent) {
	return reachRig(t, func(req llm.ChatRequest) string {
		if strings.Contains(lastText(req), "go on") {
			return "went on"
		}
		return ""
	}, func(ctx context.Context, exec *agent.SubagentExecutor) error {
		if exec.StopSubagent("task-9") || !exec.StopSubagent(name) {
			t.Errorf("%s was not the one to stop", name)
		}
		<-ctx.Done()
		return ctx.Err()
	})
}

func TestTheUserStopsOneSubagentAndNotTheTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, tool, args string }{
		{"task-1", "task", lookTask},
		{"explore-1", "explore_codebase", `{"query":"q"}`},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			exec, events := stopRig(t, tc.name)
			res, err := exec.Execute(t.Context(), tc.tool, json.RawMessage(tc.args))
			if err != nil || !res.IsError || res.UserRejected {
				t.Fatalf("the turn does not go on: %+v, %v", res, err)
			}
			mustContain(t, res.Content, "The user stopped "+tc.name, "Do not start it again", "on it")
			if end := (*events)[len(*events)-1]; !end.StoppedByUser || end.Err != nil || end.Declined {
				t.Errorf("finished event = %+v", end)
			}
			if exec.StopSubagent(tc.name) || exec.TellSubagent(tc.name, "hi") {
				t.Error("an ended sub-agent can still be reached")
			}
		})
	}
}

func TestAStoppedTaskCanBeResumed(t *testing.T) {
	t.Parallel()
	exec, _ := stopRig(t, "task-1")
	if _, err := exec.Execute(t.Context(), "task", json.RawMessage(lookTask)); err != nil {
		t.Fatal(err)
	}
	res, err := exec.Execute(t.Context(), "task", json.RawMessage(`{"resume":"task-1","description":"d","prompt":"go on"}`))
	if err != nil || res.IsError || !strings.Contains(res.Content, "went on") {
		t.Errorf("got %+v, %v", res, err)
	}
}

// Ctrl+C ends the whole turn, also when the user stopped the sub-agent just
// before.
func TestStoppingTheTurnIsNotStoppingASubagent(t *testing.T) {
	t.Parallel()
	turn, interrupt := context.WithCancel(t.Context())
	exec, _ := reachRig(t, func(llm.ChatRequest) string { return "" }, func(ctx context.Context, exec *agent.SubagentExecutor) error {
		interrupt()
		exec.StopSubagent("task-1")
		<-ctx.Done()
		return ctx.Err()
	})
	res, err := exec.Execute(turn, "task", json.RawMessage(lookTask))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %+v, %v, want the turn to be canceled", res, err)
	}
	// Who goes on with the turn must not begin again with what the task has done.
	mustContain(t, res.Content, `resume "task-1" to follow up`)
}

// tellAt runs a task that the user sends texts to during its tool call or
// while it writes its answer, and returns the messages the task read after its
// instructions.
func tellAt(t *testing.T, during string, texts ...string) (res agent.ToolResult, read []string) {
	t.Helper()
	var exec *agent.SubagentExecutor
	tell := func(now string) {
		if now != during {
			return
		}
		during = ""
		for _, text := range texts {
			if !exec.TellSubagent("task-1", text) {
				t.Error("task-1 cannot be told anything")
			}
		}
	}
	exec, _ = reachRig(t, func(req llm.ChatRequest) string {
		if len(req.Messages) == 2 {
			return "" // its first step
		}
		read = nil
		for _, m := range req.Messages[2:] {
			if m.Role == llm.RoleUser && !ui.SaidByKode(m.Content) {
				read = append(read, m.Content)
			}
		}
		tell("answer")
		if len(read) == 0 {
			return "the report"
		}
		return "answer after " + strings.Join(read, " + ")
	}, func(context.Context, *agent.SubagentExecutor) error {
		tell("tool")
		return nil
	})
	res, err := exec.Execute(t.Context(), "task", json.RawMessage(lookTask))
	if err != nil || res.IsError {
		t.Fatalf("got %+v, %v", res, err)
	}
	return res, read
}

func TestTheUserTellsARunningSubagent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		during      string
		texts, want []string
	}{
		{"tool", []string{"only the tests", "and be brief"}, []string{"only the tests\n\nand be brief"}},
		{"answer", []string{"only the tests"}, []string{"only the tests"}}, // too late for this turn, so it has another
	} {
		t.Run(tc.during, func(t *testing.T) {
			t.Parallel()
			res, read := tellAt(t, tc.during, tc.texts...)
			if !slices.Equal(read, tc.want) {
				t.Errorf("the sub-agent read %q, want %q", read, tc.want)
			}
			mustContain(t, res.Content, "answer after only the tests", "the user told task-1: only the tests")
			if tc.during == "answer" {
				mustContain(t, res.Content, "the report") // what it was started for
			}
		})
	}
}

// What the user says on top must not cost the agent that waits for it the
// answer it asked for.
func TestAnAnswerOutlivesAFailedFollowUp(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"stop", "fail"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			var exec *agent.SubagentExecutor
			exec, _ = reachRig(t, func(req llm.ChatRequest) string {
				if len(req.Messages) == 2 {
					exec.TellSubagent("task-1", "and the rest")
					return "the report"
				}
				return ""
			}, func(ctx context.Context, exec *agent.SubagentExecutor) error {
				if how == "fail" {
					return errors.New("the provider is down")
				}
				exec.StopSubagent("task-1")
				<-ctx.Done()
				return ctx.Err()
			})
			res, err := exec.Execute(t.Context(), "task", json.RawMessage(lookTask))
			if err != nil || res.IsError {
				t.Fatalf("got %+v, %v", res, err)
			}
			mustContain(t, res.Content, "the report", "did not get to answer")
		})
	}
}
