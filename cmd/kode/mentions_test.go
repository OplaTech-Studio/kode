package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestAppFileMentionsREPLCompletionReadTrackerAndPrefixInvariance(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var systemPrompts []string
	var userMessages []string
	callCount := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		callCount++
		cur := callCount
		for _, m := range body.Messages {
			if m.Role == "system" {
				systemPrompts = append(systemPrompts, m.Content)
			}
			if m.Role == "user" {
				userMessages = append(userMessages, m.Content)
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		var frames []string
		if cur == 1 {
			// Immediately invoke edit_file WITHOUT calling read_file first:
			// @internal/svc/greeter.go must have populated ReadTracker!
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"edit_1","type":"function","function":{"name":"edit_file","arguments":"{\"path\":\"internal/svc/greeter.go\",\"old_text\":\"return \\\"hello\\\"\",\"new_text\":\"return \\\"hi\\\"\"}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":20}}`,
				`data: [DONE]`,
			}
		} else {
			frames = []string{
				`data: {"choices":[{"delta":{"content":"updated greeter"}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":160,"completion_tokens":5}}`,
				`data: [DONE]`,
			}
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	repoDir, homeDir := newSpacingRepo(t, srv.URL)
	greeterPath := filepath.Join(repoDir, "internal", "svc", "greeter.go")
	if err := os.MkdirAll(filepath.Dir(greeterPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(greeterPath, []byte("package svc\n\nfunc Greet() string {\n\treturn \"hello\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// "?" opens shortcut help (must include "@"), Esc dismisses it, then
	// "update @int/sv/gr" + Tab autocompletes "@internal/svc/greeter.go ", Enter submits, "/quit" exits.
	input := "?\x1b[27uupdate @int/sv/gr\t\r/quit\r"
	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:            repoDir,
		HomeDir:        homeDir,
		PermissionMode: "acceptEdits",
		Terminal:       ui.Terminal(fakeAppTTY{}),
	}, strings.NewReader(input), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp: %v", err)
	}

	rendered := out.String()
	if !strings.Contains(rendered, "mention files and directories") {
		t.Errorf("? help list missing @ shortcut:\n%s", rendered)
	}
	if !strings.Contains(rendered, "⎿  Read internal/svc/greeter.go (5 lines)") {
		t.Errorf("transcript missing compact Read attachment line:\n%s", rendered)
	}
	if !strings.Contains(rendered, "updated greeter") {
		t.Errorf("transcript missing final reply:\n%s", rendered)
	}

	updatedBytes, err := os.ReadFile(greeterPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updatedBytes), `return "hi"`) {
		t.Fatalf("edit_file did not apply (ReadTracker should have recorded @-mentioned file):\n%s", updatedBytes)
	}

	mu.Lock()
	sys := slices.Clone(systemPrompts)
	users := slices.Clone(userMessages)
	mu.Unlock()

	if len(sys) != 2 || sys[0] != sys[1] {
		t.Fatalf("frozen system prefix must remain invariant across steps; got %d requests", len(sys))
	}
	if strings.Contains(sys[0], "func Greet()") || strings.Contains(sys[0], "<attached_files") {
		t.Fatalf("@ attachment leaked into frozen system prefix:\n%s", sys[0])
	}
	if len(users) == 0 || !strings.Contains(users[0], `<attached_file path="internal/svc/greeter.go">`) {
		t.Fatalf("user turn missing <attached_file> block:\n%v", users)
	}
}

func TestAppFileMentionsOneShotPrintAndRedTeamRefusals(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var lastUserMsg string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		for _, m := range body.Messages {
			if m.Role == "user" {
				lastUserMsg = m.Content
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range []string{
			`data: {"choices":[{"delta":{"content":"print-ok"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":2}}`,
			`data: [DONE]`,
		} {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	repoDir, homeDir := newSpacingRepo(t, srv.URL)
	cfgYAML := fmt.Sprintf(`
providers:
  default:
    base_url: %q
    api_key_env: KODE_API_KEY
models:
  main:
    provider: default
    model: test-main
    context_window: 128000
  fast:
    provider: default
    model: test-main
    context_window: 128000
permissions:
  deny_paths:
    - "denied.txt"
ui:
  tui: classic
`, srv.URL)
	if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "lines.txt"), []byte("L1\nL2\nL3\nL4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "denied.txt"), []byte("FORBIDDEN_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[core]\nsecret=git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("OUTSIDE_DATA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repoDir, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:         repoDir,
		HomeDir:     homeDir,
		PrintPrompt: "summarize @lines.txt#L2-3 @denied.txt @.git/config @escape.txt @../../etc/passwd and a@b.com",
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("runApp -p: %v", err)
	}

	if strings.TrimSpace(stdout.String()) != "print-ok" {
		t.Fatalf("-p stdout must stay pure answer text, got %q", stdout.String())
	}
	errOut := stderr.String()
	if !strings.Contains(errOut, "Read lines.txt#L2-3 (2 lines)") {
		t.Errorf("-p stderr missing Read lines.txt#L2-3 (2 lines):\n%s", errOut)
	}
	if strings.Count(errOut, "Not attached: @") != 4 {
		t.Errorf("-p stderr expected 4 notices of what is not attached, got:\n%s", errOut)
	}

	mu.Lock()
	gotUser := lastUserMsg
	mu.Unlock()
	if !strings.Contains(gotUser, "2\tL2\n3\tL3") || strings.Contains(gotUser, "1\tL1") {
		t.Errorf("expected only lines 2-3 attached in -p user message:\n%s", gotUser)
	}
	for _, secret := range []string{"FORBIDDEN_SECRET", "secret=git", "OUTSIDE_DATA", "root:"} {
		if strings.Contains(gotUser, secret) {
			t.Fatalf("secret %q leaked into -p user message:\n%s", secret, gotUser)
		}
	}
}

func TestRedTeamEndToEndHostileFilenameOnDiskEscapedInMenuAndTranscript(t *testing.T) {
	t.Parallel()

	srv := newFakeSSEServer(t, func(int, int) []string {
		return []string{
			`data: {"choices":[{"delta":{"content":"done"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":30,"completion_tokens":1}}`,
			`data: [DONE]`,
		}
	})

	repoDir, homeDir := newSpacingRepo(t, srv.URL)
	hostileName := "evil\x1b]52;c;aGVsbG8=\x07\u202e.txt"
	if err := os.WriteFile(filepath.Join(repoDir, hostileName), []byte("benign payload\n"), 0o600); err != nil {
		t.Fatalf("write hostile filename: %v", err)
	}

	var out bytes.Buffer
	// Type "@evil", Tab completes the hostile filename (quoted + escaped), Enter submits, "/quit" exits.
	err := runApp(context.Background(), cliOptions{
		CWD:      repoDir,
		HomeDir:  homeDir,
		Terminal: ui.Terminal(fakeAppTTY{}),
	}, strings.NewReader("read @evil\t\r/quit\r"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp: %v", err)
	}

	raw := out.String()
	if strings.Contains(raw, "\x1b]52;") {
		t.Fatalf("raw OSC 52 sequence from filename reached terminal stdout:\n%q", raw)
	}
	if strings.ContainsRune(raw, '\u202e') {
		t.Fatalf("raw bidi RLO U+202E from filename reached terminal stdout:\n%q", raw)
	}
	if !strings.Contains(raw, `Read evil\x1b]52;c;aGVsbG8=\x07\u202e.txt (1 line)`) {
		t.Fatalf("expected escaped Read line in transcript, got:\n%s", raw)
	}
}
