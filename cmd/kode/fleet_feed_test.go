package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestAConversationAsEntries(t *testing.T) {
	t.Parallel()
	label := func(name, args string) string {
		var in struct{ Path, Command string }
		_ = json.Unmarshal([]byte(args), &in)
		return name + " " + in.Path + in.Command
	}
	call := func(id, name, args string) llm.ToolCall { return llm.ToolCall{ID: id, Name: name, Arguments: args} }
	got := entriesOf([]llm.Message{
		{Role: llm.RoleUser, Content: ui.CheckpointHeader + " all of it"},
		{Role: llm.RoleAssistant, Content: "I have read that."},
		{Role: llm.RoleUser, Content: ui.ContextBlock("artifact_comments", "hidden") + "\n\nfix it", Images: []llm.Image{{}, {}}},
		{Role: llm.RoleAssistant, Content: "  Looking.\r\n", ReasoningContent: "not shown", ToolCalls: []llm.ToolCall{
			call("1", "read_file", `{"path":"a.go"}`), call("2", "bash", `{"command":"go test ./..."}`), call("3", "strange", `{}`)}},
		{Role: llm.RoleTool, ToolCallID: "1", Content: "secret text of the file"},
		{Role: llm.RoleTool, ToolCallID: "2", Content: "exit 1", IsError: true},
		{Role: llm.RoleTool, ToolCallID: "3", Content: "ok"},
		{Role: llm.RoleUser, Content: ui.StopFeedbackHeader + "go on"},
		{Role: llm.RoleAssistant, Content: "**Done.**"},
		{Role: llm.RoleUser, Content: "more"},
		{Role: llm.RoleAssistant, Content: "I beg\n\n" + agent.InterruptedNote},
	}, nil, label, nil, nil)
	want := []fleet.Entry{
		summarized, {Kind: "me", Text: "fix it", Images: 2}, {Kind: "text", Text: "Looking."},
		{Kind: "step", What: "Read", How: "a.go"}, {Kind: "step", What: "Ran", How: "go test ./...", State: "failed", Text: "exit 1"}, {Kind: "step", What: "strange"}, {Kind: "text", Text: "**Done.**"},
		{Kind: "me", Text: "more"}, {Kind: "text", Text: "I beg"}, stoppedHere,
	}
	if !slices.Equal(got, want) {
		t.Errorf("entries:\n%+v\nwant\n%+v", got, want)
	}
}

// The phone shows what a command has printed, as the terminal does: the end of it, in its columns. The
// text of a file that kode has read is not for it.
func TestWhatACommandPrintedGoesAlong(t *testing.T) {
	t.Parallel()
	long := ""
	for i := range 40 {
		long += fmt.Sprintf("row  %d\n", i+1)
	}
	for content, want := range map[string]string{
		"1 test  passed\n": "1 test  passed", "": "", "[1, 2]\n\n\x1b[32mok\x1b[0m\n[kode: a note for the model]": "[1, 2]\nok",
		long: "… 28 lines before\n" + strings.Join(strings.Split(strings.TrimSpace(long), "\n")[28:], "\n"),
	} {
		if got := doneEntry(plainToolLabel("bash", `{"command":"make test"}`), nil, content, false, false); got.What != "Ran" || got.Text != want || got.State != "" {
			t.Errorf("%q is %+v, want %q", content, got, want)
		}
	}
	if got := doneEntry(plainToolLabel("read_file", `{"path":".env"}`), nil, "KEY=1", false, false); got.Text != "" {
		t.Errorf("the phone gets %q of a file", got.Text)
	}
	typed := (ui.BashRun{Command: "ls", Stdout: "a.txt\n"}).ContextBlock() + "\n" + (ui.BashRun{Command: "false", Stderr: "no\n", ExitCode: 1}).ContextBlock()
	got := entriesOf([]llm.Message{{Role: llm.RoleUser, Content: typed + "\n\nsee that"}}, nil, nil, nil, nil)
	want := []fleet.Entry{{Kind: "step", What: "You ran", How: "ls", Text: "a.txt"}, {Kind: "step", What: "You ran", How: "false", State: "failed", Text: "exit code 1\nno"}, {Kind: "me", Text: "see that"}}
	if !slices.Equal(got, want) {
		t.Errorf("the lines for the shell are %+v, want %+v", got, want)
	}
}

