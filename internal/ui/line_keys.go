package ui

import (
	"maps"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func isBlank(cluster string) bool { return strings.TrimSpace(cluster) == "" }

// wordBefore is where the word before cluster at begins. unit is what the caret takes
// in one step at a cluster: one that is longer than a cluster is a word of its own.
func wordBefore(clusters []string, at int, unit func(int) (from, to int)) int {
	for at > 0 && isBlank(clusters[at-1]) {
		at--
	}
	for end := at; at > 0 && !isBlank(clusters[at-1]); at-- {
		if from, to := unit(at - 1); to-from > 1 {
			if at == end {
				return from
			}
			break
		}
	}
	return at
}

// wordAfter is where the word after cluster at ends, with unit as in wordBefore.
func wordAfter(clusters []string, at int, unit func(int) (from, to int)) int {
	for at < len(clusters) && isBlank(clusters[at]) {
		at++
	}
	for start := at; at < len(clusters) && !isBlank(clusters[at]); at++ {
		if from, to := unit(at); to-from > 1 {
			if at == start {
				return to
			}
			break
		}
	}
	return at
}

// rowAway is the cluster by rows below the one at, in the same column or the last one
// before it, and whether there is such a row. pos has the cell of each cluster and of
// the end of the text.
func rowAway(pos []cellPos, at, by int) (to int, ok bool) {
	want := pos[at]
	want.row += by
	for i, p := range pos {
		if p.row == want.row && (!ok || p.col <= want.col) {
			to, ok = i, true
		}
	}
	return to, ok
}

// moveRowLocked moves the cursor by a row of the box as it is drawn, and reports
// whether there is one: above the first row and below the last is the history.
func (s *editSession) moveRowLocked(by int) bool {
	if s.lastCols == 0 {
		return false
	}
	layout := s.wrapInput(s.textCol, s.lastCols, s.lastCols-1)
	to, ok := rowAway(append(layout.pos, layout.end), s.cursor, by)
	if ok && to < len(s.clusters) {
		to, _ = s.unitAt(to)
	}
	if ok {
		s.cursor = to
	}
	return ok
}

// cursorLineEnd is the cluster index the line the cursor is on ends at.
func (s *editSession) cursorLineEnd() int {
	if i := slices.Index(s.clusters[s.cursor:], "\n"); i >= 0 {
		return s.cursor + i
	}
	return len(s.clusters)
}

// killedText is what a key took out of the box as a whole, for ctrl+y. It is only in
// memory: a secret typed by mistake is not in the history.
type killedText struct {
	text   string
	pastes map[string]string
	images []attachedImage
	bash   bool // all of a command of bash mode
}

// killKeyLocked is for the keys that take out more than a letter, and the one that
// puts it back. At the start or the end of a line the line break goes.
func (s *editSession) killKeyLocked(ev inputEvent) (handled bool) {
	from, to := s.cursor, s.cursor
	switch ev.kind {
	case keyCtrlU:
		if from = s.cursorLineStart(); from == to {
			from = max(0, from-1)
		}
	case keyCtrlK:
		if to = s.cursorLineEnd(); from == to {
			to = min(to+1, len(s.clusters))
		}
	case keyCtrlW:
		from = wordBefore(s.clusters, s.cursor, s.unitAt)
	case keyWordOut:
		to = wordAfter(s.clusters, s.cursor, s.unitAt)
	case keyCtrlY:
		s.yankLocked()
		return true
	case keyUndo:
		s.undoLocked()
		return true
	default:
		return false
	}
	if from < to {
		s.killLocked(from, to)
		s.editedLocked()
	}
	return true
}

func (s *editSession) killLocked(from, to int) {
	removed := strings.Join(s.clusters[from:to], "")
	s.editor.killed = killedText{text: removed, pastes: s.pastes, images: slices.Clone(s.images), bash: s.bash && to-from == len(s.clusters)}
	s.setText(strings.Join(s.clusters[:from], "")+strings.Join(s.clusters[to:], ""), from)
	s.forgetPlaceholder(strings.TrimSpace(removed))
}

// yankLocked puts what was taken out last back at the cursor, with the pastes and the
// images behind its placeholders.
func (s *editSession) yankLocked() {
	killed := s.editor.killed
	s.bash = s.bash || killed.bash && len(s.clusters) == 0
	for name, text := range killed.pastes {
		if strings.Contains(killed.text, name) {
			s.pastes = maps.Clone(s.pastes) // the history may have it too
			if s.pastes == nil {
				s.pastes = make(map[string]string)
			}
			s.pastes[name] = text
		}
	}
	for _, img := range killed.images {
		has := slices.ContainsFunc(s.images, func(a attachedImage) bool { return a.placeholder == img.placeholder })
		if !has && !s.transient && strings.Contains(killed.text, img.placeholder) {
			s.images = append(s.images, img)
		}
	}
	s.typeLocked(killed.text)
}

// SetDraft puts text into the input box the next ReadLine opens with, as if
// it had been typed (used to hand a rewound prompt back for editing). images are those
// of its marks. When the user is writing something else already, that stays, and ctrl+y
// puts text into it.
func (e *Editor) SetDraft(text string, images []llm.Image) {
	if e == nil {
		return
	}
	marks := imageMark.FindAllString(text, -1)
	if len(marks) != len(images) { // they are not there any more
		text, marks = withoutImages(text), nil
	}
	draft := killedText{text: text}
	for i, mark := range marks {
		draft.images = append(draft.images, attachedImage{placeholder: strings.TrimSpace(mark), image: images[i]})
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	box := e.draftLocked()
	if !box.blankLocked() || box.taken.seq != 0 {
		e.killed, e.pendingNotice = draft, "ctrl+y puts the other message back"
		return
	}
	box.clearLocked()
	box.setText(text, -1)
	box.images = draft.images
}
