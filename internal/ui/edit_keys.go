package ui

import (
	"io"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// actOn has st act on ev, unless first, if there is one, has dealt with it. The lock is given
// back also when that panics: what puts the terminal back takes it, and would wait for ever.
func (e *Editor) actOn(st *editSession, ev inputEvent, first func(inputEvent) bool) (done bool, line string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if first != nil && first(ev) {
		return false, "", nil
	}
	return st.handleEventLocked(ev)
}

// handleEventLocked acts on one key or paste. done says that the read of the box
// is over, with the line that was sent or the reason why there is none.
func (s *editSession) handleEventLocked(ev inputEvent) (done bool, line string, err error) {
	before := s.step()
	done, line, err = s.keyLocked(ev)
	s.rememberLocked(before, ev.kind)
	return done, line, err
}

func (s *editSession) keyLocked(ev inputEvent) (done bool, line string, err error) {
	if ev.kind == keyText && ev.text == "" && ev.ctrl == 0 {
		return false, "", nil // the wheel or a resize, which means nothing here
	}
	s.editor.pet.keyPressed()
	if s.asideKeyLocked(ev) || s.findKeyLocked(ev) {
		return false, "", nil
	}
	if s.suggestionKeyLocked(ev) || s.agentKeyLocked(ev) {
		return false, "", nil
	}
	s.editor.lastNotice, s.notice = s.notice, ""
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
		if !slices.ContainsFunc(s.editor.queue, queuedLine.ends) {
			s.editor.enqueueLocked(queuedLine{eof: true})
		}
		s.redrawLocked(true)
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
		if len(s.clusters) > 0 {
			s.killLocked(0, len(s.clusters))
			s.notice = "ctrl+y puts the text back"
		}
		s.clearLocked()
		s.redrawLocked(false)
		return false, "", nil
	case s.background:
		s.interruptTurnLocked()
		return false, "", nil
	}
	s.abandonLocked()
	return true, "", ErrInputInterrupted
}

// imageMark is the placeholder of an attached image.
var imageMark = regexp.MustCompile(`\[Image #\d+\] ?`)

// withoutImages is a line of the history, which keeps no images, without their marks:
// the model would be told of a picture that nobody sends.
func withoutImages(line string) string { return imageMark.ReplaceAllString(line, "") }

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
	case !s.transient && strings.TrimSpace(strings.Join(s.clusters, "")) == "":
		// An empty main prompt ignores Enter instead of leaving a bare "> "
		// row in the scrollback; transient prompts still accept an empty answer.
		return false, "", nil
	case s.acceptFileLocked(), s.leavesLocked():
		return false, "", nil
	}
	s.completeCommandLocked()
	if s.background || s.opensPanelLocked() {
		if !s.atOnceLocked() {
			s.queueLocked()
		}
		s.redrawLocked(true)
		return false, "", nil
	}
	return true, s.submitLocked(), nil
}

// leavesLocked makes a command of the word that ends most programs in a terminal. It is
// never the reason to keep the line in the box.
func (s *editSession) leavesLocked() bool {
	word := strings.ToLower(strings.TrimSpace(strings.Join(s.clusters, "")))
	if _, ok := s.exactCommand("quit"); ok && !s.bash && (word == "exit" || word == "quit") {
		s.setText("/quit", -1)
	}
	return false
}

// completeCommandLocked puts the highlighted command of an open "/" menu into the
// box, unless the typed name already is one ("/re" runs /resume, "/cost" runs
// /cost). A name that only contains the text ("/a" in /clear) counts only when
// picked with up or down; otherwise the line is sent as typed. Under a bare "/" it is
// the highlighted one, as the keys below the menu say.
func (s *editSession) completeCommandLocked() {
	matches := s.activeMenuItems()
	if len(matches) == 0 {
		return
	}
	text := strings.Join(s.clusters, "")
	if _, exact := s.exactCommand(text[1:]); exact {
		return
	}
	hl := matches[s.menuAt(len(matches))]
	if s.menuMoved || strings.HasPrefix(strings.ToLower(hl.Name), strings.ToLower(text[1:])) {
		s.setText("/"+hl.Name, -1)
	}
}

// menuName is what the "/" menu calls m, with what it takes once its name is typed and
// where w columns have room for all of that: after a blank it stands in the box.
func (s *editSession) menuName(m SlashItem, w int) string {
	if whole := m.label(); s.typedName(m) && visibleWidth(whole) <= w {
		return whole
	}
	return m.menuLabel()
}

