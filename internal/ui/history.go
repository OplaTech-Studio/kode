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
