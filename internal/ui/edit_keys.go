package ui

import (
	"io"
	"strings"
	"time"
)

// handleEventLocked acts on one key or paste. done says that the read of the box
// is over, with the line that was sent or the reason why there is none.
func (s *editSession) handleEventLocked(ev inputEvent) (done bool, line string, err error) {
	if ev.kind == keyText && ev.text == "" && ev.ctrl == 0 {
		return false, "", nil // the wheel or a resize, which means nothing here
	}
	s.editor.pet.keyPressed()
	if s.suggestionKeyLocked(ev) || s.agentKeyLocked(ev) {
		return false, "", nil
	}
	if ev.kind != keyEscape {
		s.lastEmptyEsc = time.Time{}
	}
	s.notice = ""
	if s.modeKeyLocked(&ev) {
		return false, "", nil
	}
	switch ev.kind {
	case keyCtrlD:
		return s.ctrlDLocked()
	case keyCtrlC:
		return s.ctrlCLocked()
	case keyEscape:
		return s.escapeLocked()
	case keyEnter:
		return s.enterLocked()
	}
	if !s.editKeyLocked(ev) && !s.moveKeyLocked(ev) {
		s.viewKeyLocked(ev)
	}
	return false, "", nil
}

// modeKeyLocked is for the keys that a mode of the box takes before they are
// text: the search of the history, the list of keys and bash mode.
func (s *editSession) modeKeyLocked(ev *inputEvent) (handled bool) {
	if s.search != nil || ev.kind == keyCtrlR && !s.transient {
		if s.handleSearchKey(*ev) {
			return true
		}
	}
	return s.keyListKeyLocked(*ev) || s.bashMarkerLocked(ev)
}

// keyListKeyLocked opens the list of keys at a "?" in an empty box. The next key
// closes it, and does nothing else when it is esc or another "?".
func (s *editSession) keyListKeyLocked(ev inputEvent) (handled bool) {
	question := ev.kind == keyText && ev.text == "?"
	switch {
	case s.showKeys:
		s.showKeys = false
		s.lastEmptyEsc = time.Time{}
		if ev.kind != keyEscape && !question {
			return false
		}
	case question && len(s.clusters) == 0 && !s.transient && !s.bash:
		s.showKeys = true
	default:
		return false
	}
	s.redrawLocked(true)
	return true
}

// bashMarkerLocked switches an empty box to bash mode at a "!" typed or pasted
// first; the "!" becomes the marker, not text. What follows it stays in ev.
func (s *editSession) bashMarkerLocked(ev *inputEvent) (handled bool) {
	if ev.kind != keyText && ev.kind != keyPaste || s.transient || s.bash ||
		len(s.clusters) > 0 || len(s.pastes) > 0 || !strings.HasPrefix(ev.text, BashPrefix) {
		return false
	}
	s.bash = true
	ev.text = ev.text[len(BashPrefix):]
	s.resetMenu()
	if ev.text != "" {
		return false
	}
	s.redrawLocked(true)
	return true
}

// ctrlDLocked ends the input in an empty box and deletes forward in another.
func (s *editSession) ctrlDLocked() (done bool, line string, err error) {
	switch {
	case len(s.clusters) > 0:
		s.deleteLocked()
		return false, "", nil
	case s.background:
		// Ends the session once the turn is over, as before the box took keys
		// during a turn.
		s.editor.enqueueLocked(queuedLine{eof: true})
		return false, "", nil
	}
	s.abandonLocked()
	return true, "", io.EOF
}

// ctrlCLocked clears a box with something in it, and interrupts from an empty
// one.
func (s *editSession) ctrlCLocked() (done bool, line string, err error) {
	switch {
	case !s.transient && (len(s.clusters) > 0 || s.bash):
		// Everything typed goes, the pastes and images behind its placeholders
		// included, and bash mode with it. A queued message taken back for
		// editing is dropped.
		s.clearLocked()
		s.redrawLocked(false)
		return false, "", nil
	case s.background:
		return false, "", nil
	}
	s.abandonLocked()
	return true, "", ErrInputInterrupted
}

