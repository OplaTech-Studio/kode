package ui

import "time"

// escapeLocked leaves what is open, from the inside out: bash mode, then the
// menu. In the empty box it stops the running turn, or between turns offers to
// rewind.
func (s *editSession) escapeLocked() (done bool, line string, err error) {
	if s.bash {
		s.bash = false
		s.lastEmptyEsc = time.Time{}
		s.redrawLocked(true)
		return false, "", nil
	}
	if s.menuOpen() {
		s.menuDismissed = true
		s.lastEmptyEsc = time.Time{}
		s.redrawLocked(false)
		return false, "", nil
	}
	empty := !s.transient && len(s.clusters) == 0 && len(s.pastes) == 0 && len(s.images) == 0
	if empty && s.background && s.editor.onInterrupt != nil {
		s.editor.onInterrupt()
		return false, "", nil
	}
	if empty && !s.background {
		now := s.editor.now()
		if !s.lastEmptyEsc.IsZero() && now.Sub(s.lastEmptyEsc) <= doubleEscRewindWindow {
			s.lastEmptyEsc = time.Time{}
			s.abandonLocked()
			return true, "", ErrRewindRequested
		}
		s.lastEmptyEsc = now
		s.notice = "press esc again to rewind (or type /rewind)"
		s.redrawLocked(true)
		return false, "", nil
	}
	s.lastEmptyEsc = time.Time{}
	if !s.menuDismissed {
		s.menuDismissed = true
		s.redrawLocked(false)
	}
	return false, "", nil
}
