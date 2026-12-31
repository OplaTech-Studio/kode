package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// tell has the main agent send text to the task called name.
func (r *backgroundRig) tell(t *testing.T, name, text string) agent.ToolResult {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"description": "d", "resume": name, "prompt": text})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.exec.Execute(t.Context(), "task", raw)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (r *backgroundRig) mustTell(t *testing.T, name, text string) {
	t.Helper()
	if res := r.tell(t, name, text); res.IsError || !strings.HasPrefix(res.Content, "[Sent to "+name+", which still runs: it reads this before its next step") {
		t.Fatalf("telling %s %q = %+v", name, text, res)
	}
}

// next answers the request under way and returns the one after it.
func (r *backgroundRig) next(step scriptedStep) llm.ChatRequest {
	r.answers <- step
	return <-r.asked
}

func (r *backgroundRig) oneResult(t *testing.T, wants ...string) string {
	t.Helper()
	got := r.exec.TakeBackgroundResults()
	if len(got) != 1 {
		t.Fatalf("results = %q, want one", got)
	}
	mustContain(t, got[0], wants...)
	return got[0]
}

func TestRunningBackgroundTaskReadsWhatTheMainAgentTellsIt(t *testing.T) {
	t.Parallel()
	var told []string
	r := newBackgroundRig(t, func(o *agent.SubagentOptions) {
		o.Hooks.OnSubagent = func(ev agent.SubagentEvent) {
			if ev.Kind == agent.SubagentTold { // the calls of this test come one after the other
				told = append(told, ev.Name+": "+ev.Text)
			}
		}
	})
	r.start(t, reviewTask("look at the parser"))
	before := r.next(callStep("glob", `{"pattern":"*.go"}`))
	r.mustTell(t, "reviewer-1", "only the tests")
	r.mustTell(t, "reviewer-1", "and be brief")
	after := r.next(callStep("task", `{"description":"d","prompt":"stop","resume":"reviewer-2"}`))
	n := len(before.Messages)
	if sent, now := fmt.Sprintf("%+v", before.Messages), fmt.Sprintf("%+v", after.Messages[:n]); sent != now {
		t.Errorf("what was sent before has changed, so nothing of it is cached:\n%s\nbefore:\n%s", now, sent)
	}
	if len(after.Messages) != n+3 || after.Messages[n+1].Role != llm.RoleTool || !strings.Contains(after.Messages[n+1].Content, "not permitted") {
		t.Errorf("a sub-agent that calls task gets %+v", after.Messages[n:])
	}
	if last := after.Messages[n+2]; last.Role != llm.RoleUser || last.Content != "only the tests\n\nand be brief" {
		t.Errorf("the task reads %+v after the results", last)
	}
	// A word about the message does not end the work.
	if sentOn := r.next(textResp("understood")); !ui.SaidByKode(lastText(sentOn)) {
		t.Errorf("after its answer to the message the task was sent %q", lastText(sentOn))
	}
	r.answers <- textResp("the tests are fine")
	if done := r.ended(t); done.Outcome != "done" {
		t.Errorf("ended as %+v", done)
	}
	if got := r.oneResult(t, "the tests are fine"); strings.Contains(got, "the user told") || strings.Contains(got, "before it read") {
		t.Errorf("the result is %q", got)
	}
	if want := "reviewer-1: only the tests|reviewer-1: and be brief"; strings.Join(told, "|") != want {
		t.Errorf("the view was told %q, want %q", told, want)
	}
}

