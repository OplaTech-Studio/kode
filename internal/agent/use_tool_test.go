package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// deferringExecutor is a fakeToolExecutor that leaves some tools out of Specs.
type deferringExecutor struct {
	*fakeToolExecutor
	deferred []string
}

func (e deferringExecutor) Specs() []llm.ToolSpec {
	return slices.DeleteFunc(e.fakeToolExecutor.Specs(), func(s llm.ToolSpec) bool { return slices.Contains(e.deferred, s.Name) })
}

func (e deferringExecutor) DeferredSpecs() []llm.ToolSpec {
	return slices.DeleteFunc(e.fakeToolExecutor.Specs(), func(s llm.ToolSpec) bool { return !slices.Contains(e.deferred, s.Name) })
}

// recordingTool answers with its name and notes the arguments it got.
func recordingTool(name string, risk agent.ToolRisk, got *[]string) fakeTool {
	return simpleTool(name, risk, func(_ context.Context, args json.RawMessage) (agent.ToolResult, error) {
		*got = append(*got, name+string(args))
		return agent.ToolResult{Content: "ran " + name}, nil
	})
}

// A use_tool call runs as the call it wraps: the target gets the arguments,
// progress names it, and history keeps what the model sent, under its ID.
func TestUseToolRunsAsTheWrappedCall(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, args string
		ran        string // the one call a tool sees
		shown      string // the tool progress lines name
	}{
		{"object arguments", `{"name":"far","arguments":{"a":1}}`, `far{"a":1}`, "far"},
		{"arguments written as a string", `{"name":"far","arguments":"{\"a\":1}"}`, `far{"a":1}`, "far"},
		{"no arguments", `{"name":"far"}`, `far{}`, "far"},
		{"null arguments", `{"name":"far","arguments":null}`, `far{}`, "far"},
		{"empty string", `{"name":"far","arguments":""}`, `far{}`, "far"},
		{"arguments that are a list", `{"name":"far","arguments":[1]}`, `use_tool{"name":"far","arguments":[1]}`, "use_tool"},
		{"cut arguments", `{"name":"far","arguments":"{\"a\":"}`, `use_tool{"name":"far","arguments":"{\"a\":"}`, "use_tool"},
		{"no name", `{"arguments":{}}`, `use_tool{"arguments":{}}`, "use_tool"},
		{"a tool offered directly", `{"name":"near","arguments":{}}`, `use_tool{"name":"near","arguments":{}}`, "use_tool"},
		{"use_tool itself", `{"name":"use_tool","arguments":{"name":"far"}}`, `use_tool{"name":"use_tool","arguments":{"name":"far"}}`, "use_tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ran []string
			fake := &fakeToolExecutor{tools: map[string]fakeTool{
				"far":             recordingTool("far", agent.ToolRiskExecShell, &ran),
				"near":            recordingTool("near", agent.ToolRiskExecShell, &ran),
				agent.UseToolName: recordingTool(agent.UseToolName, agent.ToolRiskExecShell, &ran),
			}}
			exec := deferringExecutor{fake, []string{"far"}}
			client := &scriptedLoopClient{steps: []scriptedStep{
				{resp: llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: agent.UseToolName, Arguments: tc.args}}}}},
				{resp: llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}},
			}}
			sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()}})
			if err != nil {
				t.Fatal(err)
			}
			loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(client, nil, 100000), Executor: exec})
			var shown []string
			if _, err := loop.RunTurn(context.Background(), "go", agent.TurnHooks{
				OnToolStart: func(ev agent.ToolEvent) { shown = append(shown, ev.ToolName) },
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(ran, []string{tc.ran}) {
				t.Errorf("ran %q, want %q", ran, tc.ran)
			}
			if !slices.Equal(shown, []string{tc.shown}) {
				t.Errorf("progress names %q, want %q", shown, tc.shown)
			}
			hist := sess.History()
			if call := hist[1].ToolCalls[0]; call.Name != agent.UseToolName || call.Arguments != tc.args {
				t.Errorf("history has %+v instead of the call the model sent", call)
			}
			if hist[2].ToolCallID != "c1" {
				t.Errorf("the result answers %q, want c1", hist[2].ToolCallID)
			}
		})
	}
}

