package tools

import (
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
		if got := noTerminal.MatchString(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}