// enterLocked sends the line, or does what enter means where the cursor is.
func (s *editSession) enterLocked() (done bool, line string, err error) {
	switch {
	case s.continuesLocked():
		// "\" right before the cursor turns Enter into a line break, which
		// works in every terminal, tmux included.
		s.clusters[s.cursor-1] = "\n"
		s.recombineAroundCursor()
		s.redrawLocked(true)
		return false, "", nil
	case !s.transient && len(s.pastes) == 0 && strings.TrimSpace(strings.Join(s.clusters, "")) == "":
		// An empty main prompt ignores Enter instead of leaving a bare "> "
		// row in the scrollback; transient prompts still accept an empty answer.
		return false, "", nil
	case s.acceptFileLocked(), !s.completeCommandLocked():
		return false, "", nil
	case s.background:
		s.queueLocked()
		s.redrawLocked(true)
		return false, "", nil
	}
	return true, s.submitLocked(), nil
}

// completeCommandLocked puts the highlighted command of an open "/" menu into the
// box, unless the typed name already is one ("/re" runs /resume, "/cost" runs
// /cost). A name that only contains the text ("/a" in /clear) counts only when
// picked with up or down; otherwise the line is sent as typed. It reports false
// for a bare "/", which picks nothing: the first row is /clear.
func (s *editSession) completeCommandLocked() (send bool) {
	matches := s.activeMenuItems()
	if len(matches) == 0 {
		return true
	}
	text := strings.Join(s.clusters, "")
	if text == "/" {
		return false
	}
	if _, exact := s.exactCommand(text[1:]); exact {
		return true
	}
	hl := matches[s.menuAt(len(matches))]
	if s.menuMoved || strings.HasPrefix(strings.ToLower(hl.Name), strings.ToLower(text[1:])) {
		s.setText("/"+hl.Name, -1)
	}
	return true
}

// menuAt is the highlighted row of a menu with n rows.
func (s *editSession) menuAt(n int) int { return min(max(0, s.menuIndex), n-1) }

// acceptFileLocked puts the highlighted file of an open "@" menu into the box.
func (s *editSession) acceptFileLocked() bool {
	files, span := s.activeFileMenuItems()
	if len(files) == 0 {
		return false
	}
	s.acceptFileMentionLocked(span, files[s.menuAt(len(files))])
	s.redrawLocked(true)
	return true
}

// editKeyLocked is for the keys that change the text.
func (s *editSession) editKeyLocked(ev inputEvent) (handled bool) {
	switch ev.kind {
	case keyText:
		s.typeLocked(ev.text)
	case keyPaste:
		s.typeLocked(s.collapsePasteLocked(ev.text))
	case keyImage:
		s.attachImageLocked(ev.image)
		s.editedLocked()
	case keyNewline:
		if !s.transient {
			s.insertText("\n")
			s.redrawLocked(true)
		}
	case keyBackspace:
		s.backspaceLocked()
	case keyDelete:
		s.deleteLocked()
	case keyCtrlU:
		if s.cursor > 0 {
			s.setText(strings.Join(s.clusters[s.cursor:], ""), 0)
			s.editedLocked()
		}
	case keyCtrlK:
		if s.cursor < len(s.clusters) {
			s.setText(strings.Join(s.clusters[:s.cursor], ""), s.cursor)
			s.editedLocked()
		}
	case keyCtrlW:
		s.deletePrevWord()
		s.editedLocked()
	default:
		return false
	}
	return true
}

// editedLocked shows the box after a change of its text.
func (s *editSession) editedLocked() {
	s.resetMenu()
	s.redrawLocked(true)
}

func (s *editSession) typeLocked(text string) {
	if text != "" {
		s.insertText(text)
		s.editedLocked()
	}
}

