package agent_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// placeProbe answers every call with what the agent that makes it may do in dir.
type placeProbe struct {
	agent.ToolExecutor
	dir string
}

func (p placeProbe) Execute(ctx context.Context, _ string, _ json.RawMessage) (agent.ToolResult, error) {
	got := tools.AgentFromContext(ctx, nil, nil).Authorizer.EvaluateShell("cd " + p.dir + " && cat " + filepath.Join(p.dir, "a.go"))
	return agent.ToolResult{Content: "it is " + map[bool]string{true: "free", false: got.Reason}[got.Decision == agent.DecisionAllow]}, nil
}

// An agent is told the full path of its worktree, and uses it.
func TestAnAgentMayUseTheFullPathOfItsWorktree(t *testing.T) {
	t.Parallel()
	_, auth, reg := setupRealWorkspaceTools(t, "auto", nil, nil)
	worktree := t.TempDir()
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		last := req.Messages[len(req.Messages)-1]
		call := llm.ToolCall{ID: "look", Name: "read_file", Arguments: `{"path":"a.go"}`}
		switch {
		case last.Role == llm.RoleTool && (len(req.Messages) > 4 || strings.Contains(req.Messages[1].Content, "send")):
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: last.Content}}
		case last.Content == "send somebody":
			call = llm.ToolCall{ID: "send", Name: "task", Arguments: `{"description":"look","prompt":"look around","worktree":true}`}
		}
		return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}}
	}}
	router := newFakeModelRouter(client, client, 128000)
	base := tools.AsAgentExecutor(reg)
	exec := agent.NewExecutorWithSubagents(base, agent.SubagentOptions{
		Router: router, ParentAuthorizer: auth, ScopeBinder: tools.BindSubagentScope,
		WorktreeFactory: func(context.Context, string, *agent.Authorizer, string) (agent.ToolExecutor, string, func([]string) error, error) {
			return placeProbe{base, worktree}, worktree, nil, nil
		},
	})

	var known []int // the messages at each step, for one that may be killed
	member, err := exec.OpenMember(t.Context(), agent.MemberSpec{
		Name: "worker", Def: agent.CustomAgent{Name: "worker", Body: "You work.", MaxSteps: 4}, Worktree: true,
		OnStep: func(m *agent.Member) { known = append(known, len(m.History())) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close(false, "")
	out, err := member.Run(t.Context(), "look around", func() []string { return nil })
	if err != nil || !strings.Contains(out.FinalMessage.Content, "it is free") || !strings.Contains(out.FinalMessage.Content, "2 of 4 steps used") {
		t.Errorf("a member of a team, which has to know what it has left: %q, %v", out.FinalMessage.Content, err)
	}
	if !slices.Equal(known, []int{1, 3, 5}) { // the prompt, then its call and the result too
		t.Errorf("before its requests it had %v messages", known)
	}

	session, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	out, err = agent.NewLoop(agent.LoopOptions{Session: session, Router: router, Executor: exec}).RunTurn(t.Context(), "send somebody", agent.TurnHooks{})
	if err != nil || !strings.Contains(out.FinalMessage.Content, "it is free") {
		t.Errorf("a task: %q, %v", out.FinalMessage.Content, err)
	}
}
