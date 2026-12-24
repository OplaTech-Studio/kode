package main

import (
	"strings"
	"testing"
)

// A model that failed while it was thinking thinks again, on a line of its own.
func TestThoughtsOfAFailedTryEndTheirLine(t *testing.T) {
	t.Parallel()
	srv := newFakeSSEServer(t, func(turn, _ int) []string {
		thought := `data: {"choices":[{"delta":{"reasoning_content":"let me see"}}]}`
		if turn == 1 {
			return []string{thought, `data: {"error":{"code":503,"message":"overloaded"}}`}
		}
		return append([]string{thought}, sseAnswerFrames("the answer")...)
	})
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("go\r")
	waitForOutput(t, out, "the answer")
	end()
	if got := out.String(); !strings.Contains(got, "\nlet me see\nlet me see\n") {
		t.Errorf("output = %q", got)
	}
}
