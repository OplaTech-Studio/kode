package ui

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// agentRig is a fullscreen session in a turn that runs two tasks: task-1 is
// the second call, as the calls of a step start in no particular order.
type agentRig struct {
	*fullscreenRig
	a *Activity

	mu   sync.Mutex
	acts []string // what the box asked for
	gone string   // a sub-agent that does not run any more
}

func taskCall(index int, label string) ToolCall {
	return ToolCall{Agent: "main", Label: "task: " + label, Step: 1, Index: index, Count: 2}
}

func newAgentRig(t *testing.T) *agentRig {
	t.Helper()
	r := &agentRig{fullscreenRig: newFullscreenRig(t, 90, 24)}
	r.a = NewActivity(NewRenderer(r.scr, NewStyles(true)), true, func() int { cols, _, _ := r.tty.Size(); return cols })
	r.p = NewPrompter(PrompterOptions{Editor: r.ed, Out: r.scr, Styles: NewStyles(true), Activity: r.a})
	act := func(what, name string) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.acts = append(r.acts, what)
		return name != r.gone
	}
	r.ed.mu.Lock()
	r.ed.commands = func() []SlashItem { return []SlashItem{{Name: "help"}} }
	r.ed.mu.Unlock()
	r.ed.SetAgentControl(
		func(name, text string) bool { return act("tell "+name+": "+text, name) },
		func(name string) bool { return act("stop "+name, name) },
	)
	_, _ = io.WriteString(r.scr, "what kode said\n")
	r.a.Thinking(1)
	r.a.Start(taskCall(0, "Read path"))
	r.a.Start(taskCall(1, "Write path"))
	r.a.SubagentStart(taskCall(1, "Write path"), "task-1", "check the write path", false)
	r.a.SubagentStart(taskCall(0, "Read path"), "task-2", "check the read path", false)
	r.waitText(t, "↓ for sub-agents")
	return r
}

func (r *agentRig) asked() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.acts)
}

func (r *fullscreenRig) waitGone(t *testing.T, text string) {
	t.Helper()
	r.waitScreen(t, "no "+text, func(rows []string) bool { return !strings.Contains(strings.Join(rows, "\n"), text) })
}

const down, up, esc = "\x1b[B", "\x1b[A", "\x1b"

func TestTheUserOpensASubagentAndTellsIt(t *testing.T) {
	t.Parallel()
	r := newAgentRig(t)
	r.typeKeys(t, down)
	rows := r.waitScreen(t, "the list", shows("x to stop"))
	list := strings.Join(rows, "\n")
	if i, j := strings.Index(list, "❯ Task(Read path)"), strings.Index(list, "  Task(Write path)"); i < 0 || j < i {
		t.Fatalf("want both tasks in call order, the first highlighted:\n%s", list)
	}
	r.typeKeys(t, "\r")
	r.waitText(t, "check the read path")
	r.waitGone(t, "what kode said")
	r.tty.resize(40, 24)
	r.scr.resized()
	r.waitText(t, "esc back to kode")
	r.tty.resize(90, 24)
	r.scr.resized()

	r.a.SubagentSaid("task-2", "Reading **the** proxy.")
	read := ToolCall{Agent: "task-2", Label: "read_file proxy.go", Step: 1, Count: 1}
	r.a.Start(read)
	r.waitText(t, "Read(proxy.go)")
	r.a.Done(read, "12 lines", false)
	r.waitText(t, "12 lines")
	r.typeKeys(t, "only the tests\r")
	r.waitText(t, "> only the tests")
	r.waitText(t, "Message task-2") // the box is empty again
	if got := r.asked(); !slices.Equal(got, []string{"tell task-2: only the tests"}) {
		t.Errorf("the box asked for %q", got)
	}
	if n := len(r.ed.TakeSendNow()); n != 0 || r.queued() != 0 {
		t.Error("the message went to kode too")
	}

	r.a.Info("kode went on") // behind the page
	r.waitGone(t, "kode went on")
	r.typeKeys(t, esc)
	r.waitText(t, "kode went on")
	r.waitText(t, "what kode said")
	r.waitGone(t, "Reading the proxy.")
}

func (r *agentRig) queued() int {
	r.ed.mu.Lock()
	defer r.ed.mu.Unlock()
	return len(r.ed.queue)
}

