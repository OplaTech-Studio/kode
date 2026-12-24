package main

import (
	"strings"
	"testing"
)

// Thinking is not printed; ctrl+o brings back its text, that of a failed try
// included.
func TestThinkingIsFoldedUntilCtrlO(t *testing.T) {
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
	if got := out.String(); strings.Contains(got, "let me see") {
		t.Errorf("output = %q, want it without the thinking", got)
	}
	send("\x0f")
	waitForOutput(t, out, "let me see")
	end()
	if got := out.String(); strings.Count(got, "let me see") < 2 {
		t.Errorf("output = %q, want the thinking of both tries", got)
	}
}
