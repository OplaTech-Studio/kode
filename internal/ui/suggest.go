package ui

import (
	"context"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// suggestion is the message the user is expected to send next. It is drawn dim in
// the empty input box, where tab or → takes it and any typing drops it.
type suggestion struct {
	text string
	stop context.CancelFunc // ends the request it comes from; nil without one
}

// Suggest has ask work out the user's next message in the background and offers
// it in the input box; ask returns "" for none. Its context ends once the user
// types or sends something, and what it returns after that is dropped. With text
// already in the box, or a message queued, ask is not called.
func (e *Editor) Suggest(ctx context.Context, ask func(context.Context) string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dropSuggestionLocked()
	if d := e.draft; len(e.queue) > 0 || d != nil && (len(d.clusters) > 0 || d.bash || d.taken.seq != 0 || d.search != nil) {
		return
	}
	ctx, stop := context.WithCancel(ctx)
	e.suggested.stop = stop
	go func() {
		defer crash.Recover()
		defer stop()
		text := ask(ctx)
		e.mu.Lock()
		defer e.mu.Unlock()
		if ctx.Err() != nil || text == "" {
			return
		}
		e.suggested.text = text
		e.redrawActiveLocked()
	}()
}

// DropSuggestion takes back what Suggest offered or is still working out.
func (e *Editor) DropSuggestion() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dropSuggestionLocked()
}

func (e *Editor) dropSuggestionLocked() {
	if e.suggested.stop != nil {
		e.suggested.stop()
	}
	e.suggested = suggestion{}
}

// suggestionKeyLocked reports whether ev took the suggestion. A key that has
// nothing to do with the text leaves it, as enter does, which sends nothing that the
// user has not typed or taken; every other one drops it.
func (s *editSession) suggestionKeyLocked(ev inputEvent) (taken bool) {
	if s.transient || ev.kind == keyText && ev.text == "" { // a key that has no meaning here
		return false
	}
	switch ev.kind {
	case keyEnter, keyShiftTab, keyMouse, keyPageUp, keyPageDown, keyCtrlHome, keyCtrlEnd, keyCtrlL, keyCtrlO, keyCtrlT, keyNotice:
		return false
	}
	text := s.editor.suggested.text
	shown := text != "" && s.search == nil && s.placeholderText() == text
	s.editor.dropSuggestionLocked()
	if !shown {
		return false
	}
	taken = ev.kind == keyTab || ev.kind == keyRight
	if taken {
		s.setText(text, -1)
		s.resetMenu()
	}
	s.redrawLocked(true)
	return taken
}