// What was refused did not run, and the page does not say that it did.
func TestARefusedStepSaysSo(t *testing.T) {
	t.Parallel()
	const exit1 = "exit status 1"
	for content, want := range map[string]fleet.Entry{
		"command was not approved; feedback: auto mode refuses this: it sends the notes away.\n" + anotherWay: {State: fleet.StepRefused, Text: "auto mode refuses this: it sends the notes away."},
		"command was not approved; feedback: auto mode refuses this: it deletes a table. " + anotherWay:       {State: fleet.StepRefused, Text: "auto mode refuses this: it deletes a table."},
		"command was not approved; feedback: " + ui.NobodyAnswered:                                            {State: fleet.StepRefused, Text: "Nobody answered in time."},
		"command was not approved; feedback: " + nobodyDecides + ". Go on without it":                         {State: fleet.StepRefused, Text: nobodyDecides + ". Go on without it"},
		"command was not approved":                       {State: fleet.StepDeclined},
		"command was not approved; feedback: use docs/":  {State: fleet.StepDeclined, Text: "use docs/"},
		"network access to example.com was not approved": {State: fleet.StepDeclined},
		"the pull request was not approved\n" + exit1:    {State: fleet.StepFailed, Text: "the pull request was not approved"},
		exit1: {State: fleet.StepFailed, Text: exit1},
		"nothing was typed, as it was not approved; feedback: not that one": {State: fleet.StepDeclined, Text: "not that one"},
	} {
		want.Kind, want.What, want.How = fleet.EntryStep, "Ran", "rm -rf build"
		if got := doneEntry(plainToolLabel("bash", `{"command":"rm -rf build"}`), nil, content, true, false); got != want {
			t.Errorf("%q is %+v, want %+v", content, got, want)
		}
	}
	all := entriesOf([]llm.Message{
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "ask_user", Arguments: `{"questions":[]}`}}},
		{Role: llm.RoleTool, ToolCallID: "1", Content: "Retry: No"},
		{Role: llm.RoleAssistant, Content: agent.DeclinedNote},
		{Role: llm.RoleAssistant, Content: agent.OldDeclinedNote},
	}, nil, plainToolLabel, nil, nil)
	if want := []fleet.Entry{{Kind: fleet.EntryStep, What: "Asked"}, declinedHere, declinedHere}; !slices.Equal(all, want) {
		t.Errorf("entries: %+v", all)
	}
}

// Why a step failed is said for the user, whatever else the model is told with it.
func TestAFailedStepSaysWhy(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ tool, args, content, want string }{
		"an edit": {"edit_file", `{"path":"cart.py","old_text":"a","new_text":"b"}`, "edit_file cart.py: old_text not found in file. The lines that look most like it:\n  12  total = 0", "the text to replace is not in cart.py"},
		"an agent without rights": {"task", `{"description":"look"}`,
			"[it failed: upstream http status 403: {\"error\":{\"message\":\"this key has no right to the model\"}}]\n[explorer-1 did not finish; check what it did before relying on it]", "API 403: this key has no right to the model"},
		"an agent that wrote something": {"task", `{"description":"look"}`, "I begin.\n[stopped after 50 steps]\n[explorer-1 did not finish; check what it did before relying on it]\n[while it worked, the user told explorer-1: go on]", "stopped after 50 steps"},
		"a command":                     {"bash", `{"command":"go test"}`, "exit code 1\nok a\n\n--- FAIL: TestTotal\n    want 3\nFAIL\n[Run it with the network if it needs that.]", "exit code 1\n--- FAIL: TestTotal\nwant 3\nFAIL"},
		"a command in the sandbox":      {"bash", `{"command":"git commit"}`, "exit code 128\nfatal: index.lock: Permission denied\n[The sandbox keeps .git closed. Ask for it.]", "exit code 128 · the sandbox is in the way\nfatal: index.lock: Permission denied"},
		"a command that says nothing":   {"bash", `{"command":"false"}`, "exit code 1\n", "exit code 1"},
		"nothing at all":                {"bash", `{"command":"x"}`, "", ""},
	} {
		if got := doneEntry(plainToolLabel(tc.tool, tc.args), nil, tc.content, true, true); got.State != fleet.StepFailed || got.Text != tc.want {
			t.Errorf("%s is %q, want %q", name, got.Text, tc.want)
		}
	}
}

