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

// foldedThought collects what the model thinks before it answers. In a session
// only a line saying how long it took is printed, and ctrl+o shows the text.
type foldedThought struct {
	keep  func(text string) (link string) // nil prints the thinking as it comes
	text  strings.Builder
	since time.Time
}

func (t *foldedThought) add(text string) {
	if t.text.Len() == 0 {
		t.since = time.Now()
	}
	t.text.WriteString(text)
}

// closeThought prints the line for the thinking collected so far, but for a
// thought of less than a second, which is not worth one.
func (s *StreamSession) closeThought() error {
	t := &s.thought
	if t.text.Len() == 0 {
		return nil
	}
	link := t.keep(t.text.String())
	t.text.Reset()
	took := time.Since(t.since)
	if took < time.Second {
		return nil
	}
	s.wroteAnything, s.endedNewline, s.afterThought = true, true, true
	line := s.styles.Dim("thought for " + formatDuration(took) + " (ctrl+o to show)")
	if s.folded != nil {
		line = s.folded(line, link)
	}
	_, err := io.WriteString(s.out, "  "+line+"\n")
	return err
}

// keepThought remembers a passage of thinking for ctrl+o, and for a click on link.
func (a *Activity) keepThought(text string) (link string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	a.thoughts = append(a.thoughts, text)
	if n := len(a.thoughts) - maxThoughts; n > 0 {
		a.thoughts = slices.Delete(a.thoughts, 0, n)
	}
	return a.folds.add(text)
}

// Fold returns what a session prints in place of text, which ctrl+o shows.
func (a *Activity) Fold(head, text string) string {
	a.keepThought(text)
	return head + " (ctrl+o to show)"
}

// thoughtText is the thinking ctrl+o prints, indented and dim.
func (a *Activity) thoughtText(thoughts []string) string {
	var b strings.Builder
	for _, thought := range thoughts {
		for line := range strings.Lines(strings.TrimSpace(TermSafe(thought))) {
			b.WriteString(a.r.styles.Dim("  "+strings.TrimRight(line, "\n")) + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}
