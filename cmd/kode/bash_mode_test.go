package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// recordingModel answers every chat request with "ok" and keeps the last
// user message of each request.
type recordingModel struct {
	mu       sync.Mutex
	lastUser []string
}

func (m *recordingModel) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		last := ""
		for _, msg := range body.Messages {
			if msg.Role == "user" {
				last = msg.Content
			}
		}
		m.mu.Lock()
		m.lastUser = append(m.lastUser, last)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range []string{
			`data: {"choices":[{"delta":{"content":"ok"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":1}}`,
			`data: [DONE]`,
		} {
			_, _ = io.WriteString(w, frame+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (m *recordingModel) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.lastUser...)
}

// fakeShell stands in for zsh: it records each command and answers a few.
type fakeShell struct {
	mu       sync.Mutex
	commands []string
	specs    []procgroup.Spec
	started  chan struct{}
}

func (f *fakeShell) run(ctx context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
	if spec.Path != procgroup.DefaultShell().Name || len(spec.Args) != 2 {
		return procgroup.Result{}, nil
	}
	cmd := spec.Args[1]
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	f.specs = append(f.specs, spec)
	f.mu.Unlock()
	switch cmd {
	case "ls":
		return procgroup.Result{Stdout: []byte("main.go\n\x1b]0;pwned\x07\n")}, nil
	case "false":
		return procgroup.Result{Stderr: []byte("boom\n"), ExitCode: 2}, nil
	case "sleep 60":
		close(f.started)
		<-ctx.Done()
		return procgroup.Result{Stdout: []byte("partial\n"), ExitCode: -1}, ctx.Err()
	}
	return procgroup.Result{Stdout: []byte(cmd + "\n")}, nil
}

func (f *fakeShell) ran() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

func newBashModeRepo(t *testing.T, baseURL string) (homeDir, repoDir string) {
	t.Helper()
	base := t.TempDir()
	homeDir = filepath.Join(base, "home")
	repoDir = filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, baseURL)
	return homeDir, repoDir
}

func TestBashModeRunsWithoutATurnAndJoinsTheNextMessage(t *testing.T) {
	t.Parallel()
	model := &recordingModel{}
	homeDir, repoDir := newBashModeRepo(t, model.serve(t).URL)
	shell := &fakeShell{started: make(chan struct{})}

	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, CommandRunner: shell.run, Terminal: ui.Terminal(fakeAppTTY{})},
		strings.NewReader("!ls\r!false\r!serve &\rwhat failed?\r"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp: %v", err)
	}
	got := out.String()
	for _, want := range []string{"⎿  main.go", "boom", "exit code 2", "with & has ended with this command"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b]0;pwned") {
		t.Errorf("an escape sequence from command output reached the terminal:\n%q", got)
	}
	if ran := shell.ran(); !slices.Equal(ran, []string{"ls", "false", "serve &"}) {
		t.Fatalf("shell ran %q, want ls, false and serve", ran)
	}
	if shell.specs[0].Dir == "" || !strings.HasSuffix(shell.specs[0].Dir, "repo") {
		t.Fatalf("command ran in %q, want the session's worktree", shell.specs[0].Dir)
	}

	reqs := model.requests()
	want := ui.BashRun{Command: "ls", Stdout: "main.go\n\x1b]0;pwned\x07"}.ContextBlock() + "\n" +
		ui.BashRun{Command: "false", Stderr: "boom", ExitCode: 2}.ContextBlock() + "\n" +
		ui.BashRun{Command: "serve &", Stdout: "serve &", Stderr: endedWithCommand}.ContextBlock() + "\n\nwhat failed?"
	if len(reqs) != 1 || reqs[0] != want {
		t.Fatalf("model requests = %q\nwant one request whose user message is %q", reqs, want)
	}
}

func TestBashModeOutputSurvivesResume(t *testing.T) {
	t.Parallel()
	model := &recordingModel{}
	homeDir, repoDir := newBashModeRepo(t, model.serve(t).URL)
	shell := &fakeShell{started: make(chan struct{})}

	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, CommandRunner: shell.run, Terminal: ui.Terminal(fakeAppTTY{})},
		strings.NewReader("!ls\r"), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}
	if reqs := model.requests(); len(reqs) != 0 {
		t.Fatalf("bash mode alone must not call the model, got %q", reqs)
	}

	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, ResumeSession: "latest", CommandRunner: shell.run},
		strings.NewReader("and now?\n"), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if !strings.Contains(out.String(), "! ls") || !strings.Contains(out.String(), "⎿  main.go") {
		t.Errorf("/resume must show the bash command and its output:\n%s", out.String())
	}
	reqs := model.requests()
	if len(reqs) != 1 || !strings.HasPrefix(reqs[0], "<bash-input>ls</bash-input>") || !strings.HasSuffix(reqs[0], "\n\nand now?") {
		t.Fatalf("after resume the model must get the bash block with the next prompt, got %q", reqs)
	}
}

func TestBashModeCtrlCStopsTheCommandAndKeepsTheSession(t *testing.T) {
	t.Parallel()
	model := &recordingModel{}
	homeDir, repoDir := newBashModeRepo(t, model.serve(t).URL)
	shell := &fakeShell{started: make(chan struct{})}
	interrupt := make(chan os.Signal, 1)
	go func() {
		<-shell.started
		interrupt <- syscall.SIGINT
	}()

	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, CommandRunner: shell.run, InterruptCh: interrupt, Terminal: ui.Terminal(fakeAppTTY{})},
		strings.NewReader("!sleep 60\r!echo after\r"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp: %v", err)
	}
	got := out.String()
	for _, want := range []string{"partial", "[interrupted]", "exit code 130", "⎿  echo after"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

func TestPrintModeSendsABangPromptToTheModel(t *testing.T) {
	t.Parallel()
	model := &recordingModel{}
	homeDir, repoDir := newBashModeRepo(t, model.serve(t).URL)
	shell := &fakeShell{started: make(chan struct{})}

	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, PrintPrompt: "!ls", CommandRunner: shell.run},
		strings.NewReader(""), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp -p: %v", err)
	}
	if ran := shell.ran(); len(ran) != 0 {
		t.Fatalf("-p must not run a shell command, ran %q", ran)
	}
	if reqs := model.requests(); len(reqs) != 1 || reqs[0] != "!ls" {
		t.Fatalf("-p must send the prompt as text, got %q", reqs)
	}
}

func TestBangTypedBeforeTextIsSentToTheModel(t *testing.T) {
	t.Parallel()
	model := &recordingModel{}
	homeDir, repoDir := newBashModeRepo(t, model.serve(t).URL)
	shell := &fakeShell{started: make(chan struct{})}

	// "x", Home (ctrl+a), "!", Enter in the terminal, then a bash-mode "!ls".
	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, CommandRunner: shell.run, Terminal: ui.Terminal(fakeAppTTY{})},
		strings.NewReader("x\x01!\r!ls\r"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp: %v", err)
	}
	if reqs := model.requests(); len(reqs) != 1 || reqs[0] != "!x" {
		t.Fatalf("model requests = %q, want the message \"!x\" as typed", reqs)
	}
	if ran := shell.ran(); len(ran) != 1 || ran[0] != "ls" {
		t.Fatalf("shell ran %q, want only the bash-mode command", ran)
	}
}
