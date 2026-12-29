package ui

import (
	"slices"
	"strings"
)

const (
	maxUndoSteps = 200
	maxUndoBytes = 4 << 20
)

// boxStep is the box as it was before an edit.
type boxStep struct {
	boxLine
	cursor int
	pastes map[string]string
	images []attachedImage
}

func (s *editSession) step() boxStep {
	return boxStep{boxLine: s.entry(), cursor: s.cursor, pastes: s.pastes, images: slices.Clone(s.images)}
}

// rememberLocked keeps before for ctrl+_ when the key changed the text. A word that is
// typed is one step, and so is what a row of backspaces takes out: an input method
// takes letters back and types them anew while one writes.
func (s *editSession) rememberLocked(before boxStep, key keyKind) {
	last := s.lastEdit
	s.lastEdit = key
	switch {
	case key == keyUndo:
		return
	case key == keyUp, key == keyDown, s.search != nil, key == keyEnter && len(s.clusters) == 0:
		s.steps = nil // another line is in the box now, or this one was sent
		return
	case before.text == s.entry().text:
		return
	case len(s.steps) == 0:
	case key == keyBackspace && last == keyBackspace, key == keyText && last == keyBackspace:
		return
	case key == keyText && last == keyText && !startsWord(before):
		return
	}
	s.steps = append(s.steps, before)
	size := 0
	for i := len(s.steps) - 1; i >= 0; i-- {
		if size += len(s.steps[i].text); size > maxUndoBytes || len(s.steps)-i > maxUndoSteps {
			s.steps = slices.Clone(s.steps[i+1:])
			return
		}
	}
}

// startsWord reports whether a letter typed into the box begins a word.
func startsWord(before boxStep) bool {
	letters := splitGraphemes(before.text)
	at := min(before.cursor, len(letters))
	return at > 0 && isBlank(letters[at-1]) && strings.TrimSpace(before.text) != ""
}

func (s *editSession) undoLocked() {
	if len(s.steps) == 0 {
		return
	}
	step := s.steps[len(s.steps)-1]
	s.steps = s.steps[:len(s.steps)-1]
	s.bash, s.pastes, s.images = step.bash, step.pastes, step.images
	s.setText(step.text, step.cursor)
	s.editedLocked()
}