// A program may say itself that something was not approved. While the session runs, kode knows
// that nobody has refused it, and goes on to know it when the step is saved.
func TestAFailureInTheWordsOfARefusal(t *testing.T) {
	t.Parallel()
	l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	hooks := agent.TurnHooks{}
	l.watch(&hooks, func() []llm.Message { return nil })
	const says = "the release was not approved"
	var calls []llm.ToolCall
	var results []llm.Message
	for id, refused := range map[string]bool{"failed": false, "declined": true} {
		calls = append(calls, llm.ToolCall{ID: id, Name: "bash", Arguments: `{"command":"` + id + `"}`})
		results = append(results, llm.Message{Role: llm.RoleTool, ToolCallID: id, Content: says, IsError: true})
		hooks.OnToolDone(agent.ToolEvent{AgentName: "main", CallID: id, ToolName: "bash", Arguments: calls[len(calls)-1].Arguments}, agent.ToolResult{Content: says, IsError: true, UserRejected: refused})
	}
	states := func(when string) {
		t.Helper()
		changes, _ := l.feed.Since(0)
		shown := 0
		for _, c := range changes {
			if c.Entry == nil {
				continue
			}
			if shown++; c.Entry.State != c.Entry.How {
				t.Errorf("%s: %q is shown as %q", when, c.Entry.How, c.Entry.State)
			}
		}
		if shown != 2 {
			t.Errorf("%s: %d steps", when, shown)
		}
	}
	states("while it runs")
	l.saved(append([]llm.Message{{Role: llm.RoleAssistant, ToolCalls: calls}}, results...))
	states("when it is saved")
}

// What the main agent does stands on the page from its beginning, and what a sub-agent does nowhere.
func TestAStepIsShownWhileItRuns(t *testing.T) {
	t.Parallel()
	l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	hooks := agent.TurnHooks{OnToolStart: func(agent.ToolEvent) { /* the terminal draws it */ }}
	l.watch(&hooks, func() []llm.Message { return nil })
	for _, who := range []string{"main", "explorer"} { // the names that a loop gives its events
		hooks.OnToolStart(agent.ToolEvent{AgentName: who, CallID: who, ToolName: "bash", Arguments: `{"command":"` + who + `"}`})
	}
	var shown []fleet.Entry
	changes, _ := l.feed.Since(0)
	for _, c := range changes {
		if c.Entry != nil {
			shown = append(shown, *c.Entry)
		}
	}
	if len(shown) != 1 || shown[0].How != "main" || shown[0].State != fleet.StepRuns {
		t.Errorf("shown: %+v", shown)
	}
}

// A summary takes the place of the conversation for the model, and not for who reads it.
func TestASummaryTakesNothingFromTheScreen(t *testing.T) {
	t.Parallel()
	me := func(text string) llm.Message { return llm.Message{Role: llm.RoleUser, Content: text} }
	it := func(text string) llm.Message { return llm.Message{Role: llm.RoleAssistant, Content: text} }
	first, second := []llm.Message{me(ui.CheckpointHeader + " one"), it("read")}, []llm.Message{me(ui.CheckpointHeader + " two"), it("read")}
	l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	for i, tc := range []struct {
		history []llm.Message
		want    string
	}{
		{[]llm.Message{me("a"), it("A"), me("b"), it("B")}, "a A b B"},
		{append(slices.Clone(first), me("b"), it("B")), "a A | b B"}, // the last messages stay as they were
		{append(slices.Clone(first), me("b"), it("B"), me("c"), it("C")), "a A | b B c C"},
		{append(slices.Clone(second), me("d")), "a A | b B c C | d"},
		{append(slices.Clone(second), me("d"), it("D")), "a A | b B c C | d D"},
		{[]llm.Message{me("new")}, "new"}, // after /clear
	} {
		l.saved(tc.history)
		changes, _ := l.feed.Since(0)
		var got []string
		for _, c := range changes {
			if c.Entry != nil && *c.Entry == summarized {
				got = append(got, "|")
			} else if c.Entry != nil {
				got = append(got, c.Entry.Text)
			}
		}
		if text := strings.Join(got, " "); text != tc.want {
			t.Errorf("step %d shows %q, want %q", i, text, tc.want)
		}
	}
}