func TestTheUserStopsTheHighlightedSubagent(t *testing.T) {
	t.Parallel()
	r := newAgentRig(t)
	r.typeKeys(t, down+down+"x")
	r.settle(t)
	if got := r.asked(); !slices.Equal(got, []string{"stop task-1"}) {
		t.Fatalf("the box asked for %q", got)
	}
	r.a.SubagentEnd("task-1", "", "Stopped by you")
	r.waitText(t, "Stopped by you")
	r.gone = "task-1"
	r.typeKeys(t, "x")
	r.waitText(t, "task-1 has ended already")
	r.typeKeys(t, up+up+"x") // on kode, x is a letter
	r.waitText(t, "> x")
	r.waitGone(t, "enter to open")
	if got := r.asked(); len(got) != 2 {
		t.Errorf("the box asked for %q", got)
	}
}

func TestMessageToAnEndedSubagentStaysInTheBox(t *testing.T) {
	t.Parallel()
	r := newAgentRig(t)
	r.gone = "task-2"
	r.a.SubagentEnd("task-2", "all fine", "")
	r.typeKeys(t, down+up+"\r") // the list opens on one that runs
	r.waitText(t, "check the read path")
	r.waitText(t, "task-2 has ended")
	r.typeKeys(t, "and then?\r")
	r.waitText(t, "not sent, as task-2 has ended · esc takes the text to kode")
	r.waitText(t, "> and then?")
	r.typeKeys(t, "\x15/help\r") // a command is for kode, where its output shows
	r.waitText(t, "what kode said")
	if r.queued() != 1 {
		t.Error("the command was not queued")
	}
}

// A dialog holds the output lock until the user answers it; a task in the
// background has to go on meanwhile.
func TestABackgroundSubagentDoesNotWaitForADialog(t *testing.T) {
	t.Parallel()
	a := NewActivity(NewRenderer(io.Discard, NewStyles(true)), false, nil)
	release := a.hold("main")
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.SubagentStart(taskCall(0, "Slow check"), "task-1", "look", true)
		call := ToolCall{Agent: "task-1", Label: "read_file a.go", Step: 1, Count: 1}
		a.Start(call)
		a.SubagentTokens("task-1", 10)
		a.SubagentSaid("task-1", "reading")
		a.Done(call, "", false)
		a.SubagentEnd("task-1", "fine", "")
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Error("it waits for the dialog")
	}
	release()
}

func TestTheRowOfAnAgentSaysWhatItWrites(t *testing.T) {
	t.Parallel()
	a := NewActivity(NewRenderer(io.Discard, NewStyles(true)), false, nil)
	a.SubagentStart(taskCall(0, "Write it"), "task-1", "write", true)
	a.SubagentWriting("task-1", "write_file", 30<<10)
	if got := a.agentRows()[0].doing; got != "Writing a file… 30 KB" {
		t.Errorf("while it writes: %q", got)
	}
	call := ToolCall{Agent: "task-1", Label: "write_file a.go", Step: 1, Count: 1}
	a.Start(call)
	a.Done(call, "", false)
	if got := a.agentRows()[0].doing; got != "thinking" {
		t.Errorf("afterwards: %q", got)
	}
}

func TestTokensOfARunningSubagentAreCountedWhileItIsDrawn(t *testing.T) {
	t.Parallel()
	r := newAgentRig(t)
	for i := range 60 { // the spinner draws meanwhile, and the race detector watches
		r.a.SubagentTokens("task-1", i)
		time.Sleep(5 * time.Millisecond)
	}
	r.waitText(t, "59 tokens")
}

// The question of an agent must be read and answered wherever the user looks.
func TestAQuestionShowsOverTheConversationOfASubagent(t *testing.T) {
	t.Parallel()
	r := newAgentRig(t)
	r.typeKeys(t, down+"\r")
	r.waitText(t, "check the read path")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = r.p.ApproveShell(r.ctx, ShellPrompt{AgentName: "task-1", Command: "make all"})
	}()
	r.waitText(t, "make all")
	r.waitText(t, "Do you want to proceed?")
	r.waitGone(t, "check the read path")
	refuse(t, r.fullscreenRig, done)
	r.waitText(t, "check the read path")
	r.waitText(t, "Message task-2")
}

func TestConversationsSurviveAResizeAndLeavingFullscreen(t *testing.T) {
	t.Parallel()
	r := newAgentRig(t)
	r.a.SubagentSaid("task-2", strings.Repeat("many words ", 12))
	r.typeKeys(t, down+"\r")
	r.waitText(t, "check the read path")
	r.tty.resize(50, 20)
	r.scr.resized()
	r.waitText(t, "many words")
	if err := r.ed.SetFullscreen(r.ctx, false); err != nil {
		t.Fatal(err)
	}
	printed := r.buf.String()
	if printed = printed[strings.LastIndex(printed, "\x1b[?1049l"):]; !strings.Contains(printed, "what kode said") || strings.Contains(printed, "many words") {
		t.Errorf("leaving fullscreen printed %q, want kode's conversation", printed)
	}
}