func checkOffered(t *testing.T, offered, want, not []string) {
	t.Helper()
	for _, name := range want {
		if !slices.Contains(offered, name) {
			t.Errorf("%s is not offered: %v", name, offered)
		}
	}
	for _, name := range not {
		if slices.Contains(offered, name) {
			t.Errorf("%s is offered: %v", name, offered)
		}
	}
}

// Wrapping a call in use_tool is no way around what a sub-agent may do, and
// each kind of sub-agent sees the deferred tools it can use.
func TestUseToolInSubagents(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		call          llm.ToolCall // starts the sub-agent
		wrapped       string       // what it calls through use_tool
		offered, not  []string
		ran           []string
		resultMention string
	}{
		{
			name: "an explorer has neither search nor deferred tools", call: llm.ToolCall{Name: "explore_codebase", Arguments: `{"query":"q"}`},
			wrapped: "far", offered: []string{"near"}, not: []string{"far", agent.ToolSearchName, agent.UseToolName},
			resultMention: "forbidden in read-only",
		},
		{
			name: "a task searches like its parent", call: llm.ToolCall{Name: "task", Arguments: `{"description":"d","prompt":"p"}`},
			wrapped: "far", offered: []string{"near", agent.ToolSearchName, agent.UseToolName}, not: []string{"far"},
			ran: []string{"far{}"},
		},
		{
			name: "a task cannot start a task", call: llm.ToolCall{Name: "task", Arguments: `{"description":"d","prompt":"p"}`},
			wrapped: "task", offered: []string{agent.UseToolName}, resultMention: "a sub-agent cannot start another",
		},
		{
			name: "an agent that names a deferred tool has it directly", call: llm.ToolCall{Name: "task", Arguments: `{"agent":"named","description":"d","prompt":"p"}`},
			wrapped: "other", offered: []string{"far"}, not: []string{"near", "other", agent.UseToolName},
			resultMention: "not permitted",
		},
		{
			name: "so has one in its own worktree", call: llm.ToolCall{Name: "task", Arguments: `{"agent":"named","description":"d","prompt":"p","worktree":true}`},
			wrapped: "other", offered: []string{"far"}, not: []string{"near", "other"}, resultMention: "not permitted",
		},
		{
			name: "an agent that names its tools has nothing to search", call: llm.ToolCall{Name: "task", Arguments: `{"agent":"searcher","description":"d","prompt":"p"}`},
			wrapped: "other", offered: []string{"near"}, not: []string{"far", agent.ToolSearchName, agent.UseToolName},
			resultMention: "not permitted",
		},
		{
			name: "a read-only agent", call: llm.ToolCall{Name: "task", Arguments: `{"agent":"reader","description":"d","prompt":"p"}`},
			wrapped: "far", offered: []string{"near"}, not: []string{"far", agent.ToolSearchName, agent.UseToolName},
			resultMention: "forbidden in read-only",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ran []string
			fake := &fakeToolExecutor{tools: map[string]fakeTool{
				"far":                recordingTool("far", agent.ToolRiskExecShell, &ran),
				"other":              recordingTool("other", agent.ToolRiskExecShell, &ran),
				"near":               recordingTool("near", agent.ToolRiskReadOnly, &ran),
				agent.ToolSearchName: recordingTool(agent.ToolSearchName, agent.ToolRiskReadOnly, &ran),
				agent.UseToolName: simpleTool(agent.UseToolName, agent.ToolRiskExecShell, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					return agent.ToolResult{Content: "still wrapped"}, nil
				}),
			}}
			var offered []string
			var result string
			client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
				if last := req.Messages[len(req.Messages)-1]; last.Role == llm.RoleTool {
					result = last.Content
					return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}
				}
				for _, s := range req.Tools {
					offered = append(offered, s.Name)
				}
				args, _ := json.Marshal(map[string]any{"name": tc.wrapped, "arguments": map[string]any{}})
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: agent.UseToolName, Arguments: string(args)}}}}
			}}
			dir := t.TempDir()
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "auto"}, WorktreeRoot: dir})
			if err != nil {
				t.Fatal(err)
			}
			base := deferringExecutor{fake, []string{"far", "other"}}
			exec := agent.NewExecutorWithSubagents(base, agent.SubagentOptions{
				Router:           newFakeModelRouter(client, client, 128000),
				ParentAuthorizer: auth,
				WorktreeRoot:     dir,
				WorktreeFactory: func(context.Context, string, *agent.Authorizer, string) (agent.ToolExecutor, string, func([]string) error, error) {
					return agent.InWorktree(base, nil, agent.Keeper{}, ""), dir, nil, nil
				},
				CustomAgents: []agent.CustomAgent{
					{Name: "searcher", Description: "d", Body: "b", HasTools: true, Tools: []string{"near", agent.ToolSearchName, agent.UseToolName}},
					{Name: "named", Description: "d", Body: "b", HasTools: true, Tools: []string{"far"}},
					{Name: "reader", Description: "d", Body: "b", ReadOnly: true},
				},
			})
			if _, err := exec.Execute(context.Background(), tc.call.Name, json.RawMessage(tc.call.Arguments)); err != nil {
				t.Fatal(err)
			}
			checkOffered(t, offered, tc.offered, tc.not)
			if !slices.Equal(ran, tc.ran) {
				t.Errorf("ran %q, want %q", ran, tc.ran)
			}
			if !strings.Contains(result, tc.resultMention) {
				t.Errorf("the sub-agent was told %q, want %q", result, tc.resultMention)
			}
		})
	}
}