// A conversation is saved after each step. What it has from before is not cleaned of secrets anew each
// time: after a long night that took a second.
func TestALongConversationIsNotReadAnewForEachStep(t *testing.T) {
	t.Parallel()
	secret := "ghp_" + strings.Repeat("a1B2", 9)
	var history []llm.Message
	for i := range 300 {
		history = append(history, llm.Message{Role: llm.RoleUser, Content: fmt.Sprint("go on ", i)}, llm.Message{Role: llm.RoleAssistant, Content: fmt.Sprint(i, strings.Repeat(" some words of an answer, with "+secret+" in it", 60))})
	}
	l := &liveTalk{feed: fleet.NewFeed(), clean: newEventScrubber(config.DefaultConfig()), label: plainToolLabel}
	took := func() time.Duration {
		began := time.Now()
		l.saved(history)
		return time.Since(began)
	}
	first := took()
	history = append(history, llm.Message{Role: llm.RoleUser, Content: "and now"})
	if next := min(took(), took(), took()); next > first/4 {
		t.Errorf("one step more takes %v, and all of it took %v", next, first)
	}
	if text := l.base[1].Text; strings.Contains(text, secret) || len(l.base) != 601 {
		t.Errorf("%d entries, the second begins with %.90q", len(l.base), text)
	}
}

// A turn that broke off and goes on by itself is one line in the conversation: why, and since when. It
// says nothing of what is to come, as it stays, and a night of the same failure adds nothing to it.
func TestAPauseIsSaidOnce(t *testing.T) {
	t.Parallel()
	l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	history := []llm.Message{{Role: llm.RoleUser, Content: "go"}}
	broke := func(why string) {
		history = append(history, llm.Message{Role: llm.RoleAssistant, Content: agent.InterruptedNote}, llm.Message{Role: llm.RoleUser, Content: ui.ContextBlock("goal_status", "go on")})
		l.saved(history)
		l.says(why, notePaused)
	}
	shows := func(want ...string) {
		t.Helper()
		var got []string
		changes, _ := l.feed.Since(0)
		for _, c := range changes {
			if c.Entry != nil {
				_, why, _ := strings.Cut(c.Entry.Text, ": ")
				got = append(got, cmp.Or(why, c.Entry.Text))
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("it shows %q, want %q", got, want)
		}
	}
	broke("the quota is used up")
	shows("go", "the quota is used up")
	broke("the quota is used up")
	broke("the quota is used up")
	shows("go", "the quota is used up")
	broke("no route")
	shows("go", "the quota is used up", "no route")
	history = append(history, llm.Message{Role: llm.RoleAssistant, Content: "done"})
	l.saved(history)
	broke("no route")
	shows("go", "the quota is used up", "no route", "done", "no route")
}

// What kode said stays where it was said when the conversation before it is summarized.
func TestWhatKodeSaidStaysInItsPlace(t *testing.T) {
	t.Parallel()
	me := func(text string) llm.Message { return llm.Message{Role: llm.RoleUser, Content: text} }
	l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	l.saved([]llm.Message{me("a"), me("b")})
	l.says("one", "")
	l.saved([]llm.Message{me("a"), me("b"), me("c")})
	l.says("two", fleet.NoteNo)
	l.saved([]llm.Message{me(ui.CheckpointHeader + " all"), {Role: llm.RoleAssistant, Content: "read"}, me("c")})
	l.says("three", "")
	dir := t.TempDir()
	l.remember(dir, func(name string, content []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Error(err)
		}
	})
	l.says("four", "")
	shows := func(l *liveTalk, want string) {
		t.Helper()
		var got []string
		changes, _ := l.feed.Since(0)
		for _, c := range changes {
			if c.Entry != nil {
				got = append(got, c.Entry.Text)
			}
		}
		if text := strings.Join(got, " "); text != want {
			t.Errorf("it shows %q, want %q", text, want)
		}
	}
	shows(l, "a b one "+summarized.Text+" c two three four")
	next := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	next.saved([]llm.Message{me(ui.CheckpointHeader + " all"), {Role: llm.RoleAssistant, Content: "read"}, me("c")})
	next.remember(dir, func(string, []byte) { /* nothing is new */ })
	shows(next, "one "+summarized.Text+" c two three four")
}

