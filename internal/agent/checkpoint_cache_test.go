package agent_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const summaryQuestion = "about to be replaced by a summary"

// The gateway counts as cached what a request has in common with the one before.
func TestTheSummaryIsReadFromTheCache(t *testing.T) {
	t.Parallel()
	const window = 40_000
	spec := pastedSpec()
	var reqs []llm.ChatRequest
	gateway := newMeteredGateway(func(n int, req llm.ChatRequest) llm.Message {
		reqs = append(reqs, req)
		if last := req.Messages[len(req.Messages)-1]; last.Role == llm.RoleUser && !strings.Contains(last.Content, summaryQuestion) {
			return toolCallMsg(fmt.Sprint("c", n))
		}
		return said("## Goal\n- port the parser")
	})
	router := newFakeModelRouter(gateway, nil, window)
	exec := &fakeToolExecutor{tools: map[string]fakeTool{"read_file": simpleTool("read_file", agent.ToolRiskReadOnly, nil)}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})
	asked := -1
	for turn := 0; asked < 0 && turn < 40; turn++ {
		prompt := fmt.Sprintf("request %d: %s", turn, strings.Repeat("word ", 1600))
		if turn == 0 {
			prompt = spec
		}
		if _, err := loop.RunTurn(t.Context(), prompt, agent.TurnHooks{}); err != nil {
			t.Fatal(err)
		}
		asked = slices.IndexFunc(reqs, func(r llm.ChatRequest) bool {
			return strings.Contains(r.Messages[len(r.Messages)-1].Content, summaryQuestion)
		})
	}
	if asked < 0 {
		t.Fatal("no summary was asked for in the conversation")
	}
	summary, before := serializePrefixBlocks(reqs[asked]), serializePrefixBlocks(reqs[asked-1])
	if !slices.Equal(summary[:len(before)], before) {
		t.Error("the request for the summary does not begin with the bytes of the one before")
	}
	if len(summary) != len(before)+2 { // the answer to that one, and the question
		t.Errorf("%d messages follow, want 2", len(summary)-len(before))
	}
	used := router.usages[asked]
	t.Logf("the summary: %d input tokens, %d cached, %d new", used.InputTokens, used.CachedInputTokens, used.InputTokens-used.CachedInputTokens)
	if used.InputTokens < window*7/10 || used.CachedInputTokens < used.InputTokens*98/100 {
		t.Errorf("%d of %d tokens came from the cache", used.CachedInputTokens, used.InputTokens)
	}
	if reqs[asked].Messages[1].Content != spec {
		t.Error("the specification was cut before the model saw it")
	}
	if next := reqs[asked+1].Messages; len(next) != 4 || !strings.Contains(next[1].Content, "requirement 000") {
		t.Errorf("the turn went on with %d messages", len(next))
	}
}

// compactRouter has another model for summaries than for the conversation.
type compactRouter struct {
	*fakeModelRouter
	compact config.ModelSpec
}

func (r compactRouter) Compact() (llm.Client, config.ModelSpec, error) {
	return r.mainClient, r.compact, nil
}

// Where the conversation cannot be asked, the summary comes from a transcript.
func TestASummaryFromATranscriptWhereTheConversationGivesNone(t *testing.T) {
	t.Parallel()
	call := scriptedStep{resp: llm.ChatResponse{Message: toolCallMsg("c"), FinishReason: "tool_calls"}}
	cutOff := textResp("## Goal\n- port")
	cutOff.resp.FinishReason = "length"
	good := textResp("## Goal\n- port the parser")
	main := config.ModelSpec{Provider: "default", Model: "main-model", ContextWindow: 128_000}
	for _, tc := range []struct {
		name    string
		compact func(spec *config.ModelSpec)
		window  int
		steps   []scriptedStep
		inTalk  int // requests at the end of the conversation
		err     string
	}{
		{name: "the same model", steps: []scriptedStep{good}, inTalk: 1},
		{name: "another model", compact: func(s *config.ModelSpec) { s.Model = "cheap" }, steps: []scriptedStep{good}},
		{name: "another provider", compact: func(s *config.ModelSpec) { s.Provider = "other" }, steps: []scriptedStep{good}},
		{name: "another effort", compact: func(s *config.ModelSpec) { s.ReasoningEffort = "low" }, steps: []scriptedStep{good}},
		{name: "no room for the answer", window: 4_100, steps: []scriptedStep{good}},
		{name: "a tool call", steps: []scriptedStep{call, good}, inTalk: 1},
		{name: "nothing", steps: []scriptedStep{textResp(" "), good}, inTalk: 1},
		{name: "cut off", steps: []scriptedStep{cutOff, good}, inTalk: 1},
		{name: "too long after all", steps: []scriptedStep{{err: tooLongError()}, good}, inTalk: 1},
		{name: "a failure", steps: []scriptedStep{{err: errors.New("no route")}}, inTalk: 1, err: "no route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &scriptedLoopClient{steps: tc.steps}
			router := compactRouter{newFakeModelRouter(client, nil, tc.window), main}
			router.compact.ContextWindow = router.mainSpec.ContextWindow
			if tc.compact != nil {
				tc.compact(&router.compact)
			}
			sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys"}, InitialHistory: compactorHistory()[:4]})
			if err != nil {
				t.Fatal(err)
			}
			_, err = sess.Compact(t.Context(), router, "the parser")
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || len(sess.History()) != 4 {
					t.Errorf("err = %v with %d messages left", err, len(sess.History()))
				}
			} else if err != nil || !strings.Contains(sess.History()[0].Content, "- port the parser\n</checkpoint>") {
				t.Errorf("%v: %+v", err, sess.History())
			}
			for i, req := range client.reqs {
				last := req.Messages[len(req.Messages)-1].Content
				if inTalk := req.Messages[0].Content == "Sys"; inTalk != (i < tc.inTalk) || !strings.Contains(last, "The user asks that the checkpoint keeps this above all, in detail: the parser") {
					t.Errorf("request %d: in the conversation %v, asked %.200q", i, inTalk, last)
				}
			}
			if len(client.steps) != 0 || len(client.reqs) != len(tc.steps) {
				t.Errorf("%d requests", len(client.reqs))
			}
		})
	}
}

// Some providers refuse two messages of the user in a row.
func TestTheQuestionForASummaryJoinsAMessageThatWasNotSent(t *testing.T) {
	t.Parallel()
	client := &scriptedLoopClient{steps: []scriptedStep{textResp("## Goal\n- look")}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys"}, InitialHistory: []llm.Message{user("go"), said("ok")}})
	if err != nil {
		t.Fatal(err)
	}
	sess.AddUserContext("what ls printed")
	if _, err := sess.Compact(t.Context(), newFakeModelRouter(client, nil, 0), ""); err != nil {
		t.Fatal(err)
	}
	if sent := client.reqs[0].Messages; len(sent) != 4 || !strings.HasPrefix(sent[3].Content, "what ls printed\n\n[This is kode") {
		t.Errorf("sent %+v", sent)
	}
}
