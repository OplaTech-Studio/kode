package ui

import (
	"bytes"
	"io"
	"strings"
)

// showSubagentDetailsLocked answers ctrl+o. In fullscreen, or while a turn
// runs, the Activity owns the output and does it on its own goroutine, since
// it takes the output lock a waiting dialog may hold. At a classic prompt the
// input box gives way to the details printed above it, then comes back.
func (s *editSession) showSubagentDetailsLocked() {
	a := s.editor.activity
	if a == nil || s.transient {
		return
	}
	if s.background || s.editor.screen.Active() {
		go a.toggleDetails()
		return
	}
	s.printAboveLocked(a.detailsText())
}

// printAboveLocked puts text and a blank line where the classic input box is,
// and the box under it.
func (s *editSession) printAboveLocked(text string) {
	var frame bytes.Buffer
	s.moveToTopLocked(&frame, s.cols())
	frame.WriteString("\r\x1b[J")
	frame.WriteString(strings.ReplaceAll(text+"\n", "\n", "\r\n"))
	s.emitLocked(frame.Bytes(), frame.Len(), 0, 0)
	s.renderedCursorRow, s.frameRows = 0, 0
	s.redrawLocked(true)
}

// printAbove prints text and a blank line above the input box while kode waits
// for the user there. It reports false when it does not, so that text can go
// to the output.
func (e *Editor) printAbove(text string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.active
	if s == nil || s.done || s.background {
		return false
	}
	if e.screen.Active() {
		markBlock(e.out, false)
		_, _ = io.WriteString(e.out, text+"\n")
		return true
	}
	s.printAboveLocked(text)
	return true
}

// toggleTodosLocked answers ctrl+t: in fullscreen it toggles the pinned
// checklist above the input box; at a classic prompt it prints the checklist
// above the box and redraws it.
func (s *editSession) toggleTodosLocked() {
	if s.transient {
		return
	}
	if s.editor.screen.Active() {
		go s.editor.screen.ToggleTodos()
		return
	}
	a := s.editor.activity
	if a == nil || s.background {
		return
	}
	s.printAboveLocked(a.todosText())
}