// The packs that are off by default change under agent files written before.
func TestCustomAgentSaysWhichToolsItLacks(t *testing.T) {
	t.Parallel()

	var offered []string
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		for _, s := range req.Tools {
			offered = append(offered, s.Name)
		}
		return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "looked"}}
	}}
	var ran []string
	exec := agent.NewExecutorWithSubagents(&fakeToolExecutor{tools: map[string]fakeTool{"near": recordingTool("near", agent.ToolRiskReadOnly, &ran)}}, agent.SubagentOptions{
		Router:       newFakeModelRouter(client, client, 128000),
		WorktreeRoot: t.TempDir(),
		Offers:       func(name string) bool { return name != "explore_codebase" },
		CustomAgents: []agent.CustomAgent{
			{Name: "none", Description: "d", Body: "b", HasTools: true, Tools: []string{"browser_open", "browser_type"}},
			{Name: "some", Description: "d", Body: "b", HasTools: true, Tools: []string{"browser_open", "near"}},
		},
	})
	footer := func(name string) string {
		return fmt.Sprintf("\n[%s changed no files with its file tools; resume %q to follow up]", name, name)
	}
	for _, tc := range []struct {
		args, content string
		isError       bool
		offered       string
	}{
		{`{"agent":"none","description":"d","prompt":"p"}`, "task: [this session does not offer browser_open, browser_type, which custom agent \"none\" names]\n", true, ""},
		{`{"agent":"some","description":"d","prompt":"p"}`, "[this session does not offer browser_open, which custom agent \"some\" names]\nlooked" + footer("some-2"), false, "near"},
		{`{"description":"d","prompt":"p"}`, "looked" + footer("task-3"), false, "near"}, // explore_codebase was taken away
	} {
		offered = nil
		res, err := exec.Execute(context.Background(), "task", json.RawMessage(tc.args))
		if err != nil || res.Content != tc.content || res.IsError != tc.isError || strings.Join(offered, " ") != tc.offered {
			t.Errorf("%s: %+v, %v with tools %v", tc.args, res, err, offered)
		}
	}
}