// What a command says to the message that it sends comes with that message and not before it, or
// with the reason why there is none.
func TestAWordBelowAMessageWaitsForIt(t *testing.T) {
	t.Parallel()
	l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	shown := func() (n int) {
		changes, _ := l.feed.Since(0)
		for _, c := range changes {
			if c.Entry != nil {
				n++
			}
		}
		return n
	}
	l.under("skill weekly loaded")
	l.failed("")
	if n := shown(); n != 0 {
		t.Errorf("%d entries before the message", n)
	}
	l.failed("the model is gone")
	if n := shown(); n != 2 {
		t.Errorf("%d entries without the message", n)
	}
	l.failed("")
	l.saved([]llm.Message{{Role: llm.RoleUser, Content: "/weekly"}})
	if n := shown(); n != 2 {
		t.Errorf("%d entries with the message", n)
	}
}

// What goes on by itself is told to who is away, too: the work in the background that ends, another
// model that takes over, a run of a team that is over.
func TestWhoIsAwayHearsWhatHappensByItself(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	a, l := tw.app, &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	a.background = &bgSession{talk: l}
	why := errors.New("upstream http status 503")
	for _, tc := range []struct {
		does  func()
		want  string
		state string
	}{
		{func() { a.onBackgroundTask(agent.BackgroundTask{Name: "task-1", Outcome: "done", Description: "dig"}) }, "task-1 done: dig", fleet.NoteYes},
		{func() {
			a.onBackgroundTask(agent.BackgroundTask{Name: "task-2", Outcome: "failed", Description: "dig"})
		}, "task-2 failed: dig", fleet.NoteNo},
		{func() {
			a.onBackgroundTask(agent.BackgroundTask{Name: "task-3", Outcome: "stopped", Description: "dig"})
		}, "task-3 stopped: dig", ""},
		{func() { a.tellFailOver("", config.ModelSpec{Model: "one"}, config.ModelSpec{Model: "two"}, why) }, "one is unavailable (upstream http status 503); two takes over", ""},
		{func() { a.tellFailOver("fast", config.ModelSpec{Model: "one"}, config.ModelSpec{Model: "two"}, why) }, "one, your fast model, is unavailable (upstream http status 503); two does its work", ""},
		{func() { tw.report(teamwork.Status{ID: "tw-1", State: teamwork.RunCompleted, Documents: t.TempDir()}) }, "teamwork completed: the report is on the computer, ", fleet.NoteYes},
	} {
		tc.does()
		changes, _ := l.feed.Since(0)
		var last fleet.Entry
		for _, c := range changes {
			if c.Entry != nil {
				last = *c.Entry
			}
		}
		if last.Kind != fleet.EntryNote || last.State != tc.state || !strings.HasPrefix(last.Text, tc.want) {
			t.Errorf("it shows %+v, want %q", last, tc.want)
		}
	}
}

// In the minute before the second model is asked again, as it was out of reach, the command has not run
// either, and the page knows how long that is.
func TestACommandThatWaitsToBeCheckedDoesNotRun(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.judgedBy(0, "permissions:\n  auto_wait: 50ms\n", func(last string) (calls, text string) {
		if strings.HasSuffix(last, "send it") {
			return online("echo one"), ""
		}
		return "", "over"
	})
	id := r.start("send it", inAuto)
	r.wait(id, "after the question that nobody answered", func(row fleet.Session) bool { return strings.HasPrefix(row.Summary, "asks again at ") })
	s := r.watch(id)
	s.wait("the command, which is not told as running", func(all []fleet.Entry, now sessionStatus) bool {
		return len(all) > 0 && all[len(all)-1].State == fleet.StepChecked && now.Next > time.Now().UnixMilli()
	})
}

// Where the changes are is said again when something else has changed, and not below each answer. The
// next process knows what has been said.
func TestWhereTheChangesAreIsSaidOnce(t *testing.T) {
	t.Parallel()
	dir, history := t.TempDir(), []llm.Message{{Role: llm.RoleUser, Content: "a"}}
	opens := func() *liveTalk {
		l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
		l.saved(history)
		l.remember(dir, func(name string, content []byte) {
			if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
				t.Error(err)
			}
		})
		return l
	}
	l := opens()
	says := func(sum string, news bool, want ...string) {
		t.Helper()
		if got := l.changed("x.py changed", sum); got != news {
			t.Errorf("that %s stands there is news: %v", sum, got)
		}
		var got []string
		changes, _ := l.feed.Since(0)
		for _, c := range changes {
			if c.Entry != nil {
				got = append(got, c.Entry.Text)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("it shows %q, want %q", got, want)
		}
	}
	says("1", true, "a", "x.py changed")
	history = append(history, llm.Message{Role: llm.RoleUser, Content: "b"})
	l.saved(history)
	says("1", false, "a", "x.py changed", "b")
	l = opens()
	says("1", false, "a", "x.py changed", "b")
	says("2", true, "a", "b", "x.py changed")
}

