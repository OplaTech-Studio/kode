package ui

import (
	"bytes"
	"strings"
	"testing"
)

// Why a call failed is there to the end, in rows of its own where one is not enough.
func TestTheWholeReasonOfAFailureIsShown(t *testing.T) {
	t.Parallel()
	const why = "locked2/x.txt was not written: its folder locked2 is read-only (-r-xr-xr-x). To open it: chmod u+w locked2"
	for _, cols := range []int{60, 100, 160} {
		var out bytes.Buffer
		r := NewRenderer(&out, NewStyles(true)).at(cols)
		got := r.toolEntry("", "write_file locked2/x.txt", FailureReason(why), toolFailed, 0)
		for i, row := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
			if visibleWidth(row) >= cols || i > 1 && !strings.HasPrefix(row, toolResultPad) {
				t.Errorf("at %d columns: row %q", cols, row)
			}
		}
		if !strings.Contains(strings.Join(strings.Fields(got), " "), "Error: "+why+" (0.0s)") {
			t.Errorf("at %d columns:\n%s", cols, got)
		}
	}
}

func TestAReasonEndsWithASentence(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("này ", 80)
	for content, want := range map[string]string{
		"\n too short to cut \nmore":              "too short to cut",
		"It is closed. Open it yourself. " + long: "It is closed. Open it yourself.",
		long: string([]rune(long)[:maxReasonRunes-1]) + "…",
		"":   "",
		"old_text was not found in a.go. " + long + ". " + long + ".": "old_text was not found in a.go.",
	} {
		if got := FailureReason(content); got != want {
			t.Errorf("%q\ngives %q\nwant  %q", content, got, want)
		}
	}
}
