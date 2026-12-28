//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// A task in its own worktree gets new tools, and must not get back what the
// command line took away.
func TestIntegrationWorktreeSubagentKeepsTheToolFlags(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	homeDir, repoDir := filepath.Join(base, "home"), filepath.Join(base, "repo")
	initWorktreeTestRepo(t, repoDir)

	offered := map[string]string{} // by the prompt's last message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Role, Content string }
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		last := body.Messages[len(body.Messages)-1]
		var names []string
		for _, tl := range body.Tools {
			names = append(names, tl.Function.Name)
		}
		said, _, _ := strings.Cut(last.Content, "\n\n[You work in a git worktree") // which only a task is told
		offered[last.Role+" "+said] = strings.Join(names, " ")
		delta := `{"content":"done"}`
		if last.Role == "user" && last.Content == "delegate" {
			delta = toolCallDelta([3]string{"parent", "task", `{"description":"look","prompt":"look","worktree":true}`})
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":`+delta+"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	writeTestProviderConfig(t, homeDir, srv.URL)

	opts := cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "acceptEdits", PrintPrompt: "delegate", AllowedTools: []string{"task", "read_file", "bash"}, DisallowedTools: []string{"bash"}}
	if err := runApp(context.Background(), opts, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}
	if got := offered["user delegate"]; got != "read_file task" {
		t.Errorf("the session offers %q", got)
	}
	if got := offered["user Task (look):\nlook"]; got != "read_file" {
		t.Errorf("the task offers %q (all requests: %v)", got, offered)
	}
}
