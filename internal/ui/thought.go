package ui

import (
	"io"
	"slices"
	"strings"
	"time"
)

// maxThoughts is how many passages of thinking and outputs of commands ctrl+o can
// still show.
const maxThoughts = 16

// passage is a text that the conversation has only a line of, and what it is.
type passage struct{ title, text string }

// foldedThought collects what the model thinks before it answers. In a session
// only a line saying how long it took is printed, and ctrl+o shows the text.
type foldedThought struct {
	keep  func(p passage) (link string) // nil prints the thinking as it comes
	now   func(text string)             // takes it as it grows, "" once it is kept
	text  strings.Builder
	since time.Time
}

func (t *foldedThought) add(text string) {
	if t.text.Len() == 0 {
		t.since = time.Now()
	}
	t.text.WriteString(text)
	if t.now != nil {
		t.now(t.text.String())
	}
}

// closeThought prints the line for the thinking collected so far, but for a
// thought of less than a second, which is not worth one.
func (s *StreamSession) closeThought() error {
	t := &s.thought
	if t.text.Len() == 0 {
		return nil
	}
	took := time.Since(t.since)
	title := "thought for " + formatDuration(took)
	if took < time.Second {
		title = "a short thought"
	}
	link := t.keep(passage{title, t.text.String()})
	t.text.Reset()
	if t.now != nil {
		t.now("")
	}
	if took < time.Second {
		return nil
	}
	s.wroteAnything, s.endedNewline, s.afterThought = true, true, true
	line := s.styles.Dim(title + " (ctrl+o to show)")
	if s.folded != nil {
		line = s.folded(line, link)
	}
	_, err := io.WriteString(s.out, "  "+line+"\n")
	return err
}

// keepThought remembers a passage for ctrl+o, and for a click on link.
func (a *Activity) keepThought(p passage) (link string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	a.thoughts = append(a.thoughts, p)
	if n := len(a.thoughts) - maxThoughts; n > 0 {
		a.thoughts = slices.Delete(a.thoughts, 0, n)
	}
	return a.folds.add(p)
}

// thinksNow has ctrl+o show what the model has thought so far.
func (a *Activity) thinksNow(text string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	a.thinking = text
}

// Fold returns what a session prints in place of text, which ctrl+o shows.
func (a *Activity) Fold(head, text string) string {
	a.keepThought(passage{head, text})
	return head + " (ctrl+o to show)"
}

// rows are the passage as ctrl+o and a click show it: under its name and in from it, so that
// nobody takes it for a part of the answer that stands above it.
func (p passage) rows(r *Renderer) string {
	const indent = "    "
	var b strings.Builder
	for _, row := range wrapWords(TermSafe(flatten(p.title)), max(8, r.cols()-3)) {
		b.WriteString("  " + r.styles.Bold(row) + "\n")
	}
	for row := range strings.SplitSeq(r.wrapPlain(strings.Trim(p.text, "\r\n"), r.cols()-1-len(indent)), "\n") {
		b.WriteString(strings.TrimRight(styledRow(indent+row, r.styles.Dim), " ") + "\n")
	}
	return b.String() + "\n"
}
