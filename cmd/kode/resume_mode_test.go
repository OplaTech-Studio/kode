package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A session that was moved to a cheaper model must not go on with the default.
func TestResumeGoesOnWithTheModelOfTheSession(t *testing.T) {
	t.Parallel()
	srv := newFakeSSEServer(t, func(_, _ int) []string { return sseAnswerFrames("ok") })
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	path := filepath.Join(homeDir, "config.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	listed := strings.Replace(string(raw), "models:\n", "models:\n  choices:\n    - {provider: default, model: cheap, context_window: 9000, efforts: [low, high]}\n", 1)
	if err := os.WriteFile(path, []byte(listed), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(o cliOptions, input string) string {
		t.Helper()
		var out bytes.Buffer
		o.CWD, o.HomeDir, o.Terminal, o.OutputTerminal = repoDir, homeDir, smallTTY{100, 24}, true
		if err := runApp(context.Background(), o, strings.NewReader(input), &out, &bytes.Buffer{}); err != nil {
			t.Fatalf("runApp: %v", err)
		}
		return out.String()
	}
	const cheap = "cheap · high"
	first := run(cliOptions{}, "/model cheap high\rhello\r\x04")
	id := regexp.MustCompile(`kode --cwd \S+ --resume (\S+)\n$`).FindStringSubmatch(first)
	if id == nil {
		t.Fatalf("no resume command in %q", first)
	}
	if out := run(cliOptions{}, "\x04"); strings.Contains(out, cheap) {
		t.Errorf("a new session starts with it:\n%q", out)
	}
	if out := run(cliOptions{ResumeSession: id[1]}, "\x04"); !strings.Contains(out, cheap) {
		t.Errorf("the resumed session has another model:\n%q", out)
	}
	if out := run(cliOptions{ResumeSession: id[1], ModelOverride: "test-main"}, "\x04"); strings.Contains(out, cheap) {
		t.Errorf("--model did not win:\n%q", out)
	}
	if out := run(cliOptions{}, "/resume "+id[1]+"\r\x04"); strings.Contains(out, cheap) {
		t.Errorf("/resume changed the model:\n%q", out)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run(cliOptions{ResumeSession: id[1]}, "\x04"); strings.Contains(out, cheap) {
		t.Errorf("a model that is not in the config any more is used:\n%q", out)
	}
}

// kode --resume goes on in the permission mode the session was in, and treats
// what the user said there as said; a mode on the command line wins.
func TestResumeGoesOnInTheModeOfTheSession(t *testing.T) {
	t.Parallel()
	srv := newFakeSSEServer(t, func(_, _ int) []string { return sseAnswerFrames("ok") })
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	run := func(o cliOptions, input string) string {
		t.Helper()
		var out bytes.Buffer
		o.CWD, o.HomeDir, o.Terminal, o.OutputTerminal = repoDir, homeDir, smallTTY{100, 24}, true
		if err := runApp(context.Background(), o, strings.NewReader(input), &out, &bytes.Buffer{}); err != nil {
			t.Fatalf("runApp: %v", err)
		}
		return out.String()
	}
	const autoHint, planHint = "auto: edits and runs commands without asking", "plan"
	hint := regexp.MustCompile(`kode --cwd \S+ --resume (\S+)\n$`)
	first := run(cliOptions{PermissionMode: "auto"}, "read ~/reports-2026\r\x04")
	id := hint.FindStringSubmatch(first)
	if id == nil {
		t.Fatalf("no resume command in %q", first)
	}
	if out := run(cliOptions{}, "\x04"); strings.Contains(out, autoHint) {
		t.Errorf("a new session starts in auto mode:\n%q", out)
	}
	if out := run(cliOptions{ResumeSession: id[1]}, "\x04"); !strings.Contains(out, autoHint) {
		t.Errorf("the resumed session is not in auto mode:\n%q", out)
	}
	if out := run(cliOptions{ResumeSession: id[1], PermissionMode: "plan"}, "\x04"); strings.Contains(out, autoHint) || !strings.Contains(out, planHint) {
		t.Errorf("--permission-mode plan did not win:\n%q", out)
	}
	// Inside a session /resume keeps the mode the user is in.
	if out := run(cliOptions{}, "/resume "+id[1]+"\r\x04"); strings.Contains(out, autoHint) {
		t.Errorf("/resume changed the mode:\n%q", out)
	}
}
