package ui

import (
	"io"
	"slices"
	"strings"
	"time"
)

// maxThoughts is how many passages of thinking ctrl+o can still show.
const maxThoughts = 8

// foldedThought collects what the model thinks before it answers. In a session
// only a line saying how long it took is printed, and ctrl+o shows the text.
type foldedThought struct {
	keep  func(text string) // nil prints the thinking as it comes
	text  strings.Builder
	since time.Time
}

func (t *foldedThought) add(text string) {
	if t.text.Len() == 0 {
		t.since = time.Now()
	}
	t.text.WriteString(text)
}

// closeThought prints the line for the thinking collected so far, if any. The
// answer that follows starts after a blank line.
func (s *StreamSession) closeThought() error {
	t := &s.thought
	if t.text.Len() == 0 {
		return nil
	}
	t.keep(t.text.String())
	t.text.Reset()
	s.inReasoning = false
	s.wroteAnything, s.endedNewline = true, true
	line := "  thought for " + formatDuration(time.Since(t.since)) + " (ctrl+o to show)"
	_, err := io.WriteString(s.out, s.styles.Dim(line)+"\n\n")
	return err
}

// keepThought remembers a passage of thinking for ctrl+o.
func (a *Activity) keepThought(text string) {
	a.histMu.Lock()
	defer a.histMu.Unlock()
	a.thoughts = append(a.thoughts, text)
	if n := len(a.thoughts) - maxThoughts; n > 0 {
		a.thoughts = slices.Delete(a.thoughts, 0, n)
	}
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