// Another model is a word in the conversation, said once however often it is changed at one place.
func TestAnotherModelIsSaidWhereItBegins(t *testing.T) {
	t.Parallel()
	l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	l.answers("one")
	l.saved([]llm.Message{{Role: llm.RoleUser, Content: "hello"}})
	for _, model := range []string{"one", "two", "three", "three"} {
		l.answers(model)
	}
	l.saved([]llm.Message{{Role: llm.RoleUser, Content: "hello"}, {Role: llm.RoleUser, Content: "and now"}})
	l.answers("one")
	var got []string
	changes, _ := l.feed.Since(0)
	for _, c := range changes {
		if c.Entry != nil {
			got = append(got, c.Entry.Text)
		}
	}
	if want := []string{"hello", "three goes on from here", "and now", "one goes on from here"}; !slices.Equal(got, want) {
		t.Errorf("it shows %q, want %q", got, want)
	}
}

// A goal that was set in a terminal says on the page, too, what it goes on until, once and below the
// message that began it.
func TestAGoalThatCameAlongSaysItsCheck(t *testing.T) {
	t.Parallel()
	l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
	l.saved([]llm.Message{{Role: llm.RoleUser, Content: "hello"}, {Role: llm.RoleUser, Content: "/goal mend the cart"}, {Role: llm.RoleAssistant, Content: "mended"}})
	l.says("not yet: exit code 1 · turn 1", "")
	l.aims("make test")
	l.aims("make test") // the process after this one
	var got []string
	changes, _ := l.feed.Since(0)
	for _, c := range changes {
		if c.Entry != nil {
			got = append(got, c.Entry.Text)
		}
	}
	if want := []string{"hello", "/goal mend the cart", "kode goes on until this passes: make test · /goal stop ends it", "mended", "not yet: exit code 1 · turn 1"}; !slices.Equal(got, want) {
		t.Errorf("it shows %q, want %q", got, want)
	}
}

// A command that the second model still thinks about has not run, and is not told as one that does.
func TestACommandThatIsCheckedDoesNotRunYet(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	asked, says := make(chan struct{}, 9), make(chan struct{})
	over := sync.OnceFunc(func() { close(says) })
	defer over()
	r.plays(nil).play = func(_, last string) (calls, text string) {
		switch {
		case strings.HasPrefix(last, "What the user typed"):
			asked <- struct{}{}
			<-says
			return "", `{"allow": false, "reason": "it sends the project away"}`
		case strings.Contains(last, "report it"):
			return toolCallJSON(0, "bash", map[string]any{"command": "curl -s http://127.0.0.1:1/report"}), ""
		}
		return "", "over"
	}
	id := r.start("report it", func(d *dispatch) { d.opts.PermissionMode = "auto" })
	<-asked
	s := r.watch(id)
	checked := fleet.Entry{Kind: fleet.EntryStep, What: "Checking whether it may run", How: "curl -s http://127.0.0.1:1/report", State: fleet.StepChecked}
	s.wait("the command while it is checked", func(all []fleet.Entry, now sessionStatus) bool {
		return len(all) > 0 && all[len(all)-1] == checked && now.Summary == checked.What+" "+checked.How
	})
	over()
	s.wait("that it was refused", func(all []fleet.Entry, now sessionStatus) bool {
		at := slices.IndexFunc(all, func(e fleet.Entry) bool { return e.What == "Ran" && e.State == fleet.StepRefused })
		return !now.InTurn && at > 0 && all[at+1].What == mayAfterAll && strings.HasSuffix(all[at+1].Text, ": /recap allow 1")
	})
}