// typedName reports whether the box holds the name of m and nothing else.
func (s *editSession) typedName(m SlashItem) bool {
	return strings.EqualFold("/"+m.Name, strings.Join(s.clusters, ""))
}

// menuNameCols is the width of the names in the "/" menu. A command that is alone in it
// takes more than its share, as what it takes says more than its description.
func (s *editSession) menuNameCols(matches []SlashItem, cols int) int {
	nameW := slashNameCols(s.editor.commands(), SlashItem.menuLabel, min(maxSlashNameCols, cols/2))
	if len(matches) == 1 && s.typedName(matches[0]) {
		const leastDescription = 20
		if w := visibleWidth(matches[0].label()) + 2; w+leastDescription <= cols-3 {
			return max(nameW, w)
		}
	}
	return nameW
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
		if strings.HasPrefix(ev.text, " ") {
			s.leaveFolderLocked()
		}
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
	default:
		return s.killKeyLocked(ev)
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

// deleteLocked deletes the cluster at the cursor, or the whole placeholder of a
// paste or an image that it is part of.
func (s *editSession) deleteLocked() {
	if s.cursor >= len(s.clusters) {
		return
	}
	from, to := s.unitAt(s.cursor)
	removed := strings.Join(s.clusters[from:to], "")
	s.clusters, s.cursor = append(s.clusters[:from], s.clusters[to:]...), from
	s.byteLen -= len(removed)
	s.forgetPlaceholder(removed)
	s.recombineAroundCursor()
	s.editedLocked()
}

// unitAt returns the clusters from and before to that the cursor takes in one
// step at cluster i: that cluster, or the placeholder of a paste or an image that
// it is part of. A placeholder that lost a letter would lose what it stands for.
func (s *editSession) unitAt(i int) (from, to int) {
	for name := range s.placeholders() {
		for from := max(0, i-len(name)+1); from <= i && from+len(name) <= len(s.clusters); from++ {
			if s.clusters[from] == name[:1] && strings.Join(s.clusters[from:from+len(name)], "") == name {
				return from, from + len(name)
			}
		}
	}
	return i, i + 1
}

// placeholders are those of the pastes and images of this edit. They are ASCII,
// so each letter is a cluster.
func (s *editSession) placeholders() iter.Seq[string] {
	return func(yield func(string) bool) {
		for name := range s.pastes {
			if !yield(name) {
				return
			}
		}
		for _, img := range s.images {
			if !yield(img.placeholder) {
				return
			}
		}
	}
}

// forgetPlaceholder drops the paste or image behind text when that is the
// placeholder of one that is not in the box any more.
func (s *editSession) forgetPlaceholder(text string) {
	if strings.Contains(strings.Join(s.clusters, ""), text) {
		return
	}
	if _, ok := s.pastes[text]; ok {
		s.pastes = maps.Clone(s.pastes) // the history may have it too
		delete(s.pastes, text)
	}
	s.images = slices.DeleteFunc(s.images, func(img attachedImage) bool { return img.placeholder == text })
}

// moveKeyLocked is for the keys that move the cursor or the highlight.
func (s *editSession) moveKeyLocked(ev inputEvent) (handled bool) {
	switch ev.kind {
	case keyLeft:
		if s.cursor > 0 {
			from, _ := s.unitAt(s.cursor - 1)
			s.moveCursorLocked(from)
		}
	case keyRight:
		if s.cursor < len(s.clusters) {
			_, to := s.unitAt(s.cursor)
			s.moveCursorLocked(to)
		}
	case keyWordLeft:
		s.moveCursorLocked(wordBefore(s.clusters, s.cursor, s.unitAt))
	case keyWordRight:
		s.moveCursorLocked(wordAfter(s.clusters, s.cursor, s.unitAt))
	case keyHome:
		s.moveCursorLocked(s.cursorLineStart())
	case keyEnd:
		s.moveCursorLocked(s.cursorLineEnd())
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

// stepLocked moves the highlight of an open menu, around its ends. When none is open
// it moves between the rows of the text, and past them goes through the history.
func (s *editSession) stepLocked(by int) {
	n := len(s.activeMenuItems())
	if n == 0 {
		files, _ := s.activeFileMenuItems()
		n = len(files)
	}
	switch {
	case n == 0:
		if !s.moveRowLocked(by) {
			s.navigateHistory(by)
		}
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
