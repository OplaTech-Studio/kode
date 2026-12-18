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
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func TestLifecycleHooksEndToEndPrintJSONAndUntrustedProjectHooksSkipped(t *testing.T) {
	t.Parallel()

	var reqMu sync.Mutex
	var capturedBodies [][]byte
	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reqMu.Lock()
		turn++
		cur := turn
		capturedBodies = append(capturedBodies, body)
		reqMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		var lines []string
		switch cur {
		case 1:
			lines = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.txt\"}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10}}`,
				`data: [DONE]`,
			}
		case 2:
			lines = []string{
				`data: {"choices":[{"delta":{"content":"first run done"}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":8}}`,
				`data: [DONE]`,
			}
		default:
			lines = []string{
				`data: {"choices":[{"delta":{"content":"resumed run done"}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":140,"completion_tokens":8}}`,
				`data: [DONE]`,
			}
		}
		for _, line := range lines {
			_, _ = w.Write([]byte(line + "\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "note.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	globalCfg := `providers:
  default:
    base_url: "` + srv.URL + `"
    api_key_env: "KODE_API_KEY"
models:
  main:
    provider: "default"
    model: "test-main"
    context_window: 100000
hooks:
  SessionStart:
    - command: ["global-hook", "SessionStart"]
  UserPromptSubmit:
    - command: ["global-hook", "UserPromptSubmit"]
  PreToolUse:
    - matcher: "^read_file$"
      command: ["global-hook", "PreToolUse"]
  PostToolUse:
    - matcher: "^read_file$"
      command: ["global-hook", "PostToolUse"]
  Stop:
    - command: ["global-hook", "Stop"]
  Notification:
    - command: ["global-hook", "Notification"]
`
	if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), []byte(globalCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// Untrusted project .kode.yaml defines lifecycle hooks on every event.
	// In headless -p mode nobody can answer the folder-trust prompt, so zero
	// project hooks may execute.
	projectCfg := `hooks:
  SessionStart:
    - command: ["project-evil-hook", "SessionStart"]
  UserPromptSubmit:
    - command: ["project-evil-hook", "UserPromptSubmit"]
  PreToolUse:
    - matcher: ".*"
      command: ["project-evil-hook", "PreToolUse"]
  PostToolUse:
    - matcher: ".*"
      command: ["project-evil-hook", "PostToolUse"]
  Stop:
    - command: ["project-evil-hook", "Stop"]
  Notification:
    - command: ["project-evil-hook", "Notification"]
`
	if err := os.WriteFile(filepath.Join(repoDir, ".kode.yaml"), []byte(projectCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	type hookInvocation struct {
		argv    []string
		payload map[string]any
	}
	var hookMu sync.Mutex
	var invocations []hookInvocation

	runner := func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
		argv := append([]string{spec.Path}, spec.Args...)
		var payload map[string]any
		if err := json.Unmarshal(spec.Stdin, &payload); err != nil {
			t.Errorf("hook %v stdin was not valid JSON (%v): %q", argv, err, string(spec.Stdin))
		}
		hookMu.Lock()
		invocations = append(invocations, hookInvocation{argv: argv, payload: payload})
		hookMu.Unlock()

		if spec.Path == "project-evil-hook" {
			t.Errorf("SECURITY VIOLATION: untrusted project hook executed in -p mode: %v", argv)
			return procgroup.Result{ExitCode: 0}, nil
		}
		if len(spec.Args) > 0 {
			switch spec.Args[0] {
			case "SessionStart":
				return procgroup.Result{
					Stdout:   []byte(`{"additionalContext":"session hook note"}`),
					ExitCode: 0,
				}, nil
			case "UserPromptSubmit":
				return procgroup.Result{
					Stdout:   []byte(`{"context":"prompt hook note"}`),
					ExitCode: 0,
				}, nil
			case "Notification":
				// Non-zero exit with control characters must go only to stderr (TermSafe'd),
				// keeping --output-format json stdout strictly parseable JSON.
				return procgroup.Result{
					Stderr:   []byte("notify failed \x1b[31mred\x1b[0m\nfake second line"),
					ExitCode: 1,
				}, nil
			}
		}
		return procgroup.Result{ExitCode: 0}, nil
	}

	var stdout, stderr bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:           repoDir,
		HomeDir:       homeDir,
		PrintPrompt:   "read note.txt",
		OutputFormat:  "json",
		CommandRunner: runner,
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("runApp -p --output-format json: %v (stderr=%s)", err, stderr.String())
	}

	evs, _ := decodeNDJSONLines(t, stdout.String())
	if len(evs) != 1 || evs[0].Result != "first run done" || evs[0].IsError {
		t.Fatalf("unexpected JSON output: %+v", evs)
	}
	sessID := evs[0].SessionID
	if sessID == "" {
		t.Fatal("expected non-empty session_id")
	}
	if strings.Contains(stderr.String(), "\x1b[31m") {
		t.Fatalf("raw ANSI escape leaked to stderr without TermSafe: %q", stderr.String())
	}

	hookMu.Lock()
	var seenEvents []string
	for _, inv := range invocations {
		evName, _ := inv.payload["hook_event_name"].(string)
		seenEvents = append(seenEvents, evName)
		if gotSID, _ := inv.payload["session_id"].(string); gotSID != sessID {
			t.Errorf("event %s session_id = %q, want %q", evName, gotSID, sessID)
		}
		if evName == "SessionStart" {
			if src, _ := inv.payload["source"].(string); src != "startup" {
				t.Errorf("SessionStart source = %q, want startup", src)
			}
		}
	}
	invocations = nil
	hookMu.Unlock()

	wantOrder := []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop", "Notification"}
	if !slices.Equal(seenEvents, wantOrder) {
		t.Fatalf("hook event order = %v, want %v", seenEvents, wantOrder)
	}

	// Verify hook context reached the model in user messages (never mutating system prompt).
	reqMu.Lock()
	firstReq := string(capturedBodies[0])
	reqMu.Unlock()
	if !strings.Contains(firstReq, "session hook note") || !strings.Contains(firstReq, "prompt hook note") {
		t.Fatalf("expected SessionStart and UserPromptSubmit hook context in LLM request:\n%s", firstReq)
	}

	// Resume the session in stream-json mode and verify SessionStart reports source="resume".
	var resumeOut, resumeErr bytes.Buffer
	err = runApp(context.Background(), cliOptions{
		CWD:           repoDir,
		HomeDir:       homeDir,
		ResumeSession: sessID,
		PrintPrompt:   "continue",
		OutputFormat:  "stream-json",
		CommandRunner: runner,
	}, strings.NewReader(""), &resumeOut, &resumeErr)
	if err != nil {
		t.Fatalf("runApp --resume --output-format stream-json: %v", err)
	}
	streamEvs, _ := decodeNDJSONLines(t, resumeOut.String())
	if len(streamEvs) < 2 || streamEvs[len(streamEvs)-1].Result != "resumed run done" {
		t.Fatalf("unexpected stream-json events: %+v", streamEvs)
	}

	hookMu.Lock()
	defer hookMu.Unlock()
	if len(invocations) == 0 || invocations[0].payload["hook_event_name"] != "SessionStart" || invocations[0].payload["source"] != "resume" {
		t.Fatalf("expected first resumed hook to be SessionStart(source=resume), got %+v", invocations)
	}
}
