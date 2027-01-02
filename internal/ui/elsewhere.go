package ui

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"slices"
	"strings"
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
// answers to the questions of Ask. Page is all of it for another screen.
type Wait struct {
	Title string
	Ask   *AskPrompt
	Page  PageQuestion
}

// askElsewhereToo asks in the dialog and through onWait, and returns the answer
// that comes first.
func (e *Editor) askElsewhereToo(ctx context.Context, req AskPrompt) (res AskResult, err error) {
	outside, err := e.askOutside(ctx, Wait{Ask: &req, Page: PageQuestion{Title: askTitle(req), Parts: req.Questions}.Signed()}, func(ctx context.Context) (err error) {
		res, err = e.runAskSession(ctx, req)
		return err
	})
	if outside == nil {
		return res, err
	}
	res = AskResult{Answers: outside.Answers}
	(&askSession{editor: e}).printFinalSummary(res)
	return res, nil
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
func (e *Editor) canLeave() bool { return e.leavesOpen && e.onLeave != nil }

// leaves lets the user go when ev is the key for that. The dialog stays open.
// left says that ← does nothing else at the moment.
func (e *Editor) leaves(ev inputEvent, left bool) bool {
	if e.canLeave() && (ev.kind == keyCtrlD || left && ev.kind == keyLeft) {
		_ = e.onLeave() // there is no box for a notice
		return true
	}
	return false
}

// restoreReportedKeys re-enables modified-key reporting if a prompt had it on.
func (e *Editor) restoreReportedKeys() {
	e.termMu.Lock()
	if e.keysOn {
		_, _ = io.WriteString(e.out, enableKeysANSI)
	}
	e.termMu.Unlock()
}

// Redraw draws everything on a terminal that has taken the place of the one
// before, in fullscreen. What was typed before the user can see it answers no
// dialog.
func (e *Editor) Redraw() {
	e.waitForQuiet(e.dialogQuiet)
	e.screen.reenter()
	e.restoreReportedKeys()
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
	"team_spawn": "Starting", "team_message": "Writing to", "team_status": "Looking at the team", "team_result": "Checking what the team handed in", "team_shutdown": "Ending",
	"task_create": "Adding", "task_list": "Reading the board", "task_get": "Reading", "task_claim": "Taking", "task_update": "Updating", "task_complete": "Completing",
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
	"team_spawn": "Started the team", "team_message": "Wrote to", "team_status": "Looked at the team", "team_result": "Checked what the team handed in", "team_shutdown": "Ended members",
	"task_create": "Added tasks", "task_list": "Looked at the board", "task_get": "Read a task", "task_claim": "Took a task", "task_update": "Changed a task", "task_complete": "Completed a task",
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

// ConfirmText is ConfirmStart about a text, all of which has to have been on the screen.
func (p *Prompter) ConfirmText(ctx context.Context, title, question, text string) (bool, error) {
	return p.trust(ctx, &approvalDialog{
		title: title, body: indented(func(w int) []string { return proseRows(w, text) }), maxBody: maxCommandRows, whole: true, question: question,
	})
}

// ConfirmRisk is ConfirmStart about what may do harm: enter alone says no.
func (p *Prompter) ConfirmRisk(ctx context.Context, title, question string, notes ...string) (bool, error) {
	return p.trust(ctx, &approvalDialog{title: title, notes: notes, question: question, start: 1})
}

// ConfirmCommand asks whether kode may run command now, which counts only once all of it has been on
// the screen.
func (p *Prompter) ConfirmCommand(ctx context.Context, title, question, command string, notes ...string) (bool, error) {
	return p.trust(ctx, &approvalDialog{
		kind:     PageKindCommand,
		title:    title,
		about:    "Bash(" + command + ")",
		body:     indented(func(w int) []string { return commandRows(command, w, p.styles) }),
		blocks:   func() []PageBlock { return commandBlocks(command) },
		maxBody:  maxCommandRows,
		whole:    true,
		notes:    notes,
		question: question,
	})
}

// ApproveOwnCommand asks a person whether kode runs a command of its own that the model gives for
// them; means says what it does, and nothing of why the model wants it.
func (p *Prompter) ApproveOwnCommand(ctx context.Context, line, means string) (ApprovalResult, error) {
	return p.trustAtWork(ctx, &approvalDialog{
		title:    "Command of kode",
		body:     indented(func(w int) []string { return textRows(w, line) }),
		notes:    []string{means},
		question: "Run it for you?",
	})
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
