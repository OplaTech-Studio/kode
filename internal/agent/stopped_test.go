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
		"it repeats the note":      {[]scriptedStep{reply("", ""), reply("[the reply was empty]", ""), reply("done", "")}, "done", "was empty]", ""},
		"cut off, then circles":    {[]scriptedStep{reply("Half", "length"), reply(strings.Repeat("the the ", 200), llm.FinishRepeated), reply("done", "")}, "done", "cut off at", ""},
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

// madeNotebook answers for the notebook testdata/lab.ipynb, which kode has made or not.
func madeNotebook(made bool, missing string) func(context.Context, string) (string, string) {
	return func(_ context.Context, answer string) (string, string) {
		if !made || !strings.Contains(answer, "testdata/lab.ipynb") {
			return "", ""
		}
		return "testdata/lab.ipynb", missing
	}
}

// A model that has tested its work in its own way takes it for done; the user then is the
// first who runs the command that the answer names.
func TestACommandForTheUserIsTriedFirst(t *testing.T) {
	t.Parallel()
	run := func(command string) scriptedStep {
		args, _ := json.Marshal(map[string]string{"command": command})
		return toolResp(llm.ToolCall{ID: "b", Name: "bash", Arguments: string(args)})
	}
	write := toolResp(llm.ToolCall{ID: "w", Name: "write_file", Arguments: "{}"})
	cell := toolResp(llm.ToolCall{ID: "n", Name: agent.UseToolName, Arguments: `{"name":"notebook_edit","arguments":{}}`})
	look := toolResp(llm.ToolCall{ID: "r", Name: "read_file", Arguments: "{}"})
	answer := func(command string) scriptedStep {
		return textResp("Ready.\n\n```bash\ncd lab\n" + command + "\n```\nHave fun.")
	}
	inline := func(text string) scriptedStep { return textResp("Ready. Open it: " + text + ". Have fun.") }
	for name, tc := range map[string]struct {
		steps []scriptedStep
		asked string // what the model is told to run, "" for nothing
	}{
		"in a sentence":          {[]scriptedStep{write, inline("the loss is `w = 2.5`, `euporie notebook loop_test.go`")}, "euporie notebook"},
		"a formula, no command":  {[]scriptedStep{write, inline("`y = w*x + b`, `np.dot x.py`, `cat loop_test.go`, `loop_test.go`")}, ""},
		"another interpreter":    {[]scriptedStep{write, run(".venv/bin/python lab.py"), answer("python lab.py")}, "python lab.py"},
		"a program never run":    {[]scriptedStep{write, answer(`euporie notebook "Lab MNIST.ipynb"`)}, "euporie notebook"},
		"a notebook not opened":  {[]scriptedStep{write, run("jupyter nbconvert --execute testdata/lab.ipynb"), inline("the lab is `testdata/lab.ipynb`, for the pane on the left")}, "testdata/lab.ipynb"},
		"a cell changed":         {[]scriptedStep{cell, inline("the lab is `testdata/lab.ipynb`")}, "testdata/lab.ipynb"},
		"a notebook opened":      {[]scriptedStep{write, run("tool/bin/euporie-notebook testdata/lab.ipynb"), inline("the lab is `testdata/lab.ipynb`")}, ""},
		"a notebook of the user": {[]scriptedStep{write, inline("I changed `testdata/lab.ipynb`")}, ""},
		"no such notebook":       {[]scriptedStep{write, inline("call it other.ipynb if you like")}, ""},
		"only asked for help":    {[]scriptedStep{write, run("euporie notebook --help | head"), answer("euporie notebook lab.ipynb")}, "euporie notebook"},
		"tried":                  {[]scriptedStep{write, run("cd lab && ./run.sh --fast"), answer("./run.sh")}, ""},
		"tried in a pipe":        {[]scriptedStep{write, run("python -u lab.py 2>&1 | tail -5"), answer("python lab.py")}, ""},
		"what changes elsewhere": {[]scriptedStep{write, answer("git push && npm install && docker compose up")}, ""},
		"a place to fill in":     {[]scriptedStep{write, answer("python <your file>\npython $LAB")}, ""},
		"a question":             {[]scriptedStep{look, answer("python lab.py")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tools := map[string]fakeTool{}
			for _, name := range []string{"write_file", "bash", "read_file", "notebook_edit", agent.UseToolName} {
				tools[name] = simpleTool(name, agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
					return agent.ToolResult{Content: "ok"}, nil
				})
			}
			client := &scriptedLoopClient{steps: append(slices.Clone(tc.steps), look, answer("python other.py"))}
			_, loop := newTestLoop(t, client, &fakeToolExecutor{tools: tools, deferred: "notebook_edit"}, agent.LoopOptions{UnrunNotebook: madeNotebook(name != "a notebook of the user", "")})
			out, err := loop.RunTurn(t.Context(), "make a lab", agent.TurnHooks{})
			if err != nil {
				t.Fatal(err)
			}
			want := len(tc.steps)
			if tc.asked != "" {
				want += 2 // and not once more for the second answer
			}
			if len(client.reqs) != want {
				t.Fatalf("%d requests, want %d; the answer is %q", len(client.reqs), want, out.FinalMessage.Content)
			}
			if tc.asked == "" {
				return
			}
			sent := client.reqs[len(tc.steps)].Messages
			if last := sent[len(sent)-1]; last.Role != llm.RoleUser || !strings.Contains(last.Content, "run `"+tc.asked+"`") && !strings.Contains(last.Content, "hands over "+tc.asked+", ") {
				t.Errorf("the model was told %q", last.Content)
			}
			if last := sent[len(sent)-1].Content; !strings.HasSuffix(last, "Keep to the language that the user writes in.") {
				t.Errorf("nothing keeps the model from an answer in English: %q", last)
			}
			if got := out.FinalMessage.Content; strings.Count(got, "Have fun.") != 2 || !strings.HasPrefix(got, "Ready.") {
				t.Errorf("the whole answer is %q", got)
			}
		})
	}
}

