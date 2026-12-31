package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// newSpacingRepo makes a repository with a home whose provider is baseURL.
func newSpacingRepo(t *testing.T, baseURL string) (repoDir, homeDir string) {
	t.Helper()
	base := t.TempDir()
	homeDir = filepath.Join(base, "home")
	repoDir = filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "note.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, baseURL)
	return repoDir, homeDir
}

func TestREPLSeparatesEveryBlockWithOneBlankLine(t *testing.T) {
	t.Parallel()

	srv := newFakeSSEServer(t, func(turn int, _ int) []string {
		switch turn {
		case 1: // an answer, then a tool call in the same step
			return []string{
				`data: {"choices":[{"delta":{"content":"let me look"}}]}`,
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.txt\"}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":4}}`,
				`data: [DONE]`,
			}
		default:
			return []string{
				`data: {"choices":[{"delta":{"content":"it says hello"}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":60,"completion_tokens":4}}`,
				`data: [DONE]`,
			}
		}
	})
	repoDir, homeDir := newSpacingRepo(t, srv.URL)
	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir},
		strings.NewReader("read the note\n/memory add\n/cost\n"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"⏺ let me look\n\n⏺ Read(",             // answer, blank, tool group
		"note.txt",                             //
		"\n\n⏺ it says hello\n",                // tool group, blank, answer
		"\n\n  ✗ usage: /memory",               // the turn's blank line before the next command's error
		"/memory clear\n\n  ⎿  session usage:", // the error's one blank line, then the next result
		"output tokens    8\n\n",               // a command result ends with one blank line
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\n\n\n") {
		t.Errorf("two blank lines in a row:\n%s", strings.ReplaceAll(got, "\n", "⏎\n"))
	}
}

func TestREPLTurnErrorEndsWithTheStandardBlankLine(t *testing.T) {
	t.Parallel()

	repoDir, homeDir := newSpacingRepo(t, "http://127.0.0.1:1")
	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir},
		strings.NewReader("hi\n/help\n"), &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	i, j := strings.Index(got, "  ✗ cannot reach"), strings.Index(got, "  ⎿  commands:")
	if i < 0 || j < i {
		t.Fatalf("want the error block before the /help result:\n%s", got)
	}
	if between := got[i:j]; !strings.HasSuffix(between, "\n\n") || strings.HasSuffix(between, "\n\n\n") {
		t.Errorf("the error should end with exactly one blank line: %q", between)
	}
}

func TestREPLSendsAPromptArgumentAsTheFirstMessage(t *testing.T) {
	t.Parallel()

	srv := newFakeSSEServer(t, func(turn int, _ int) []string {
		return []string{
			`data: {"choices":[{"delta":{"content":"answer"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":4}}`,
			`data: [DONE]`,
		}
	})
	repoDir, homeDir := newSpacingRepo(t, srv.URL)
	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD: repoDir, HomeDir: homeDir, InitialPrompt: "explain note.txt", Terminal: ui.Terminal(fakeAppTTY{}),
	}, strings.NewReader("/cost\r"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	// The prompt shows as a sent line, the session answers it and stays open
	// for the next command.
	if !strings.Contains(got, "> explain note.txt") || !strings.Contains(got, "⏺ answer") || !strings.Contains(got, "requests         1") {
		t.Errorf("want the argument sent first and the session kept open:\n%s", got)
	}
}

func TestLanguageServerHintsDropTheHintPrefix(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	a := &app{activity: ui.NewActivity(ui.NewRenderer(&out, ui.NewStyles(true)), false, nil)}
	a.lspHintCallback()("hint: no go language server in PATH")
	if got := out.String(); got != "  no go language server in PATH\n" {
		t.Errorf("hint = %q, want a plain notice at column 2", got)
	}
}

func TestSessionWarningsWrapInsteadOfBeingCut(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	a := &app{activity: ui.NewActivity(ui.NewRenderer(&out, ui.NewStyles(true)), false, nil)}
	long := "agents: .kode/agents/reviewer.md: tools lists \"deploy\", which is not a kode tool; " +
		"allowed tools are read_file, glob, grep, bash, edit_file, write_file, web_fetch and task (fix the frontmatter END)"
	a.warnOnce(long)
	got := strings.Join(strings.Fields(out.String()), " ")
	if !strings.Contains(got, "(fix the frontmatter END)") || strings.Contains(got, "…") {
		t.Errorf("warning was cut instead of wrapped:\n%s", out.String())
	}
}
