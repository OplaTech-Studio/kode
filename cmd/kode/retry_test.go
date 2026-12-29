package main

import (
	"bytes"
	"context"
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

// An answer that breaks off half way is asked for again: a session says so and
// goes on, and -p prints only the whole one.
func TestAnAnswerThatBreaksOffIsAskedForAgain(t *testing.T) {
	t.Parallel()
	broken := func(turn, _ int) []string {
		if turn == 1 {
			return []string{`data: {"choices":[{"delta":{"content":"half an ans"}}]}`, `data: {"error":{"type":"upstream_error","message":"upstream_unavailable"}}`}
		}
		return sseAnswerFrames("the whole answer")
	}
	homeDir, repoDir := newTUITestRepo(t, newFakeSSEServer(t, broken).URL, "ui:\n  tui: classic\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("go\r")
	waitForOutput(t, out, "the whole answer")
	end()
	if got := out.String(); !strings.Contains(got, "the answer broke off; asking for it again (try 2 of 3)") || strings.Contains(got, "interrupted") {
		t.Errorf("output = %q", got)
	}

	homeDir, repoDir = newTUITestRepo(t, newFakeSSEServer(t, broken).URL, "")
	var stdout, stderr bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, PrintPrompt: "go"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "the whole answer" {
		t.Errorf("-p printed %q", got)
	}
}