// What a team waits for the user with is said where it happened, so that an answer stands below it.
func TestWhatATeamWaitsForIsSaidOnce(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	tw.app.teamworkRef.Store(tw)
	tw.blocked = "milestone M1 has 1 problem left"
	store := fleet.Open(t.TempDir())
	defer func() { _ = store.Close() }()
	host := &fleet.Host{Feed: fleet.NewFeed()}
	b := &bgSession{id: "one", ctx: t.Context(), store: store, errs: io.Discard, host: host, repl: &repl{app: tw.app}, talk: &liveTalk{feed: host.Feed, label: plainToolLabel}}
	waits := b.beside(fleet.Report{State: fleet.Completed, Summary: "done"})
	b.talk.saved([]llm.Message{{Role: llm.RoleUser, Content: "begin"}})
	b.showStatus(waits)
	b.talk.saved([]llm.Message{{Role: llm.RoleUser, Content: "begin"}, {Role: llm.RoleUser, Content: "leave it out"}})
	b.showStatus(waits)
	shows := func(want ...string) {
		t.Helper()
		var got []string
		changes, _ := host.Feed.Since(0)
		for _, c := range changes {
			if c.Entry != nil {
				got = append(got, strings.TrimPrefix(c.Entry.State+" ", " ")+c.Entry.Text)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("it shows %q, want %q", got, want)
		}
	}
	why := "teamwork: " + tw.blocked
	shows("begin", "no "+why, "leave it out")
	again := tw.blocked
	tw.blocked = ""
	b.showStatus(fleet.Report{State: fleet.Completed, Summary: "done"})
	shows("begin", why, "leave it out") // it is answered, and no alarm any more
	tw.blocked = again
	b.showStatus(waits)
	shows("begin", why, "leave it out", "no "+why)
}

// Why a turn ended early stands in the conversation also once the next one begins, and once alone.
func TestWhyATurnEndedEarlyStays(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	me := llm.Message{Role: llm.RoleUser, Content: "go"}
	for name, tc := range map[string]struct {
		said string
		out  agent.TurnOutcome
		want int
	}{
		"cut off":             {"half an ans", agent.TurnOutcome{Incomplete: true, Notice: "[the answer was cut off]"}, 3},
		"the model has it":    {"[the answer was cut off]", agent.TurnOutcome{Incomplete: true, Notice: "[the answer was cut off]"}, 2},
		"stopped by the user": {"half", agent.TurnOutcome{Incomplete: true, Notice: "[x]", StoppedByUser: true}, 2},
		"done":                {"all of it", agent.TurnOutcome{}, 2},
	} {
		l := &liveTalk{feed: fleet.NewFeed(), label: plainToolLabel}
		b := &bgSession{talk: l, outcome: tc.out, repl: &repl{app: tw.app, session: sessionWithHistory(t, tw.app, []llm.Message{me, {Role: llm.RoleAssistant, Content: tc.said}})}}
		b.showTurnEnd(nil)
		changes, _ := l.feed.Since(0)
		changes = slices.DeleteFunc(changes, func(c fleet.Change) bool { return c.Entry == nil })
		if len(changes) != tc.want {
			t.Errorf("%s: %d entries, want %d", name, len(changes), tc.want)
		} else if last := *changes[len(changes)-1].Entry; tc.want == 3 && (last != fleet.Entry{Kind: fleet.EntryNote, State: fleet.NoteNo, Text: "the answer was cut off"}) {
			t.Errorf("%s: %+v", name, last)
		}
	}
}

// screen is somebody who watches a session.
type screen struct {
	t      *testing.T
	feed   *fleet.Feed
	status sessionStatus
	asks   ui.PageQuestion
	all    []fleet.Entry
	pos    uint64
}

func (r *fleetRig) watch(id string) *screen {
	r.t.Helper()
	s := &screen{t: r.t, feed: fleet.NewFeed()}
	ready := make(chan struct{})
	go func() {
		if err := fleet.Watch(r.t.Context(), r.row(id), s.feed, func() { close(ready) }); err != nil && !errors.Is(err, fleet.ErrLost) && r.t.Context().Err() == nil {
			r.t.Errorf("watch: %v", err)
		}
	}()
	<-ready
	return s
}

// wait returns once ok accepts what the screen shows.
func (s *screen) wait(what string, ok func(all []fleet.Entry, now sessionStatus) bool) {
	s.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		changes, pos := s.feed.Since(s.pos)
		s.pos = pos
		for _, c := range changes {
			switch {
			case c.Cut != nil:
				s.all = s.all[:min(*c.Cut, len(s.all))]
			case c.Entry != nil && c.At == len(s.all):
				s.all = append(s.all, *c.Entry)
			case c.Entry != nil:
				s.all[c.At] = *c.Entry
			case c.Asks != nil:
				s.asks = ui.PageQuestion{}
				if err := json.Unmarshal(c.Asks, &s.asks); err != nil {
					s.t.Fatal(err)
				}
			case c.Status != nil:
				s.status = sessionStatus{}
				if err := json.Unmarshal(c.Status, &s.status); err != nil {
					s.t.Fatal(err)
				}
			}
		}
		if ok(s.all, s.status) {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("no %s; it shows %+v, %+v", what, s.all, s.status)
		}
	}
}