func TestABackgroundSubagentIsListedAndHasNoBlock(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 90, 20)
	a := NewActivity(NewRenderer(r.scr, NewStyles(true)), true, func() int { return 90 })
	NewPrompter(PrompterOptions{Editor: r.ed, Out: r.scr, Styles: NewStyles(true), Activity: a})
	r.ed.SetAgentControl(func(string, string) bool { return true }, func(string) bool { return true })
	r.readLine() // no turn runs
	r.waitPrompt(t)
	a.SubagentStart(taskCall(0, "Slow check"), "task-1", "look", true)
	call := ToolCall{Agent: "task-1", Label: "read_file a.go", Step: 1, Count: 1}
	a.Start(call)
	if got := strings.Join(frame(r.scr, r.buf), "\n"); strings.Contains(got, "waiting for") || strings.Contains(got, "Slow check") {
		t.Fatalf("a background task draws a block:\n%s", got)
	}
	r.waitText(t, "↓ for sub-agents")
	r.typeKeys(t, down)
	r.waitText(t, "❯ Task(Slow check)  Read(a.go)")
	a.Done(call, "", false)
	a.SubagentEnd("task-1", "fine", "")
	r.waitText(t, "done · 1 tool use")
	r.typeKeys(t, esc)
	r.waitGone(t, "for sub-agents")

	// Resumed, its conversation goes on and its totals start again.
	a.SubagentStart(taskCall(0, "Slow check"), "task-1", "now the tests", true)
	r.typeKeys(t, down+"\r")
	r.waitText(t, "> look")
	r.waitText(t, "> now the tests")
	r.waitText(t, "0 tool uses")
}

func TestOnlyTheLatestEndedSubagentsAreKept(t *testing.T) {
	t.Parallel()
	a := NewActivity(NewRenderer(io.Discard, NewStyles(true)), false, nil)
	a.SubagentStart(taskCall(0, "long"), "task-0", "p", true)
	for i := range maxEndedRuns + 3 {
		name := fmt.Sprintf("task-%d", i+1)
		a.SubagentStart(taskCall(0, name), name, "p", true)
		a.SubagentEnd(name, "", "")
	}
	rows := a.agentRows()
	if len(rows) != maxEndedRuns+1 || rows[0].name != "task-0" || !rows[0].running || rows[1].name != "task-4" {
		t.Errorf("kept %+v", rows)
	}
	for range maxRunItems + 5 {
		a.SubagentSaid("task-0", "word")
	}
	if text := a.runText("task-0"); !strings.Contains(text, "… 6 earlier entries") || a.runText("task-1") != "" {
		t.Errorf("a long conversation is not cut:\n%.200s", text)
	}
}

func TestTheListShowsWhoWorksAndForHowLong(t *testing.T) {
	t.Parallel()
	a := NewActivity(NewRenderer(io.Discard, NewStyles(true)), false, nil)
	now := time.Now()
	a.now = func() time.Time { return now }
	for _, name := range []string{"fresh", "rested", "busy"} {
		a.SubagentStart(taskCall(0, name), name, "p", true)
	}
	call := ToolCall{Agent: "rested", Label: "read_file a.go", Step: 1, Count: 1}
	a.Start(call)
	now = now.Add(5 * time.Second)
	a.Done(call, "", false)
	a.SubagentIdle("fresh")
	a.SubagentIdle("rested")
	now = now.Add(40 * time.Minute)
	var got []string
	for _, r := range a.agentRows() {
		got = append(got, r.name+": "+r.status)
	}
	want := []string{"busy: thinking for 40m 5s · 0 tool uses · 40m 5s", "fresh: idle", "rested: idle · 1 tool use · 5s"}
	if !slices.Equal(got, want) {
		t.Errorf("the list is %q, want %q", got, want)
	}
}

// /rc is what the README has the user type. It had no row in the menu, as if there were no such command.
func TestTheMenuFindsACommandByItsSecondName(t *testing.T) {
	t.Parallel()
	all := []SlashItem{{Name: "recap", Description: "what happened"}, {Name: "remote-control", Description: "go on from your phone (also /rc)"}}
	if got := matchSlashItems(all, "rc"); len(got) != 1 || got[0].Name != "remote-control" {
		t.Errorf("/rc finds %+v", got)
	}
}