// Of a lab that nobody has run the model hears that before its answer goes out, with what
// else there is to say, and decides itself.
func TestALabThatHasNotRunIsNamedBeforeItIsHandedOver(t *testing.T) {
	t.Parallel()
	const unrun = "lab.ipynb shows no run."
	write := toolResp(llm.ToolCall{ID: "w", Name: "write_file", Arguments: "{}"})
	opened := toolResp(llm.ToolCall{ID: "b", Name: "bash", Arguments: `{"command":"euporie-notebook testdata/lab.ipynb"}`})
	ready := textResp("The lab is `testdata/lab.ipynb`.")
	refused := toolResp(llm.ToolCall{ID: "w", Name: "write_file", Arguments: `{"refused":true}`})
	for name, tc := range map[string]struct {
		steps  []scriptedStep
		unrun  string
		told   []string // in this order, none for an answer that goes out as it is
		absent string
	}{
		"opened, but not run":     {[]scriptedStep{write, opened, ready}, unrun, []string{"hands over testdata/lab.ipynb] " + unrun, "is yours to decide"}, "Repair"},
		"neither opened nor run":  {[]scriptedStep{write, ready}, unrun, []string{"you have not opened as the user will]", unrun + " Repair what goes wrong."}, "yours to decide"},
		"opened and run":          {[]scriptedStep{write, opened, ready}, "", nil, ""},
		"an answer to a question": {[]scriptedStep{ready}, unrun, nil, ""},
		"the user said no to it":  {[]scriptedStep{refused, ready}, unrun, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ok := func(context.Context, json.RawMessage) (agent.ToolResult, error) {
				return agent.ToolResult{Content: "ok"}, nil
			}
			writes := func(_ context.Context, args json.RawMessage) (agent.ToolResult, error) {
				no := strings.Contains(string(args), "refused")
				return agent.ToolResult{Content: "ok", IsError: no, UserRejected: no, Feedback: "not like this"}, nil
			}
			exec := &fakeToolExecutor{tools: map[string]fakeTool{"write_file": simpleTool("write_file", agent.ToolRiskReadOnly, writes), "bash": simpleTool("bash", agent.ToolRiskReadOnly, ok)}}
			client := &scriptedLoopClient{steps: append(slices.Clone(tc.steps), textResp("It has not been run."))}
			_, loop := newTestLoop(t, client, exec, agent.LoopOptions{UnrunNotebook: madeNotebook(true, tc.unrun)})
			out, err := loop.RunTurn(t.Context(), "make a lab", agent.TurnHooks{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.told == nil {
				if len(client.reqs) != len(tc.steps) {
					t.Errorf("%d requests, want %d", len(client.reqs), len(tc.steps))
				}
				return
			}
			sent := client.reqs[len(tc.steps)].Messages
			last := sent[len(sent)-1].Content
			at := 0
			for _, want := range tc.told {
				i := strings.Index(last[at:], want)
				if i < 0 {
					t.Fatalf("the model was told %q, without %q at its place", last, want)
				}
				at += i
			}
			if strings.Contains(last, tc.absent) || out.FinalMessage.Content != "The lab is `testdata/lab.ipynb`.\n\nIt has not been run." {
				t.Errorf("told %q, the answer is %q", last, out.FinalMessage.Content)
			}
		})
	}
}

// objects blocks the first stop and keeps the answers it was asked about.
type objects struct {
	agent.LifecycleHooks
	answers []string
}

func (o *objects) UserPromptSubmit(context.Context, string) (agent.HookDecision, error) {
	return agent.HookDecision{}, nil
}
func (o *objects) Notify(context.Context, string, string) error { return nil }
func (o *objects) Stop(_ context.Context, _ bool, answer string) (agent.HookDecision, error) {
	o.answers = append(o.answers, answer)
	return agent.HookDecision{Blocked: len(o.answers) == 1, Reason: "shorter"}, nil
}

// A Stop hook judges the whole of an answer that came in two parts, and what it refused is
// no part of the next one.
func TestAStopHookSeesAllPartsOfAnAnswer(t *testing.T) {
	t.Parallel()
	half := textResp("First half")
	half.resp.FinishReason = "length"
	hook := &objects{}
	_, loop := newTestLoop(t, &scriptedLoopClient{steps: []scriptedStep{half, textResp(" and the rest."), textResp("One line.")}},
		&fakeToolExecutor{}, agent.LoopOptions{LifecycleHooks: hook})
	out, err := loop.RunTurn(t.Context(), "explain it", agent.TurnHooks{})
	if err != nil || out.FinalMessage.Content != "One line." || !slices.Equal(hook.answers, []string{"First half and the rest.", "One line."}) {
		t.Errorf("the answer is %q, %v; the hook saw %q", out.FinalMessage.Content, err, hook.answers)
	}
}

// What the user says after a turn that ended right behind a message of kode's is the user's.
func TestTheUserIsHeardAfterAMessageOfKode(t *testing.T) {
	t.Parallel()
	half := textResp("Half")
	half.resp.FinishReason = "length"
	client := &scriptedLoopClient{steps: []scriptedStep{half, textResp("done")}}
	sess, loop := newTestLoop(t, client, &fakeToolExecutor{}, agent.LoopOptions{})
	steps := 0
	out, err := loop.RunTurn(t.Context(), "write it", agent.TurnHooks{BeforeStep: func() bool { steps++; return steps == 2 }})
	if err != nil || !out.HandedOver {
		t.Fatalf("turn = %+v, %v; want it given up", out, err)
	}
	sess.AddUserContext("ran go vet")
	if _, err := loop.RunTurn(t.Context(), "use tabs", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	history := sess.History()
	if i := len(history) - 2; history[i].Content != "ran go vet\n\nuse tabs" || !agent.OpensTurn(history, i) {
		t.Errorf("the conversation is\n%s", roleTexts(history))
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

// retriedClient breaks off after some words, says others at the next try, and is stopped then.
type retriedClient struct {
	llm.Client
	stop context.CancelFunc
}

func (c retriedClient) StreamChat(ctx context.Context, _ llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	_ = onEvent(llm.StreamEvent{TextDelta: "the first try, which is lost. "})
	llm.RetryNoticeFromContext(ctx)(llm.Retry{Attempt: 2, Most: 3})
	_ = onEvent(llm.StreamEvent{TextDelta: "the second try"})
	c.stop()
	return llm.ChatResponse{}, ctx.Err()
}

func TestAStoppedTurnKeepsOnlyTheLastTry(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	told := 0
	sess, loop := newTestLoop(t, retriedClient{stop: cancel}, &fakeToolExecutor{tools: map[string]fakeTool{}}, agent.LoopOptions{})
	_, err := loop.RunTurn(llm.WithRetryNotice(ctx, func(llm.Retry) { told++ }), "go", agent.TurnHooks{OnStreamDelta: func(llm.StreamEvent) error { return nil }})
	history := sess.History()
	if kept := history[len(history)-1].Content; err == nil || told != 1 || !strings.HasPrefix(kept, "the second try") {
		t.Errorf("%v, told %d times, kept %q", err, told, kept)
	}
}
