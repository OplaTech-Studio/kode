package ui

import (
	"io"
	"strings"
	"testing"
)

// An answer beside the work is read between the rows of that work, so it stands apart.
func TestAnAnswerBesideTheWorkStandsApart(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	r := NewRenderer(&out, NewStyles(true))
	r.SetInteractive(func() int { return 80 })
	a := NewActivity(r, false, nil)
	_, _ = io.WriteString(r.Out(), "before\n")
	a.Answer("/model small", "model set to small\nsaved")
	_, _ = io.WriteString(r.Out(), "after\n")
	want := "before\n\n> /model small\n  \u2514 model set to small\n    saved\n\nafter\n"
	if got := out.String(); got != want {
		t.Errorf("shown:\n%s\nwant:\n%s", got, want)
	}
}
