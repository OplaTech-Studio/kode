package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// userMessageTurn runs one turn of a main agent whose model asks for one
// tool call per step, calls times, then answers. take is
// the turn's TakeUserMessages hook; the requests the model saw are returned.
func userMessageTurn(t *testing.T, calls int, take func() []string) ([]llm.ChatRequest, *agent.Session) {
	t.Helper()
	var mu sync.Mutex
	var reqs []llm.ChatRequest
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		done := 0
		for _, m := range req.Messages {
			if m.Role == llm.RoleTool {
				done++
			}
		}
		if done < calls {
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "c" + strings.Repeat("x", done), Name: "probe", Arguments: `{}`},
			}}}
		}
		return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}
	}}
	exec := &fakeToolExecutor{tools: map[string]fakeTool{"probe": {
		spec: llm.ToolSpec{Name: "probe", Parameters: json.RawMessage(`{"type":"object"}`)},
		risk: agent.ToolRiskReadOnly,
		fn: func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "probed"}, nil
		},
	}}}
	router := newFakeModelRouter(client, client, 128000)
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec, DisableAutoRecall: true})
	if _, err := loop.RunTurn(t.Context(), "start", agent.TurnHooks{TakeUserMessages: take}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	return reqs, sess
}

func roles(msgs []llm.Message) []llm.Role {
	out := make([]llm.Role, len(msgs))
	for i, m := range msgs {
		out[i] = m.Role
	}
	return out
}

func TestUserMessageSentDuringATurnJoinsItAfterTheToolResults(t *testing.T) {
	t.Parallel()

	pending := []string{"also fix the test", "  and the docs  "}
	takes := 0
	reqs, sess := userMessageTurn(t, 2, func() []string {
		takes++
		out := pending
		pending = nil
		return out
	})
	if len(reqs) != 4 || takes != 2 { // after the answer kode asks once whether anything is left
		t.Fatalf("requests = %d, takes = %d; want 4 requests and a take after each of the 2 tool steps", len(reqs), takes)
	}
	if slices.ContainsFunc(reqs[0].Messages, func(m llm.Message) bool { return strings.Contains(m.Content, "fix the test") }) {
		t.Fatal("the first request already carried the message sent during the turn")
	}
	// The second request: the step's call and its result, then the message.
	want := []llm.Role{llm.RoleSystem, llm.RoleUser, llm.RoleAssistant, llm.RoleTool, llm.RoleUser}
	if got := roles(reqs[1].Messages); !slices.Equal(got, want) {
		t.Fatalf("second request roles = %v, want %v", got, want)
	}
	if got := reqs[1].Messages[4].Content; got != "also fix the test\n\nand the docs" {
		t.Fatalf("delivered message = %q, want both, joined, in order", got)
	}
	// It is part of the session like any user message, so it is saved and
	// comes back with /resume.
	hist := sess.History()
	if got := roles(hist); !slices.Equal(got, []llm.Role{llm.RoleUser, llm.RoleAssistant, llm.RoleTool, llm.RoleUser, llm.RoleAssistant, llm.RoleTool, llm.RoleAssistant, llm.RoleUser, llm.RoleAssistant}) {
		t.Fatalf("history roles = %v", got)
	}
	if hist[3].Content != "also fix the test\n\nand the docs" {
		t.Fatalf("history keeps %q, want the delivered message", hist[3].Content)
	}
}

func TestUserMessageWaitsForTheNextTurnWhenTheTurnEndsFirst(t *testing.T) {
	t.Parallel()

	takes := 0
	reqs, sess := userMessageTurn(t, 0, func() []string { takes++; return []string{"late"} })
	if takes != 0 || len(reqs) != 1 {
		t.Fatalf("takes = %d, requests = %d; a turn without tool calls must not take the message", takes, len(reqs))
	}
	if slices.ContainsFunc(sess.History(), func(m llm.Message) bool { return m.Content == "late" }) {
		t.Fatal("a message the turn never reached was added to it")
	}
}

