package ui

import (
	"strconv"
	"strings"
)

// A line that stands for a longer text, such as the output of a command, is a link in
// fullscreen: a click opens the text in the place of the conversation, esc closes it.

// foldLink begins the target of such a line. The terminal never gets it.
const foldLink = "kode:fold/"

const (
	maxFolds     = 500
	maxFoldBytes = 8 << 20
)

// foldStore keeps the latest of the texts.
type foldStore struct {
	texts []string
	gone  int // how many came before texts[0]
	bytes int
}

func (f *foldStore) add(text string) (link string) {
	f.texts, f.bytes = append(f.texts, text), f.bytes+len(text)
	for len(f.texts) > 1 && (len(f.texts) > maxFolds || f.bytes > maxFoldBytes) {
		f.bytes -= len(f.texts[0])
		f.texts, f.gone = f.texts[1:], f.gone+1
	}
	return foldLink + strconv.Itoa(f.gone+len(f.texts)-1)
}

func (f *foldStore) text(link string) (string, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(link, foldLink))
	if n -= f.gone; err != nil || n < 0 || n >= len(f.texts) {
		return "", false
	}
	return f.texts[n], true
}

func isFold(link string) bool { return strings.HasPrefix(link, foldLink) }

// folded makes line the one that opens link, where a click can reach it.
func (r *Renderer) folded(line, link string) string {
	if s, ok := r.rows.w.(*Screen); !ok || !s.Active() || link == "" {
		return line
	}
	return osc8Open(link) + line + osc8Close
}

// foldPage is the text behind link as a page.
func (a *Activity) foldPage(link string) (string, bool) {
	a.runsMu.Lock()
	text, ok := a.folds.text(link)
	a.runsMu.Unlock()
	if !ok {
		return "", false
	}
	var b strings.Builder
	b.WriteString("\n")
	for i, line := range strings.Split(strings.Trim(text, "\n"), "\n") {
		line = strings.ReplaceAll(TermSafe(line), "\t", "    ")
		if i == 0 {
			line = a.r.styles.Bold(line)
		}
		b.WriteString("  " + line + "\n")
	}
	return b.String(), true
}

// openFold shows the text behind link in the place of the conversation, from its start.
func (e *Editor) openFold(link string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.activity == nil || e.active == nil || e.active.transient {
		return
	}
	page, ok := e.activity.foldPage(link)
	if !ok {
		e.active.notice = "that is too long ago, kode does not have it any more"
		e.redrawActiveLocked()
		return
	}
	e.agents.list, e.agents.view, e.agents.fold = false, link, page
	e.showAgentsLocked()
	e.screen.scrollToTop()
}
