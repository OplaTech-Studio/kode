package tools

import (
	"fmt"
	"strings"
	"testing"
)

func TestFormatLineDeltaCountsOnlyChangedLines(t *testing.T) {
	t.Parallel()

	numbered := func(n int) []string {
		lines := make([]string, n)
		for i := range lines {
			lines[i] = fmt.Sprintf("line %d", i)
		}
		return lines
	}
	join := func(lines []string) string { return strings.Join(lines, "\n") + "\n" }

	base := numbered(20)
	// A formatter rewrote the first line and the edit changed the last one.
	formatted := append([]string{"line 0 // formatted"}, base[1:19]...)
	formatted = append(formatted, "line 19 edited", "line 20 added")

	big := numbered(6000)
	bigChanged := append([]string{"first changed"}, big[1:5999]...)
	bigChanged = append(bigChanged, "last changed")

	for _, tc := range []struct {
		name, before, after, want string
	}{
		{"unchanged", join(base), join(base), ""},
		{"edits at both ends", join(base), join(formatted), "+3 -2"},
		{"pure insertion", "a\nb\n", "a\nx\nb\n", "+1"},
		{"pure deletion", "a\nx\nb\n", "a\nb\n", "-1"},
		{"crlf only", "a\r\nb\r\n", "a\nb\n", ""},
		{"blank lines count", "a\nb\n", "a\n\n\nb\n", "+2"},
		{"over the diff bound", join(big), join(bigChanged), "+6000 -6000"},
	} {
		if got := formatLineDelta(tc.before, tc.after); got != tc.want {
			t.Errorf("%s: formatLineDelta = %q, want %q", tc.name, got, tc.want)
		}
	}
}
