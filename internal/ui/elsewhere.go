package ui

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// This file is for a session whose user may be somewhere else than at its
// terminal: it is drawn anew for a terminal that attaches, tells what it waits
// for, and takes answers from outside.

// SessionScreen is a terminal that shows a session of another process.
type SessionScreen struct {
	Out io.Writer
	on  bool // it shows the alternate screen
}

func (s *SessionScreen) Write(p []byte) (int, error) {
	enters, leaves := bytes.LastIndex(p, []byte(altScreenOn)), bytes.LastIndex(p, []byte(altScreenOff))
	if enters != leaves { // there is one of them
		s.on = enters > leaves
	}
	return s.Out.Write(p)
}

// Leave undoes what the session set up. One that ended did that itself, and what
// it printed then stays.
func (s *SessionScreen) Leave() {
	if s.on {
		_, _ = io.WriteString(s.Out, disableKeysANSI+leaveAltScreen)
	}
}

// Wait is what the agent cannot go on without: an approval, named by Title, or
// answers to the questions of Ask.
type Wait struct {
	Title string
	Ask   *AskPrompt
}

// waitsForApproval tells onWait about an approval until the func it returns runs.
func (e *Editor) waitsForApproval(title string) (done func()) {
	if e.onWait == nil {
		return func() { /* nobody is told of the wait */ }
	}
	_, done = e.onWait(Wait{Title: title})
	return done
}

// askElsewhereToo asks in the dialog and through onWait, and returns the answer
// that comes first.
func (e *Editor) askElsewhereToo(ctx context.Context, req AskPrompt) (AskResult, error) {
	answers, done := e.onWait(Wait{Ask: &req})
	defer done()
	asking, stop := context.WithCancel(ctx)
	defer stop()
	from := make(chan AskResult, 1)
	var looking sync.WaitGroup
	looking.Go(func() {
		defer crash.Recover()
		select {
		case res := <-answers:
			from <- res
			stop()
		case <-asking.Done():
		}
	})
	res, err := e.runAskSession(asking, req)
	stop()
	looking.Wait() // an answer that was taken counts
	select {
	case res = <-from:
		(&askSession{editor: e}).printFinalSummary(res)
		return res, nil
	default:
		return res, err
	}
}

// reportKeys has the terminal report modified keys until the func it returns
// runs.
func (e *Editor) reportKeys() (stop func()) {
	set := func(on bool, seq string) {
		e.termMu.Lock()
		defer e.termMu.Unlock()
		e.keysOn = on
		_, _ = io.WriteString(e.out, seq)
	}
	set(true, enableKeysANSI)
	return func() {
		seq := disableKeysANSI
		if e.screen.Active() {
			seq += keepShiftEnter
		}
		set(false, seq)
	}
}

// canLeave reports whether the user can go while a dialog is open, as the session
// is in the background.
func (e *Editor) canLeave() bool { return e.onWait != nil && e.onLeave != nil }

// leaves lets the user go when ev is the key for that. The dialog stays open.
// left says that ← does nothing else at the moment.
func (e *Editor) leaves(ev inputEvent, left bool) bool {
	if e.canLeave() && (ev.kind == keyCtrlD || left && ev.kind == keyLeft) {
		_ = e.onLeave() // there is no box for a notice
		return true
	}
	return false
}

// Redraw draws everything on a terminal that has taken the place of the one
// before, in fullscreen. What was typed before the user can see it answers no
// dialog.
func (e *Editor) Redraw() {
	e.waitForQuiet(e.dialogQuiet)
	e.screen.reenter()
	e.termMu.Lock()
	if e.keysOn {
		_, _ = io.WriteString(e.out, enableKeysANSI)
	}
	e.termMu.Unlock()
	e.screen.resized()
}

// Resized draws everything at the new size of the terminal.
func (e *Editor) Resized() { e.screen.resized() }

func (s *Screen) reenter() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.on {
		_, _ = io.WriteString(s.out, enterAltScreen+s.hoverOnLocked())
		s.sendImagesLocked()
	}
}

// Queued reports whether a message that waits for the end of the turn matches.
func (e *Editor) Queued(match func(text string) bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.ContainsFunc(e.queue, func(q queuedLine) bool { return !q.bash && !q.eof && match(q.text) })
}

