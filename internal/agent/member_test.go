package agent_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// writingClient answers with text after it has said how far a long call is.
type writingClient struct {
	llm.Client // only asked to stream

	resent bool
}

func (c *writingClient) StreamChat(ctx context.Context, _ llm.ChatRequest, say func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.resent = llm.RetryNoticeFromContext(ctx) != nil
	for _, n := range []int{10, 1020, 1030, 2000, 2050} {
		if err := say(llm.StreamEvent{ToolName: "write_file", ToolBytes: n}); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "written"}, HasUsage: true, Usage: llm.TokenUsage{InputTokens: 100}}, nil
}

// Nobody sees the text of a member while it comes, so an answer that breaks off is
// asked for again: the member failed for good instead. What it writes is told.
func TestAMemberTellsWhatItWritesAndMayAskAgain(t *testing.T) {
	t.Parallel()
	_, auth, reg := setupRealWorkspaceTools(t, "auto", nil, nil)
	client := &writingClient{}
	var mu sync.Mutex
	var written []int
	tokens := map[string]int{} // at the end of each piece of work
	exec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router: newFakeModelRouter(client, client, 128000), ParentAuthorizer: auth, ScopeBinder: tools.BindSubagentScope,
		Hooks: agent.TurnHooks{OnSubagent: func(ev agent.SubagentEvent) {
			mu.Lock()
			tokens[ev.Name] = ev.Tokens
			mu.Unlock()
			if ev.Kind == agent.SubagentWriting && ev.Name == "worker" && ev.Text == "write_file" {
				mu.Lock()
				defer mu.Unlock()
				written = append(written, ev.Written)
			}
		}},
	})
	member, err := exec.OpenMember(t.Context(), agent.MemberSpec{Name: "worker", Def: agent.CustomAgent{Name: "worker", Body: "You work.", MaxSteps: 4}})
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close(false, "")
	if _, err := member.Run(t.Context(), "write it", func() []string { return nil }); err != nil {
		t.Fatal(err)
	}
	if !client.resent {
		t.Error("an answer that breaks off ends the member")
	}
	if !slices.Equal(written, []int{1030, 2050}) {
		t.Errorf("told at %v bytes", written)
	}
	before := tokens["worker"]
	if _, err := member.Run(t.Context(), "and once more", func() []string { return nil }); err != nil {
		t.Fatal(err)
	}
	if before == 0 || tokens["worker"] <= before {
		t.Errorf("after a second piece of work it has used %d tokens, %d after the first", tokens["worker"], before)
	}
}
