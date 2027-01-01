package ui

import "cmp"

// findPanel is the field of ctrl+f while it is open.
type findPanel struct {
	open bool
	text []rune
	view string // what was open in the place of the conversation when it opened
}

// findKeyLocked opens the field and handles its keys. The box keeps its text meanwhile.
func (s *editSession) findKeyLocked(ev inputEvent) (handled bool) {
	e := s.editor
	switch {
	case s.transient || e.view != nil || e.agents.view == boardView || s.search != nil:
		return false
	case !e.screen.Active():
		if ev.ctrl != ctrlF || s.cursor < len(s.clusters) { // else it moves the cursor
			return false
		}
		s.notice = "ctrl+f finds in /tui fullscreen; here the terminal searches what it shows"
		s.redrawLocked(true)
		return true
	case e.find.open:
		return s.findingLocked(ev)
	case ev.ctrl != ctrlF:
		return false
	}
	e.find = findPanel{open: true, view: e.agents.view}
	e.agents.list, s.showKeys = false, false
	var foldOf func(string) (string, bool)
	if e.activity != nil {
		foldOf = e.activity.foldText
	}
	e.screen.startFind(foldOf)
	s.redrawLocked(true)
	return true
}

func (s *editSession) findingLocked(ev inputEvent) (handled bool) {
	e := s.editor
	f, by := &e.find, 0
	switch {
	case ev.kind == keyNotice || ev.kind == keyCtrlL:
		return false
	case ev.kind == keyEscape || ev.kind == keyCtrlC || ev.kind == keyCtrlD:
		*f = findPanel{}
		e.screen.endFind()
		return true
	case ev.kind == keyEnter || ev.kind == keyDown || ev.ctrl == ctrlF:
		by = 1
	case ev.kind == keyNewline || ev.kind == keyUp:
		by = -1
	default:
		was := string(f.text)
		if f.text = typedQuery(f.text, ev); string(f.text) == was {
			return true
		}
	}
	e.showFoundLocked(cmp.Or(e.screen.find(string(f.text), by), f.view))
	return true
}

// showFoundLocked shows the match that the Screen found, on the page view.
func (e *Editor) showFoundLocked(view string) {
	if p := &e.agents; p.view != view {
		if view != e.find.view {
			p.fold, _ = e.activity.foldPage(view)
		}
		p.view = view
		e.showAgentsLocked()
	}
	e.screen.showFound()
}