// Lend gives run the terminal in raw mode, out of fullscreen, with a func that
// reads what is typed until its context ends. Nothing that was typed is lost:
// what run does not read is there for the editor.
func (e *Editor) Lend(run func(read func(ctx context.Context, p []byte) (int, error)) error) error {
	e.lockInput()
	defer e.unlockInput()
	defer e.screen.pause()()
	restore, err := e.tty.MakeRaw()
	if err != nil {
		return err
	}
	defer restore()
	return run(func(ctx context.Context, p []byte) (int, error) {
		e.src.ctx = ctx
		return e.bufIn.Read(p)
	})
}

// toolVerbs say what kode does while a tool runs.
var toolVerbs = map[string]string{
	"read_file": "Reading", "list_dir": "Listing", "glob": "Finding", "grep": "Searching", "semantic_search": "Searching",
	"read_outline": "Reading", "edit_file": "Editing", "write_file": "Writing", "notebook_edit": "Editing", "delete_file": "Deleting", "move_file": "Moving",
	"lsp_edit": "Refactoring", "bash": "Running", "bash_output": "Waiting for", "explore_codebase": "Exploring", "task": "Delegating",
	"web_fetch": "Fetching", "web_search": "Searching the web for", "todo_write": "Planning", "artifact_write": "Writing", "skill": "Using",
}

// ToolSummary says in a few words what a tool call does, given its label.
func ToolSummary(label string) string {
	name, target := splitToolLabel(label)
	if verb := toolVerbs[name]; verb != "" {
		return strings.TrimSpace(verb + " " + target)
	}
	return strings.TrimSpace(toolDisplayName(name) + " " + target)
}

// toolPast is what a tool did, for a list of steps.
var toolPast = map[string]string{
	"read_file": "Read", "read_outline": "Read", "list_dir": "Listed", "glob": "Searched", "grep": "Searched", "semantic_search": "Searched",
	"edit_file": "Edited", "notebook_edit": "Edited", "lsp_edit": "Edited", "write_file": "Wrote", "artifact_write": "Wrote", "delete_file": "Deleted", "move_file": "Moved",
	"bash": "Ran", "bash_output": "Waited", "bash_kill": "Stopped", "terminal_start": "Ran", "terminal_type": "Typed", "explore_codebase": "Agent", "task": "Agent",
	"web_fetch": "Fetched", "web_search": "Searched", "todo_write": "Planned", "skill": "Used", "ask_user": "Asked", "plan_submit": "Planned",
}

// ToolDone says what a tool call did and on what, given its label.
func ToolDone(label string) (what, how string) {
	name, target := splitToolLabel(label)
	return cmp.Or(toolPast[name], toolDisplayName(name)), target
}

// PlainMarkdownLine is the first line of text that says something, without the
// marks of Markdown.
func PlainMarkdownLine(text string) string {
	for line := range strings.Lines(text) {
		line = strings.NewReplacer("**", "", "__", "", "`", "").Replace(line)
		if line = strings.TrimSpace(strings.TrimLeft(line, "#>*-+ \t")); line != "" {
			return line
		}
	}
	return ""
}

// ConfirmStart asks whether to start something that then goes on without the
// user; notes say what that means.
func (p *Prompter) ConfirmStart(ctx context.Context, title, question string, notes ...string) (bool, error) {
	return p.trust(ctx, &approvalDialog{title: title, notes: notes, question: question})
}

// ConfirmRisk is ConfirmStart about what may do harm: enter alone says no.
func (p *Prompter) ConfirmRisk(ctx context.Context, title, question string, notes ...string) (bool, error) {
	return p.trust(ctx, &approvalDialog{title: title, notes: notes, question: question, start: 1})
}

// ConfirmList is ConfirmStart about a list of things.
func (p *Prompter) ConfirmList(ctx context.Context, title, question string, items []string, note string) (bool, error) {
	return p.trust(ctx, &approvalDialog{
		title:    title,
		body:     indented(func(w int) []string { return textRows(w, items...) }),
		notes:    []string{note},
		question: question,
	})
}