// The messages of one step are sent one after the other, although tasks that start
// in one run side by side.
func TestMessagesOfOneStepArriveInOrder(t *testing.T) {
	t.Parallel()
	r := newBackgroundRig(t, nil)
	r.start(t, reviewTask("p"))
	var calls []llm.ToolCall
	var want []string
	for i := range 12 {
		want = append(want, fmt.Sprint("point ", i))
		calls = append(calls, llm.ToolCall{ID: fmt.Sprint("m", i), Name: "task", Arguments: fmt.Sprintf(`{"description":"d","resume":"reviewer-1","prompt":"point %d"}`, i)})
	}
	main := &scriptedLoopClient{steps: []scriptedStep{toolResp(calls...), textResp("told")}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Main", Tools: r.exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: newFakeModelRouter(main, main, 128000), Executor: r.exec})
	if _, err := loop.RunTurn(t.Context(), "go", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	if got := lastText(r.next(callStep("glob", `{"pattern":"*.go"}`))); got != strings.Join(want, "\n\n") {
		t.Errorf("the task reads %q", got)
	}
}

func TestMessageThatComesWithTheLastAnswerIsReadStill(t *testing.T) {
	t.Parallel()
	r := newBackgroundRig(t, nil)
	r.start(t, reviewTask("p"))
	r.mustTell(t, "reviewer-1", "and the docs?")
	if got := lastText(r.next(textResp("the code is fine"))); got != "and the docs?" {
		t.Errorf("the task was asked %q", got)
	}
	r.answers <- textResp("the docs too")
	r.ended(t)
	r.oneResult(t, "the code is fine\n\nthe docs too")
}

// The task has given its last answer, but its worktree is not put away yet.
func TestMessageToATaskThatEndsResumesIt(t *testing.T) {
	t.Parallel()
	closing, closed := make(chan struct{}), make(chan struct{})
	r := newBackgroundRig(t, func(o *agent.SubagentOptions) {
		o.WorktreeFactory = func(_ context.Context, name string, _ *agent.Authorizer, reopen string) (agent.ToolExecutor, string, func([]string) error, error) {
			return &fakeToolExecutor{}, "/wt/" + name, func([]string) error {
				if reopen == "" {
					closing <- struct{}{}
					<-closed
				}
				return nil
			}, nil
		}
	})
	r.start(t, map[string]any{"prompt": "p", "worktree": true})
	r.answers <- textResp("first")
	<-closing
	answer := make(chan agent.ToolResult)
	go func() { answer <- r.tell(t, "task-1", "and then?") }()

	interrupted, interrupt := context.WithCancel(t.Context())
	interrupt()
	if _, err := r.exec.Execute(interrupted, "task", json.RawMessage(`{"description":"d","resume":"task-1","prompt":"wait"}`)); !errors.Is(err, context.Canceled) {
		t.Errorf("an interrupted turn waits for the task: %v", err)
	}
	close(closed)
	if got := lastText(<-r.asked); got != "and then?" {
		t.Errorf("the task was asked %q", got)
	}
	r.answers <- textResp("second")
	if res := <-answer; res.IsError || !strings.Contains(res.Content, "second\n[task-1 changed no files") {
		t.Errorf("the message is answered with %+v", res)
	}
	r.ended(t)
	if got := r.oneResult(t, "first"); strings.Contains(got, "second") || strings.Contains(got, "and then?") {
		t.Errorf("the result of the first turn is %q", got)
	}
}

// Whatever happens first, the last answer or the message, the task reads the
// message once.
func TestMessageAtTheVeryEndArrivesOnce(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	read := map[string]int{}
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		text := lastText(req)
		if !strings.HasPrefix(text, "message ") {
			return textResp("the report").resp
		}
		mu.Lock()
		defer mu.Unlock()
		read[text]++
		return textResp("read " + text).resp
	}}
	r := newBackgroundRig(t, func(o *agent.SubagentOptions) { o.Router = newFakeModelRouter(client, client, 128000) })
	ways := map[bool]int{}
	const inch = 20 * time.Microsecond
	wait := inch // before the message is sent; it settles where the last answer comes
	for i := range 300 {
		name, text := fmt.Sprint("reviewer-", i+1), fmt.Sprint("message ", i)
		raw, _ := json.Marshal(map[string]any{"description": "d", "prompt": "p", "agent": "reviewer", "background": true})
		if res, err := r.exec.Execute(t.Context(), "task", raw); err != nil || res.IsError {
			t.Fatalf("start = %+v, %v", res, err)
		}
		time.Sleep(wait)
		res := r.tell(t, name, text)
		r.ended(t)
		sent := strings.HasPrefix(res.Content, "[Sent to ")
		ways[sent]++
		if sent {
			wait += inch
		} else {
			wait = max(0, wait-inch)
		}
		result := r.oneResult(t, "the report")
		mu.Lock()
		times := read[text]
		mu.Unlock()
		if times != 1 || strings.Contains(result, "read "+text) != sent || strings.Contains(res.Content, "read "+text) == sent {
			t.Fatalf("round %d: read %d times; the call says %q, the result %q", i, times, res.Content, result)
		}
	}
	t.Logf("%d messages reached the task as it ran, %d resumed it", ways[true], ways[false])
}

func TestMessageToATaskThatTheUserStopped(t *testing.T) {
	t.Parallel()
	for how, stop := range map[string]func(*testing.T, *backgroundRig){
		"in its view": func(t *testing.T, r *backgroundRig) {
			if !r.exec.StopSubagent("reviewer-1") {
				t.Error("nothing to stop")
			}
		},
		"with /bashes kill": func(t *testing.T, r *backgroundRig) {
			if err := r.exec.StopBackgroundTask(t.Context(), "reviewer-1"); err != nil {
				t.Error(err)
			}
		},
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newBackgroundRig(t, nil)
			r.start(t, reviewTask("p"))
			r.mustTell(t, "reviewer-1", "only the tests")
			stop(t, r)
			// The main agent does not know yet, and must not undo what the user did.
			if res := r.tell(t, "reviewer-1", "and be brief"); !res.IsError || !strings.Contains(res.Content, "the user stopped reviewer-1 before it could read this") {
				t.Errorf("telling it more = %+v", res)
			}
			if got := r.ended(t); got.Outcome != "killed" {
				t.Errorf("ended as %+v", got)
			}
			r.oneResult(t, "The user stopped", "[it ended before it read this: only the tests]")
			// Now it knows, and may have been asked to go on.
			if res := r.start(t, map[string]any{"prompt": "go on", "resume": "reviewer-1"}); res.IsError {
				t.Errorf("resuming it = %+v", res)
			}
		})
	}
}

