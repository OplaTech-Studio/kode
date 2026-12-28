package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// After a cancelled or declined turn the model must see that the next message
// is a new request, and never kode's note as words of its own.
func TestLoopTellsTheModelThatTheTurnBeforeWasStopped(t *testing.T) {
	t.Parallel()
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"bash": simpleTool("bash", agent.ToolRiskExecShell, func(_ context.Context, args json.RawMessage) (agent.ToolResult, error) {
			if strings.Contains(string(args), "decline") {
				return agent.ToolResult{Content: "command was not approved", IsError: true, UserRejected: true}, nil
			}
			return agent.ToolResult{}, context.Canceled
		}),
	}}
	call := func(args string) scriptedStep {
		return toolResp(llm.ToolCall{ID: "c1", Name: "bash", Arguments: args})
	}
	client := &scriptedLoopClient{steps: []scriptedStep{
		call(`{"command":"grep zone"}`),
		{err: errors.New("gateway down")},
		{err: errors.New("gateway down")},
		call(`{"command":"decline"}`),
		textResp("an artifact"),
	}}
	sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})
	for _, prompt := range []string{"find the memory zone", "draw one", "draw two", "draw three", "draw four"} {
		_, _ = loop.RunTurn(context.Background(), prompt, agent.TurnHooks{})
	}

	hist := sess.History()
	assertValidHistory(t, hist)
	if n := strings.Count(roleTexts(hist), "[interrupted]"); n != 3 {
		t.Errorf("the session keeps %d interrupted notes for the user, want 3:\n%s", n, roleTexts(hist))
	}
	if len(client.reqs) != 5 {
		t.Fatalf("requests = %d, want 5", len(client.reqs))
	}
	for i, req := range client.reqs {
		sent := req.Messages
		if strings.Contains(roleTexts(sent), "[interrupted]") || strings.Contains(roleTexts(sent), "[stopped:") {
			t.Errorf("request %d shows the model kode's note:\n%s", i, roleTexts(sent))
		}
		for k := 1; k < len(sent); k++ {
			if sent[k].Role == llm.RoleUser && sent[k-1].Role == llm.RoleUser {
				t.Errorf("request %d has two user messages in a row at %d:\n%s", i, k, roleTexts(sent))
			}
		}
		last := sent[len(sent)-1].Content
		if told := strings.Contains(last, "stopped before it finished"); told != (i > 0) {
			t.Errorf("request %d ends with %q", i, last)
		}
		if i == 0 {
			continue
		}
		// Whatever went out before stays as it was, but for the last message,
		// which a turn without an answer leaves open.
		before := client.reqs[i-1].Messages
		for k := range before[:len(before)-1] {
			if a, b := roleTexts(before[k:k+1]), roleTexts(sent[k:k+1]); a != b {
				t.Errorf("request %d changed message %d from %q to %q", i, k, a, b)
			}
		}
	}
	if last := client.reqs[4].Messages; !strings.HasSuffix(last[len(last)-1].Content, "\n\ndraw four") {
		t.Errorf("the new request does not close the message: %q", last[len(last)-1].Content)
	}
}

// A session saved by an earlier version may hold the note as text the model
// repeated next to its calls.
func TestLoopBlanksANoteTheModelRepeated(t *testing.T) {
	t.Parallel()
	exec := &fakeToolExecutor{tools: map[string]fakeTool{}}
	client := &scriptedLoopClient{steps: []scriptedStep{textResp("ok")}}
	sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})
	sess.Restore(sess.Prefix(), []llm.Message{
		{Role: llm.RoleUser, Content: "one"},
		{Role: llm.RoleAssistant, Content: "[interrupted]\n", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "bash", Arguments: "{}"}}},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: "out"},
		{Role: llm.RoleAssistant, Content: "done"},
	})
	if _, err := loop.RunTurn(context.Background(), "two", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	sent := client.reqs[0].Messages
	if text := roleTexts(sent); strings.Contains(text, "[interrupted]") || strings.Contains(text, "stopped before") {
		t.Errorf("sent:\n%s", text)
	}
	if calls := sent[len(sent)-4].ToolCalls; len(calls) != 1 {
		t.Errorf("the calls next to the note are gone: %+v", sent)
	}
}

