package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestAThoughtIsOneLineWithOneBlankLineAfterIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		took time.Duration
		text string
		want string
	}{
		"before the answer": {12 * time.Second, "Done.", "  thought for 12s (ctrl+o to show)\n\n⏺ Done.\n"},
		"before a call":     {12 * time.Second, "", "  thought for 12s (ctrl+o to show)\n"},
		"a short one":       {0, "Done.", "⏺ Done.\n"},
	} {
		var out bytes.Buffer
		r := NewRenderer(&out, NewStyles(true))
		r.SetInteractive(func() int { return 80 })
		a := NewActivity(r, false, func() int { return 80 })
		s := r.BeginStream()
		_ = s.WriteReasoning("first this,\nthen \x1b[31mthat")
		if got := a.detailsText(); !strings.Contains(got, "thinking, as far") || !strings.Contains(got, "\n    first this,\n") {
			t.Errorf("%s: ctrl+o while it thinks shows %q", name, got)
		}
		s.thought.since = time.Now().Add(-tc.took)
		_ = s.WriteText(tc.text)
		_ = s.Finish()
		if got := out.String(); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
		if got := a.detailsText(); !strings.Contains(got, "thought") || strings.Contains(got, "thinking") || !strings.Contains(got, "\n    first this,\n    then ") || strings.Contains(got, "\x1b[31m") {
			t.Errorf("%s: ctrl+o shows %q", name, got)
		}
	}
}
