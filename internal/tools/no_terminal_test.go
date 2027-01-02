package tools

import (
	"strings"
	"testing"
)

// What the programs print that a model takes for a terminal of its own, and what only
// speaks of one.
func TestNoTerminalIsKnownByWhatProgramsPrint(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"OSError: out of pty devices":                                     true,
		"script: failed to create pseudo-terminal: Permission denied":     true,
		"script: openpty: Operation not permitted":                        true,
		"Error: forkpty(3) failed.":                                       true,
		"The system has no more ptys.  Ask your system administrator":     true,
		"open /dev/ptmx: permission denied":                               true,
		"def open_pty(): opens a pseudo-terminal with os.openpty()":       false,
		"cat: /etc/shadow: Permission denied":                             false,
		"the input device is not a TTY":                                   false,
		"openpty(3) allocates a pseudo-terminal and returns descriptors.": false,
	} {
		if got := noTerminal().MatchString(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// Ten megabytes are what is kept of a command that wrote without end. What held it up is said
// near its ends, and only these are looked through.
func TestOnlyTheEndsOfEndlessOutputAreLookedThrough(t *testing.T) {
	t.Parallel()
	lot := strings.Repeat("12345678\n", 1<<20)
	const why = "OSError: out of pty devices\n"
	for name, tt := range map[string]struct {
		output string
		want   bool
	}{
		"at its beginning": {why + lot, true},
		"at its end":       {lot + why, true},
		"in the middle":    {lot + why + lot, false},
		"of a short one":   {lot[:9000] + why + lot[:9000], true},
	} {
		if got := noTerminal().MatchString(nearEnds(tt.output)); got != tt.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