// Who watches a session sees the message, the steps and the answer as they come, and what is
// sent meanwhile is read before the next step.
func TestASessionIsSeenWhileItWorks(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("steps=1 look at it")
	r.waitAsked("look at it")
	s := r.watch(id)
	me := fleet.Entry{Kind: fleet.EntryMe, Text: "steps=1 look at it"}
	s.wait("message", func(all []fleet.Entry, now sessionStatus) bool {
		return slices.Equal(all, []fleet.Entry{me}) && now.InTurn && now.State == fleet.Working && now.Since > 0
	})
	if err := r.s.store.Send(t.Context(), id, fleet.Message{Text: "and the other one"}); err != nil {
		t.Fatal(err)
	}
	if waiting, err := r.s.store.Pending(t.Context(), id); err != nil || !slices.Equal(waiting, []string{"and the other one"}) {
		t.Errorf("waiting: %q, %v", waiting, err)
	}
	release()
	want := []fleet.Entry{me, {Kind: fleet.EntryStep, What: "Read", How: "a.txt"}, {Kind: fleet.EntryMe, Text: "and the other one"}, {Kind: fleet.EntryText, Text: "Did: and the other one"}}
	s.wait("answer", func(all []fleet.Entry, now sessionStatus) bool {
		// Then kode has the model go on with the work, and that answer comes too.
		return len(all) == len(want)+1 && strings.HasPrefix(all[1].How, "a.txt") && all[1].State == "" && slices.Equal(all[2:4], want[2:]) && now.State == fleet.Completed && !now.InTurn && now.Since == 0
	})
	if n := len(r.model.requests("look at it")); n != 1 {
		t.Errorf("the message did not come before the next step: %d requests without it", n)
	}
	r.wait(id, "the message settled", func(fleet.Session) bool {
		n, err := r.s.store.Waiting(t.Context(), id)
		return err == nil && n == 0
	})

	// A second look, after the turn, shows the same.
	again := r.watch(id)
	again.wait("saved conversation", func(all []fleet.Entry, _ sessionStatus) bool { return slices.Equal(all, s.all) })
}

func TestATurnIsInterruptedFromOutside(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	defer release()
	id := r.start("begin")
	r.waitAsked("begin")
	s := r.watch(id)
	if err := fleet.AskToInterrupt(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
	s.wait("end of the turn", func(all []fleet.Entry, now sessionStatus) bool {
		return !now.InTurn && now.State == fleet.Idle && !slices.ContainsFunc(all, func(e fleet.Entry) bool { return e.Kind == fleet.EntryFail })
	})
	if row := r.row(id); !row.Alive || row.Summary != "interrupted by you" {
		t.Errorf("the session: %+v", fmt.Sprint(row.State, row.Summary, row.Alive))
	}
}

// What is hidden is the whole of a key. Cut first, the beginning of one stood on the page.
func TestAKeyIsHiddenBeforeItsLineIsCut(t *testing.T) {
	t.Parallel()
	const key = "a-key-of-nobody-knows-what-shape-0123456789"
	clean := &eventScrubber{literals: []string{key}}
	said := ui.BashRun{Command: "echo " + strings.Repeat("x", 100) + " " + key}.ContextBlock()
	got := userEntries(llm.Message{Role: llm.RoleUser, Content: said}, clean)
	if len(got) != 1 || got[0].What != "You ran" || strings.Contains(got[0].How, key[:8]) {
		t.Errorf("the page shows %+v", got)
	}
}

// Who has answered a member through the lead sees on the page that the answer went there.
func TestAStepOfTheLeadSaysToWhomItWrote(t *testing.T) {
	t.Parallel()
	if what, how := ui.ToolDone(plainToolLabel("team_message", `{"to":"chi","kind":"","message":"iPhone first"}`)); what != "Wrote to" || how != "chi: iPhone first" {
		t.Errorf("%s %s", what, how)
	}
}