// A task may have run for hours when a reply comes to nothing, and nobody is there to
// say "go on".
func TestAReplyThatLedNowhereIsNotTheEndOfTheTurn(t *testing.T) {
	t.Parallel()
	reply := func(text, why string) scriptedStep {
		s := textResp(text)
		s.resp.FinishReason = why
		return s
	}
	work := toolResp(llm.ToolCall{ID: "a", Name: "read_file", Arguments: "{}"})
	for name, tc := range map[string]struct {
		steps  []scriptedStep
		answer string
		told   string // the model, with its second request
		notice string
	}{
		"empty":                    {[]scriptedStep{reply("", ""), work, reply("done", "")}, "done", "was empty]", ""},
		"cut off":                  {[]scriptedStep{reply("Half", "length"), reply(" and the rest", "")}, "Half and the rest", "cut off at the output token limit] Go on exactly", ""},
		"cut off while it thought": {[]scriptedStep{reply("", "length"), reply("done", "")}, "done", "before it said anything]", ""},
		"going round in circles":   {[]scriptedStep{reply(strings.Repeat("the the ", 200), llm.FinishRepeated), reply("done", "")}, "done", "repeated itself and was stopped]", ""},
		"empty again and again":    {[]scriptedStep{reply("", ""), reply("", ""), reply("", "")}, "[the reply was empty]", "was empty]", "the reply was empty"},
		"empty now and then":       {[]scriptedStep{reply("", ""), reply("", ""), work, reply("", ""), reply("", ""), reply("done", "")}, "done", "was empty]", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			exec := &fakeToolExecutor{tools: map[string]fakeTool{
				"read_file": simpleTool("read_file", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					return agent.ToolResult{Content: "body"}, nil
				}),
			}}
			client := &scriptedLoopClient{steps: tc.steps}
			sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})
			out, err := loop.RunTurn(t.Context(), "migrate it", agent.TurnHooks{})
			if err != nil || out.FinalMessage.Content != tc.answer || !strings.Contains(out.Notice, tc.notice) || out.Incomplete != (tc.notice != "") {
				t.Fatalf("turn = %+v, %v; want the answer %q", out, err, tc.answer)
			}
			sent := client.reqs[1].Messages
			if last := sent[len(sent)-1]; last.Role != llm.RoleUser || !strings.Contains(last.Content, tc.told) || len(sent[len(sent)-2].Content) > 600 {
				t.Errorf("the model was told\n%s", roleTexts(sent))
			}
			history := sess.History()
			assertValidHistory(t, history)
			for i := 1; i < len(history); i++ {
				if agent.OpensTurn(history, i) {
					t.Errorf("message %d counts as one of the user: %q", i, history[i].Content)
				}
			}
		})
	}
}

func roleTexts(messages []llm.Message) string {
	var sb strings.Builder
	for _, m := range messages {
		sb.WriteString(string(m.Role) + ": " + m.Content + "\n")
	}
	return sb.String()
}

// A model that goes on repeating itself ends the turn with a note; none of its calls
// runs, and the user is free to go on.
func TestLoopEndsTheTurnOfAModelThatRepeatsItself(t *testing.T) {
	t.Parallel()
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"bash": simpleTool("bash", agent.ToolRiskExecShell, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			t.Error("a call next to the loop ran")
			return agent.ToolResult{}, nil
		}),
	}}
	circling := scriptedStep{resp: llm.ChatResponse{FinishReason: llm.FinishRepeated, Message: llm.Message{
		Role: llm.RoleAssistant, Content: "I'll output.", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "bash", Arguments: "{}"}},
	}}}
	client := &scriptedLoopClient{steps: []scriptedStep{circling, circling, circling, textResp("ok")}}
	sess, loop := newTestLoop(t, client, exec, agent.LoopOptions{})
	out, err := loop.RunTurn(context.Background(), "save two facts", agent.TurnHooks{})
	if err != nil || !out.Incomplete || !strings.Contains(out.Notice, "kept repeating itself") {
		t.Fatalf("turn = %+v, %v, want an incomplete one that says why", out, err)
	}
	if _, err := loop.RunTurn(context.Background(), "go on", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	assertValidHistory(t, sess.History())
}