// backspaceLocked deletes before the cursor, and leaves bash mode in an empty
// box.
func (s *editSession) backspaceLocked() {
	switch {
	case s.bash && len(s.clusters) == 0:
		s.bash = false
		s.redrawLocked(true)
	case s.cursor > 0:
		s.cursor--
		s.deleteLocked()
	}
}

// deleteLocked deletes the cluster at the cursor.
func (s *editSession) deleteLocked() {
	if s.cursor >= len(s.clusters) {
		return
	}
	removed := s.clusters[s.cursor]
	s.clusters = append(s.clusters[:s.cursor], s.clusters[s.cursor+1:]...)
	s.byteLen -= len(removed)
	s.recombineAroundCursor()
	s.editedLocked()
}

// moveKeyLocked is for the keys that move the cursor or the highlight.
func (s *editSession) moveKeyLocked(ev inputEvent) (handled bool) {
	switch ev.kind {
	case keyLeft:
		s.moveCursorLocked(max(0, s.cursor-1))
	case keyRight:
		s.moveCursorLocked(min(len(s.clusters), s.cursor+1))
	case keyHome:
		s.moveCursorLocked(0)
	case keyEnd:
		s.moveCursorLocked(len(s.clusters))
	case keyUp:
		s.stepLocked(-1)
	case keyDown:
		s.stepLocked(1)
	case keyTab:
		s.tabLocked()
	default:
		return false
	}
	return true
}

func (s *editSession) moveCursorLocked(to int) {
	if to != s.cursor {
		s.cursor = to
		s.redrawLocked(true)
	}
}

// stepLocked moves the highlight of an open menu, around its ends, or goes
// through the history when none is open.
func (s *editSession) stepLocked(by int) {
	n := len(s.activeMenuItems())
	if n == 0 {
		files, _ := s.activeFileMenuItems()
		n = len(files)
	}
	switch {
	case n == 0:
		s.navigateHistory(by)
	case by > 0:
		s.menuIndex = (s.menuIndex + 1) % n
	case s.menuIndex > 0:
		s.menuIndex--
	default:
		s.menuIndex = n - 1
	}
	s.menuMoved = s.menuMoved || n > 0
	s.redrawLocked(true)
}

// tabLocked completes what the open menu highlights. The space after a command
// closes the menu and leaves the cursor ready for arguments, whose hint is then
// drawn dim after it.
func (s *editSession) tabLocked() {
	if matches := s.activeMenuItems(); len(matches) > 0 {
		s.setText("/"+matches[s.menuAt(len(matches))].Name+" ", -1)
		s.editedLocked()
		return
	}
	s.acceptFileLocked()
}

// viewKeyLocked is for the keys that change what is shown around the text.
func (s *editSession) viewKeyLocked(ev inputEvent) {
	switch ev.kind {
	case keyNotice:
		s.notice = ev.text
		s.redrawLocked(true)
	case keyCtrlO:
		s.showSubagentDetailsLocked()
	case keyCtrlT:
		s.toggleTodosLocked()
	case keyCtrlX:
		if s.background && s.editor.markSendNowLocked(-1) {
			s.redrawLocked(true)
		}
	case keyCtrlL:
		s.clearScreenLocked()
	case keyShiftTab:
		s.shiftTabLocked()
	}
}

// clearScreenLocked draws the screen again. In full screen the conversation
// stays.
func (s *editSession) clearScreenLocked() {
	if s.editor.screen.Active() {
		s.editor.screen.repaint()
	} else {
		_, _ = io.WriteString(s.editor.out, "\x1b[2J\x1b[H")
		s.renderedCursorRow, s.frameRows = 0, 0
	}
	s.redrawLocked(true)
}

func (s *editSession) shiftTabLocked() {
	if s.transient || s.editor.onShiftTab == nil {
		return
	}
	if nextPrompt := s.editor.onShiftTab(); nextPrompt != "" {
		s.prompt = nextPrompt
	}
	s.redrawLocked(true)
}
