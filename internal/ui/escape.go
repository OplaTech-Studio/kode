package ui

import (
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// Hints of a key that does something when it is pressed once more. It does so for as
// long as the hint stands; every other key takes it away, and againFor does.
const (
	rewindHint = "press esc again to rewind (or type /rewind)"
	clearHint  = "press esc again to clear the text"
	strayHint  = "that had closed already; press esc again to stop the work"
)

// againFor is how long the hint of a key to press again stands. One that stood until the next key
// had a single Esc after minutes open the rewind.
const againFor = 8 * time.Second

// hintAgainLocked shows such a hint for a while. Any other notice stays until the next key.
func (s *editSession) hintAgainLocked() {
	hint := s.notice
	if s.again != nil {
		s.again.Stop()
	}
	if !strings.HasPrefix(hint, "press ") {
		return
	}
	e := s.editor
	s.again = time.AfterFunc(againFor, func() {
		defer crash.Recover()
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.active == s && s.notice == hint {
			s.notice = ""
			e.redrawActiveLocked()
		}
	})
}

// Repeats reports whether the last key came while hint stood under the box.
func (e *Editor) Repeats(hint string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastNotice == hint
}

// takeNoticeLocked begins the box of a prompt with what is to stand below it. What answers a key that was
// pressed while the turn came to its end stays, as no other came after it, unless it was about the turn.
func (s *editSession) takeNoticeLocked() {
	if s.editor.pendingNotice != "" || s.notice == strayHint {
		s.notice = s.editor.pendingNotice
	}
	s.editor.pendingNotice = ""
	s.hintAgainLocked()
}

// escapeLocked leaves what is open, from the inside out: bash mode, then the
// menu. Then it stops the running turn, with what is typed left in the box, or
// between turns offers to clear the box, or to rewind when it is empty.
func (s *editSession) escapeLocked() (done bool, line string, err error) {
	if s.bash {
		s.bash = false
		s.redrawLocked(true)
		return false, "", nil
	}
	if s.menuOpen() {
		s.leaveFolderLocked()
		s.menuDismissed = true
		s.redrawLocked(false)
		return false, "", nil
	}
	if s.background && s.editor.onInterrupt != nil {
		if s.editor.escapeIsStray() {
			s.notice = strayHint
			s.redrawLocked(true)
			return false, "", nil
		}
		s.interruptTurnLocked()
		return false, "", nil
	}
	if s.background || s.transient {
		return false, "", nil
	}
	s.menuDismissed = true
	hint := rewindHint
	if !s.emptyLocked() {
		hint = clearHint
	}
	switch {
	case s.editor.lastNotice != hint:
		s.notice = hint
		s.hintAgainLocked()
		s.redrawLocked(true)
		return false, "", nil
	case hint == clearHint:
		return s.ctrlCLocked()
	}
	s.abandonLocked()
	return true, "", ErrRewindRequested
}

// interruptTurnLocked stops the running turn and cancels any queued ctrl+d exit.
func (s *editSession) interruptTurnLocked() {
	if s.editor.onInterrupt == nil {
		return
	}
	// Who stops the turn stays, also when Ctrl+D came before.
	if slices.ContainsFunc(s.editor.queue, queuedLine.ends) {
		s.editor.queue = slices.DeleteFunc(s.editor.queue, queuedLine.ends)
		s.editor.pendingNotice = "kode stays open, as you stopped the turn"
	}
	s.redrawLocked(true)
	s.editor.onInterrupt()
}

// emptyLocked reports whether there is nothing in the box, not even a blank.
func (s *editSession) emptyLocked() bool {
	return len(s.clusters) == 0 && len(s.pastes) == 0 && len(s.images) == 0
}