func TestMessageToATaskThatFailsIsNotLostInSilence(t *testing.T) {
	t.Parallel()
	r := newBackgroundRig(t, nil)
	r.start(t, reviewTask("p"))
	r.mustTell(t, "reviewer-1", "only the tests")
	r.answers <- scriptedStep{err: errors.New("the model is gone")}
	if got := r.ended(t); got.Outcome != "failed" {
		t.Errorf("ended as %+v", got)
	}
	r.oneResult(t, "It failed: ", "the model is gone", "[it ended before it read this: only the tests]")
}

// A message changes what the task knows and nothing of how it runs.
func TestMessageRaisesNothing(t *testing.T) {
	t.Parallel()
	r := newBackgroundRig(t, func(o *agent.SubagentOptions) { o.Tiers = true })
	outside := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(outside, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.setMode(t, agent.ModeAuto)
	r.start(t, reviewTask("p"))
	_, before := r.auth.AutoRead(outside)
	r.mustTell(t, "reviewer-1", "read "+outside)
	if _, after := r.auth.AutoRead(outside); before == "" || after != before {
		t.Errorf("the words of the main agent count as those of the user: %q, before %q", after, before)
	}
	for _, args := range []map[string]any{
		{"resume": "reviewer-1", "prompt": "p", "agent": "other"},
		{"resume": "reviewer-1", "prompt": "p", "worktree": true},
	} {
		if res := r.start(t, args); !res.IsError || !strings.Contains(res.Content, "reviewer-1 goes on as the agent and in the place it started") {
			t.Errorf("task(%v) = %+v", args, res)
		}
	}
	if res := r.start(t, map[string]any{"resume": "reviewer-1", "prompt": " "}); !res.IsError || !strings.Contains(res.Content, "prompt is required") {
		t.Errorf("an empty message = %+v", res)
	}
	raw := json.RawMessage(`{"description":"d","resume":"reviewer-1","prompt":"think harder","agent":"reviewer","model":"fast","background":true}`)
	if res, err := r.exec.Execute(t.Context(), "task", raw); err != nil || res.IsError || !strings.Contains(res.Content, "Its model and permissions stay as they are") {
		t.Errorf("a message for another model = %+v, %v", res, err)
	}
	if req := r.next(callStep("glob", `{"pattern":"*.go"}`)); req.Model != "main-model" || !strings.HasSuffix(lastText(req), "\n\nthink harder") {
		t.Errorf("%s was asked %q", req.Model, lastText(req))
	}
}

// What it was told outlives a compaction word for word, as its instructions do.
func TestWhatATaskWasToldOutlivesACompaction(t *testing.T) {
	t.Parallel()
	var r *backgroundRig
	summaries, step := 0, 0
	kept := "" // what the task was sent after the first compaction
	client := &dynamicTurnClient{handler: func(req llm.ChatRequest) llm.ChatResponse {
		if strings.Contains(lastText(req), "is about to be replaced by a summary") || !strings.Contains(req.Messages[0].Content, "Review it.") {
			summaries++
			return textResp("## Completed\n- looked at some files").resp
		}
		if summaries > 0 {
			for _, m := range req.Messages[1:] {
				kept += m.Content
			}
			return textResp("done").resp
		}
		if step++; step == 2 {
			r.mustTell(t, "reviewer-1", "do not touch the migrations")
		}
		return callStep("glob", `{"pattern":"`+strings.Repeat("no-such-file-", 150)+fmt.Sprint(step)+`"}`).resp
	}}
	r = newBackgroundRig(t, func(o *agent.SubagentOptions) { o.Router = newFakeModelRouter(client, client, 8000) })
	raw, _ := json.Marshal(map[string]any{"description": "d", "prompt": "look at the parser", "agent": "reviewer", "background": true})
	if res, err := r.exec.Execute(t.Context(), "task", raw); err != nil || res.IsError {
		t.Fatalf("start = %+v, %v", res, err)
	}
	r.ended(t)
	if summaries == 0 {
		t.Fatalf("no compaction in %d steps", step)
	}
	mustContain(t, kept, "look at the parser", "do not touch the migrations")
}
