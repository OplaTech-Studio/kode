package ui

import (
	"maps"
	"slices"
	"strings"
)

// seedHistory turns saved prompts into history entries, keeping the newest.
func seedHistory(saved []HistoryEntry) []historyEntry {
	saved = saved[max(0, len(saved)-maxHistoryEntries):]
	out := make([]historyEntry, 0, len(saved))
	for _, h := range saved {
		if strings.TrimSpace(h.Text) != "" {
			out = append(out, historyEntry{text: h.Text, bash: h.Bash, pastes: maps.Clone(h.Pastes)})
		}
	}
	return out
}

func (s *editSession) navigateHistory(delta int) {
	if s.transient || s.browseQueueLocked(delta) {
		return
	}
	hist := s.editor.history
	if len(hist) == 0 {
		return
	}
	target := s.historyCursor + delta
	if target < 0 || target > len(hist) {
		return
	}
	if s.historyCursor == len(hist) {
		s.savedDraft = s.entry()
		s.draftPastes = s.pastes
	}
	s.historyCursor = target
	s.menuDismissed = true
	if target == len(hist) {
		s.setEntry(s.savedDraft.text, s.savedDraft.bash)
		s.pastes = s.draftPastes
		s.takeQueuedLocked(0, delta) // the history is older than the queue
	} else {
		s.setEntry(withoutImages(hist[target].text), hist[target].bash)
		s.pastes = maps.Clone(hist[target].pastes)
	}
}

func (e *Editor) recordHistoryLocked(line string, bash bool, pastes map[string]string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	if n := len(e.history); n > 0 && e.history[n-1].text == line && e.history[n-1].bash == bash {
		return
	}
	// Only the pastes whose placeholder is still in the line can come back.
	size := len(line)
	var kept map[string]string
	for ph, text := range pastes {
		if strings.Contains(line, ph) {
			if kept == nil {
				kept = make(map[string]string)
			}
			kept[ph] = text
			size += len(text)
		}
	}
	if size > maxHistoryEntryBytes {
		return
	}
	pastes = kept
	// A box open below the message stays past its newest entry.
	below := e.draft != nil && e.draft.historyCursor == len(e.history)
	e.history = append(e.history, historyEntry{text: line, bash: bash, pastes: pastes})
	if over := len(e.history) - maxHistoryEntries; over > 0 {
		e.history = slices.Delete(e.history, 0, over)
	}
	if below {
		e.draft.historyCursor = len(e.history)
	}
	if e.onHistory != nil {
		e.onHistory(HistoryEntry{Text: line, Bash: bash, Pastes: maps.Clone(pastes)})
	}
}

// historySearch is an open Ctrl+R search: the query, the history index of
// the shown match (-1 for none), and the input it replaced.
type historySearch struct {
	query       []rune
	match       int
	draft       boxLine
	draftPastes map[string]string
}

// handleSearchKey runs Ctrl+R search. It returns true when it used the key;
// false means the search ended and the key goes on to the editor as usual
// (an arrow key, say, edits the accepted match).
func (s *editSession) handleSearchKey(ev inputEvent) bool {
	hist := s.editor.history
	if s.search == nil {
		if s.taken.seq != 0 {
			s.queueLocked()
		}
		s.search = &historySearch{match: -1, draft: s.entry(), draftPastes: s.pastes}
		s.searchFromNewest()
		s.redrawLocked(true)
		return true
	}
	sr := s.search
	switch ev.kind {
	case keyCtrlR:
		// With no older match the current one stays.
		if sr.match > 0 {
			s.findMatch(sr.match - 1)
		}
	case keyText, keyPaste, keyBackspace, keyCtrlU, keyCtrlW:
		sr.query = typedQuery(sr.query, ev)
		s.searchFromNewest()
	case keyEscape, keyCtrlC:
		s.setEntry(sr.draft.text, sr.draft.bash)
		s.pastes = sr.draftPastes
		s.search = nil
	case keyEnter, keyTab:
		// Enter keeps the match in the input to edit or send; it never sends.
		s.search = nil
		s.historyCursor = len(hist)
	default:
		s.search = nil
		s.historyCursor = len(hist)
		return false
	}
	s.redrawLocked(true)
	return true
}

// findMatch shows the newest entry at or before index from that contains the
// query (case-insensitive) and reports whether there was one; with none the
// input is left as it is.
func (s *editSession) findMatch(from int) bool {
	sr := s.search
	q := strings.ToLower(string(sr.query))
	for i := min(from, len(s.editor.history)-1); i >= 0; i-- {
		h := s.editor.history[i]
		shown := h.text
		if h.bash {
			shown = BashPrefix + shown
		}
		if strings.Contains(strings.ToLower(shown), q) {
			sr.match = i
			s.setEntry(withoutImages(h.text), h.bash)
			s.pastes = maps.Clone(h.pastes)
			s.menuDismissed = true
			return true
		}
	}
	return false
}

// searchFromNewest shows the newest match for the query; with none the input
// goes back to the draft the search started from.
func (s *editSession) searchFromNewest() {
	if s.findMatch(len(s.editor.history) - 1) {
		return
	}
	sr := s.search
	sr.match = -1
	s.setEntry(sr.draft.text, sr.draft.bash)
	s.pastes = sr.draftPastes
}

func (sr *historySearch) status(st Styles, width int) string {
	label := "search history"
	if len(sr.query) > 0 {
		label += ": " + TermSafe(string(sr.query))
	}
	parts := []string{label}
	if len(sr.query) > 0 && sr.match < 0 {
		parts = append(parts, "no match")
	}
	parts = append(parts, "ctrl+r older", "enter to use", "esc to cancel")
	return st.Dim(fitHint(width, "ctrl+r older", parts...))
}
