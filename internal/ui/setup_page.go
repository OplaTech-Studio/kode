package ui

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
)

// setupPage is the place that the setup has on the screen from its first question to its
// last: what was answered so far, and under it the question that is open. All of it is one
// block that is drawn again as a whole, so a step back takes away what no longer holds.
// Between two questions, while a key is checked, no input box is there: what is typed then
// is dropped and never ends up in a message.
type setupPage struct {
	editor *Editor
	frame  inlineFrame
	lines  []func(cols int) []string
	leave  string // what esc does at the open question
	enter  string // what Enter does while nothing is typed, "" for going on
	quiet  func() // undoes that typed keys are not echoed, nil in fullscreen
	// escaped is set when esc stopped what ran between two questions; interrupted
	// is set when Ctrl+C did.
	escaped     atomic.Bool
	interrupted atomic.Bool
}

// openSetup takes the screen for the setup until close.
func (e *Editor) openSetup() *setupPage {
	page := &setupPage{editor: e, frame: inlineFrame{out: e.out}, leave: escCancels}
	e.takeInput()
	defer e.giveInput()
	if tty, ok := e.tty.(cbreaker); ok && !e.screen.Active() {
		if restore, err := tty.MakeCbreak(); err == nil {
			page.quiet = e.untilRestored(restore)
		}
	}
	e.hideDock()
	e.setup = page
	return page
}

// close leaves what was answered in the conversation and gives the screen back.
func (s *setupPage) close() {
	s.settle()
	s.editor.takeInput()
	defer s.editor.giveInput()
	s.editor.setup = nil
	if s.quiet != nil {
		s.quiet()
	}
}

// settle prints the page for good; what is said next stands below it.
func (s *setupPage) settle() {
	if len(s.lines) == 0 {
		s.frame.erase()
		return
	}
	s.drawIn(0)
	writeLive(s.frame.out, []byte("\r\n"+showCursor), 0)
	s.lines, s.frame.rows = nil, 0
}

// say adds msg below what is on the page.
func (s *setupPage) say(style func(string) string, msg string) {
	s.lines = append(s.lines, func(cols int) []string {
		var rows []string
		for ln := range strings.SplitSeq(WrapPlainWords(TermSafe(msg), max(10, cols-3)), "\n") {
			rows = append(rows, "  "+style(ln))
		}
		return rows
	})
	s.draw()
}

// cut takes away all but the first n things said.
func (s *setupPage) cut(n int) { s.lines = s.lines[:min(n, len(s.lines))] }

// during shows what kode does while work runs.
func (s *setupPage) during(style func(string) string, what string, work func()) {
	n := len(s.lines)
	s.escaped.Store(false)
	s.interrupted.Store(false)
	s.say(style, what)
	work()
	s.cut(n)
}

// During runs work that comes between two questions, such as the check of a key, and shows
// what it is. What is typed meanwhile is dropped: it was meant for a question, and the
// input box would make a message of it.
func (p *Prompter) During(what string, work func()) {
	if !p.CanAnswer() {
		work()
		return
	}
	page := p.editor.openSetup()
	defer page.close()
	page.during(p.styles.Dim, what, work)
}

// draw shows the page without a question.
func (s *setupPage) draw() {
	_, rows, _ := s.editor.tty.Size()
	s.drawIn(rows)
}

func (s *setupPage) drawIn(rows int) {
	cols := s.editor.cols()
	s.frame.draw(s.above(cols, rows), cols)
}

// above is what the page says, in rows of cols columns: the last ones when there is room
// for no more, and all of them when room is 0.
func (s *setupPage) above(cols, room int) []string {
	var rows []string
	for _, line := range s.lines {
		rows = append(rows, line(cols)...)
	}
	if room > 0 && len(rows) > room {
		rows = rows[len(rows)-room:]
	}
	return rows
}

// withPage puts what the setup said so far above the rows of a question.
func (e *Editor) withPage(question []string, cols, termRows int) []string {
	if e.setup == nil || termRows > 0 && termRows <= len(question) {
		return question
	}
	return append(e.setup.above(cols, max(0, termRows-len(question))), question...)
}

// pageRows is how many of rows a long list leaves to what the setup said so far.
func (e *Editor) pageRows(cols, rows int) int {
	if e.setup == nil {
		return 0
	}
	return min(len(e.setup.above(cols, 0)), rows/3)
}

// questionFrame is where a list or a line prompt is drawn, and done takes it away again.
func (e *Editor) questionFrame() (f *inlineFrame, done func()) {
	if e.setup != nil {
		return &e.setup.frame, e.setup.draw
	}
	f = &inlineFrame{out: e.out}
	return f, f.erase
}

// escCancels is what the keys under a question say of esc.
const escCancels = "esc to cancel"

func (e *Editor) leaveHint() string {
	if e.setup != nil {
		return e.setup.leave
	}
	return escCancels
}

// cols is the width to lay a question out for.
func (e *Editor) cols() int {
	cols, _, err := e.tty.Size()
	if err != nil || cols <= 0 {
		return defaultTermWidth
	}
	return cols
}

// interruptFn returns the registered interrupt handler under e.mu.
func (e *Editor) interruptFn() func() {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.onInterrupt
}

// pump is what reads the keys in fullscreen while no question does. Raw mode
// sends plain 0x03 through the same key parser as kitty CSI u and xterm
// modifyOtherKeys so Ctrl+C behaves identically in every terminal.
func (e *Editor) pump(ctx context.Context) {
	if restore, err := e.rawMode(); err == nil {
		defer restore()
	}
	if e.setup == nil {
		e.pumpInput(ctx)
		return
	}
	e.src.ctx = ctx
	for ctx.Err() == nil {
		ev, err := e.readInputEvent()
		if err != nil {
			return
		}
		switch ev.kind {
		case keyCtrlZ:
			e.screen.suspend()
		case keyEscape:
			if stop := e.interruptFn(); stop != nil {
				e.setup.escaped.Store(true)
				e.setup.interrupted.Store(false)
				stop()
			}
		case keyCtrlC:
			if stop := e.interruptFn(); stop != nil {
				e.setup.escaped.Store(false)
				e.setup.interrupted.Store(true)
				stop()
			}
		}
	}
}

// drawAt is draw with the caret shown at column caret of lines[row].
func (f *inlineFrame) drawAt(lines []string, cols, row, caret int) {
	f.draw(lines, cols)
	var b bytes.Buffer
	if f.below = len(lines) - 1 - row; f.below > 0 {
		_, _ = fmt.Fprintf(&b, "\x1b[%dA", f.below)
	}
	b.WriteString("\r")
	if caret > 0 {
		_, _ = fmt.Fprintf(&b, "\x1b[%dC", caret)
	}
	b.WriteString(showCursor)
	writeLive(f.out, b.Bytes(), f.rows)
}

// setupHeader is the first line of the setup, as much of it as fits in one row.
func setupHeader(styles Styles) func(cols int) []string {
	return func(cols int) []string {
		const name, about = "kode setup", " — which model kode talks to; /provider adds more later"
		row := styles.Accent(name)
		if visibleWidth(name+about) < cols {
			row += styles.Dim(about)
		}
		return []string{row}
	}
}