func TestSubagentsNeverReceiveAMessageSentDuringTheTurn(t *testing.T) {
	t.Parallel()

	_, auth, reg := setupRealWorkspaceTools(t, "default", nil, nil)
	var mu sync.Mutex
	var childSaw, mainSaw bool
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		mu.Lock()
		defer mu.Unlock()
		child := slices.ContainsFunc(req.Messages, func(m llm.Message) bool {
			return m.Role == llm.RoleUser && strings.HasPrefix(m.Content, "Task (")
		})
		has := slices.ContainsFunc(req.Messages, func(m llm.Message) bool { return strings.Contains(m.Content, "steer here") })
		last := req.Messages[len(req.Messages)-1]
		if child {
			childSaw = childSaw || has
			if last.Role == llm.RoleUser {
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "g1", Name: "glob", Arguments: `{"pattern":"*.go"}`},
				}}}
			}
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "child done"}}
		}
		mainSaw = mainSaw || has
		if last.Role == llm.RoleUser && last.Content == "go" {
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "t1", Name: "task", Arguments: `{"description":"look","prompt":"look"}`},
			}}}
		}
		return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "main done"}}
	}}
	router := newFakeModelRouter(client, client, 128000)
	exec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(reg), agent.SubagentOptions{
		Router: router, ParentAuthorizer: auth, ScopeBinder: tools.BindSubagentScope,
	})
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	sent := false
	take := func() []string {
		if sent {
			return nil
		}
		sent = true
		return []string{"steer here"}
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec, DisableAutoRecall: true})
	if _, err := loop.RunTurn(t.Context(), "go", agent.TurnHooks{TakeUserMessages: take}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if childSaw || !mainSaw {
		t.Fatalf("child saw the message: %v, main saw it: %v; want only the main agent", childSaw, mainSaw)
	}
}

// An answer to what the user says in the middle of the work does not end the work: nobody
// should have to say "go on" after a question.
func TestTheWorkGoesOnAfterAnAnswerInBetween(t *testing.T) {
	t.Parallel()
	const work, answer = "", "It is half done."
	long := slices.Repeat([]string{work}, 12)
	for name, tc := range map[string]struct {
		replies  []string // a tool call for work
		mail     bool     // another agent speaks after the first step, not the user
		openWork bool     // the task list has something open
		sentBack int      // after how many requests kode sends the model back, 0 for never
		final    string
	}{
		"a question while it works":              {replies: []string{work, answer, work, "All done."}, sentBack: 2, final: "All done."},
		"a question that takes a look":           {replies: []string{work, work, work, answer, work, "All done."}, sentBack: 4, final: "All done."},
		"nothing is left":                        {replies: []string{work, "The report.", "That was all."}, sentBack: 2, final: "The report.\n\nThat was all."},
		"the end of long work, long after it":    {replies: append(slices.Clone(long), "All done."), final: "All done."},
		"long after it, with work still open":    {replies: append(slices.Clone(long), answer, work, "All done."), openWork: true, sentBack: 13, final: "All done."},
		"what another agent says is no question": {replies: []string{work, "Noted."}, mail: true, final: "Noted."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			asked, sent := 0, 0
			client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
				if last := req.Messages[len(req.Messages)-1]; strings.HasPrefix(last.Content, ui.SentOnHeader+"answered what the user said") {
					sent = asked
				}
				asked++
				return replyOrWork(tc.replies, asked, tc.openWork)
			}}
			spoken := false
			say := func() (said []string) {
				if !spoken {
					said = []string{"how far are you?"}
				}
				spoken = true
				return said
			}
			hooks := agent.TurnHooks{TakeUserMessages: say}
			if tc.mail {
				hooks = agent.TurnHooks{TakeMail: say}
			}
			fine := func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{Content: "fine"}, nil
			}
			_, loop := newTestLoop(t, client, &fakeToolExecutor{tools: map[string]fakeTool{
				"probe": simpleTool("probe", agent.ToolRiskReadOnly, fine), "todo_write": simpleTool("todo_write", agent.ToolRiskReadOnly, fine),
			}}, agent.LoopOptions{DisableAutoRecall: true})
			out, err := loop.RunTurn(t.Context(), "fix everything", hooks)
			if err != nil || sent != tc.sentBack || asked != len(tc.replies) || out.FinalMessage.Content != tc.final {
				t.Errorf("sent back after request %d of %d, want %d of %d; it ends with %q, want %q (%v)", sent, asked, tc.sentBack, len(tc.replies), out.FinalMessage.Content, tc.final, err)
			}
		})
	}
}

