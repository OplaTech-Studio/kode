package ui

import (
	"bytes"
	"io"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/crash"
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
	if paged := s.editor.screen.Active(); s.background || paged {
		go func() {
			defer crash.Recover()
			page, note := a.toggleDetails(paged)
			s.editor.openPage(allFolds, page)
			if note != "" {
				s.editor.tell(note)
			}
		}()
		return
	}
	text, note := a.detailsText(), noDetails
	if text != "" {
		text, note = a.printOnce(text)
	}
	s.printOrTellLocked(text, note)
}

// printOrTellLocked prints text above the box, or shows note under it until the
// next key. A note leaves nothing behind however often its key is pressed.
func (s *editSession) printOrTellLocked(text, note string) {
	if note != "" {
		s.notice = note
		s.redrawLocked(true)
		return
	}
	s.printAboveLocked(text)
}

// tell shows a note that goes away: on the bottom row in fullscreen, else under
// the box.
func (e *Editor) tell(note string) {
	if e.screen.Active() {
		e.screen.showToast(note)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active != nil {
		e.active.notice = note
		e.redrawActiveLocked()
	}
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
		go func() {
			defer crash.Recover()
			s.editor.screen.ToggleTodos()
		}()
		return
	}
	a := s.editor.activity
	if a == nil || s.background {
		return
	}
	s.printOrTellLocked(a.todosText())
}
