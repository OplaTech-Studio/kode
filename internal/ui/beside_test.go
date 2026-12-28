package ui

import (
	"io"
	"strings"
	"testing"
)

// An answer beside the work is read between the rows of that work, so it stands apart
// and looks like any other answer.
func TestAnAnswerBesideTheWorkStandsApart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer  string
		ofModel bool
		want    string
	}{
		"of the model": {"**PyTorch** is closer to Python.\n\n- one\n- two", true,
			"before\n\n> /btw which one?\n\n\u23fa PyTorch is closer to Python.\n\n  • one\n  • two\n\nafter\n"},
		"of kode": {"model set to small\nsaved", false,
			"before\n\n> /btw which one?\n  \u2514 model set to small\n    saved\n\nafter\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out strings.Builder
			r := NewRenderer(&out, NewStyles(true))
			r.SetInteractive(func() int { return 80 })
			a := NewActivity(r, false, nil)
			_, _ = io.WriteString(r.Out(), "before\n")
			a.Answer("/btw which one?", tc.answer, tc.ofModel)
			_, _ = io.WriteString(r.Out(), "after\n")
			if got := out.String(); got != tc.want {
				t.Errorf("shown:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