// replyOrWork is reply n of replies, counted from 1, and a tool call where that is empty.
// With openWork the first one writes a task list that has something open.
func replyOrWork(replies []string, n int, openWork bool) llm.ChatResponse {
	msg := llm.Message{Role: llm.RoleAssistant, Content: "one more than there should be"}
	if n <= len(replies) {
		msg.Content = replies[n-1]
	}
	if msg.Content == "" {
		msg.ToolCalls = []llm.ToolCall{{ID: fmt.Sprint("c", n), Name: "probe", Arguments: fmt.Sprintf(`{"n":%d}`, n)}}
	}
	if openWork && n == 1 {
		msg.ToolCalls = []llm.ToolCall{{ID: "t", Name: "todo_write", Arguments: `{"items":[{"id":"1","content":"fix","status":"in_progress"}]}`}}
	}
	return llm.ChatResponse{Message: msg}
}

// saying is a model that works once and then says what it is given, in pieces of four bytes.
type saying struct {
	llm.Client // only asked to stream

	says []string
}

func (c *saying) StreamChat(_ context.Context, _ llm.ChatRequest, show func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	now := c.says[0]
	c.says = c.says[1:]
	if now == "" {
		return replyOrWork([]string{""}, 1, false), nil
	}
	for piece := range slices.Chunk([]byte(now), 4) {
		if err := show(llm.StreamEvent{TextDelta: string(piece)}); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: now}}, nil
}

// Once what the user said has been answered, kode asks the model whether there is work left. That it
// has nothing to add is for kode alone: on a phone a second answer stood there that said nothing.
func TestNobodySeesThatThereIsNothingToAdd(t *testing.T) {
	t.Parallel()
	const answer = "Hello. Your guess?"
	for reply, want := range map[string]string{
		"NOTHING MORE": answer, "Nothing more.\n": answer, "**NOTHING MORE**": answer,
		"Nothing": answer + "\n\nNothing", "Nothing more to do but the docs.": answer + "\n\nNothing more to do but the docs.", "It is done.": answer + "\n\nIt is done.",
	} {
		t.Run(reply, func(t *testing.T) {
			t.Parallel()
			client, seen, spoken := &saying{says: []string{"", answer, reply}}, "", false
			sess, loop := newTestLoop(t, client, &fakeToolExecutor{tools: map[string]fakeTool{"probe": simpleTool("probe", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{Content: "fine"}, nil
			})}}, agent.LoopOptions{DisableAutoRecall: true})
			out, err := loop.RunTurn(t.Context(), "play with me", agent.TurnHooks{
				TakeUserMessages: func() []string {
					if spoken {
						return nil
					}
					spoken = true
					return []string{"Hello"}
				},
				OnStepStart:   func(int) { seen += "|" },
				OnStreamDelta: func(ev llm.StreamEvent) error { seen += ev.TextDelta; return nil },
			})
			if err != nil || strings.TrimSpace(out.FinalMessage.Content) != strings.TrimSpace(want) {
				t.Errorf("the turn ends with %q, %v; want %q", out.FinalMessage.Content, err, want)
			}
			if shown := strings.TrimPrefix(want, answer); strings.TrimSpace(seen) != "||"+answer+"|"+strings.TrimSpace(shown) {
				t.Errorf("the user sees %q", seen)
			}
			last := sess.History()[len(sess.History())-1]
			if kept := strings.Contains(fmt.Sprint(sess.History()), ui.SentOnHeader); kept != (want != answer) || want == answer && last.Content != answer {
				t.Errorf("the conversation keeps that kode asked: %v; it ends with %q", kept, last.Content)
			}
		})
	}
}
