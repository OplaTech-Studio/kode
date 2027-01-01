package ui

import (
	"strconv"
	"strings"
)

// A line that stands for a longer text, such as the output of a command, is a link in
// fullscreen: a click opens the text in the place of the conversation, esc closes it.

// foldLink begins the target of such a line. The terminal never gets it.
const foldLink = "kode:fold/"

// allFolds is the place of what ctrl+o shows: all of them that are not too long ago.
const allFolds = foldLink + "all"

const (
	maxFolds     = 500
	maxFoldBytes = 8 << 20
)

// foldStore keeps the latest of the texts.
type foldStore struct {
	texts []passage
	gone  int // how many came before texts[0]
	bytes int
}

func (f *foldStore) add(p passage) (link string) {
	f.texts, f.bytes = append(f.texts, p), f.bytes+len(p.text)
	for len(f.texts) > 1 && (len(f.texts) > maxFolds || f.bytes > maxFoldBytes) {
		f.bytes -= len(f.texts[0].text)
		f.texts, f.gone = f.texts[1:], f.gone+1
	}
	return foldLink + strconv.Itoa(f.gone+len(f.texts)-1)
}

func (f *foldStore) text(link string) (passage, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(link, foldLink))
	if n -= f.gone; err != nil || n < 0 || n >= len(f.texts) {
		return passage{}, false
	}
	return f.texts[n], true
}

func isFold(link string) bool { return strings.HasPrefix(link, foldLink) }

// folded makes line the one that opens link, where a click can reach it.
func (r *Renderer) folded(line, link string) string {
	if r.screen() == nil || link == "" {
		return line
	}
	return osc8Open(link) + line + osc8Close
}

// foldText is the text behind link, if it is not too long ago.
func (a *Activity) foldText(link string) (string, bool) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	p, ok := a.folds.text(link)
	return p.text, ok
}

// foldPage is the text behind link as a page.
func (a *Activity) foldPage(link string) (string, bool) {
	a.runsMu.Lock()
	p, ok := a.folds.text(link)
	a.runsMu.Unlock()
	if !ok {
		return "", false
	}
	return "\n" + p.rows(a.r), true
}

// openFold shows the text behind link in the place of the conversation, from its start.
func (e *Editor) openFold(link string) {
	page, ok := "", false
	if e.activity != nil {
		page, ok = e.activity.foldPage(link)
	}
	e.openPage(link, page)
	if !ok {
		e.tell("that is too long ago, kode does not have it any more")
	}
}

// openPage shows page in the place of the conversation until esc closes it.
func (e *Editor) openPage(link, page string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if page == "" || e.active == nil || e.active.transient {
		return
	}
	e.agents.list, e.agents.view, e.agents.fold = false, link, page
	e.showAgentsLocked()
	e.screen.scrollToTop()
}
