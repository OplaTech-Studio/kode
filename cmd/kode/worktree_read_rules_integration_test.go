//go:build integration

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
	"strings"
	"sync"
	"testing"
)

// worktreeReadScript is a model that delegates to a worktree sub-agent, has it
// read below two directories and query a denied file, and keeps what each call
// answered.
type worktreeReadScript struct {
	mu      sync.Mutex
	results map[string]string
}

func (s *worktreeReadScript) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    any    `json:"content"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	for _, m := range body.Messages {
		if m.Role == "tool" {
			s.results[m.ToolCallID], _ = m.Content.(string)
		}
	}
	s.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	first := body.Messages[len(body.Messages)-1]
	delta := `{"content":"done"}`
	switch prompt, _ := first.Content.(string); {
	case first.Role == "user" && prompt == "delegate":
		delta = toolCallDelta([3]string{"parent", "task", `{"description":"read","prompt":"read","worktree":true}`})
	case first.Role == "user":
		delta = toolCallDelta(
			[3]string{"shared", "read_file", `{"path":"shared/ok.txt"}`},
			[3]string{"private", "read_file", `{"path":"private/ok.txt"}`},
			[3]string{"query", "lsp_query", `{"action":"diagnostics","path":"private/key.txt"}`},
		)
	}
	_, _ = io.WriteString(w, `data: {"choices":[{"delta":`+delta+"}]}\n\ndata: [DONE]\n\n")
}

func toolCallDelta(calls ...[3]string) string {
	parts := make([]string, len(calls))
	for i, c := range calls {
		parts[i] = fmt.Sprintf(`{"index":%d,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}`, i, c[0], c[1], c[2])
	}
	return `{"tool_calls":[` + strings.Join(parts, ",") + `]}`
}

func TestIntegrationWorktreeSubagentKeepsReadRules(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	homeDir, repoDir := filepath.Join(base, "home"), filepath.Join(base, "repo")
	runGit := initWorktreeTestRepo(t, repoDir)
	for name, content := range map[string]string{
		"shared/AGENTS.md":  "SHARED-DIRECTORY-RULE\n",
		"shared/ok.txt":     "ok\n",
		"private/AGENTS.md": "DENIED-DIRECTORY-RULE\n",
		"private/ok.txt":    "ok\n",
		"private/key.txt":   "key\n",
		".kode.yaml":        "permissions:\n  deny_paths:\n    - private/AGENTS.md\n    - private/key.txt\n",
	} {
		path := filepath.Join(repoDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(repoDir, "add", ".")
	runGit(repoDir, "commit", "-m", "files")

	script := &worktreeReadScript{results: map[string]string{}}
	srv := httptest.NewServer(script)
	t.Cleanup(srv.Close)
	writeTestProviderConfig(t, homeDir, srv.URL)

	var out bytes.Buffer
	opts := cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "acceptEdits", PrintPrompt: "delegate"}
	if err := runApp(context.Background(), opts, strings.NewReader(""), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}

	script.mu.Lock()
	defer script.mu.Unlock()
	if !strings.Contains(script.results["shared"], "SHARED-DIRECTORY-RULE") {
		t.Errorf("shared read = %q, want its directory rules attached", script.results["shared"])
	}
	if got := script.results["private"]; !strings.Contains(got, "ok") || strings.Contains(got, "DENIED-DIRECTORY-RULE") {
		t.Errorf("private read = %q, want the file without the denied rules", got)
	}
	if !strings.Contains(script.results["query"], "deny_paths") {
		t.Errorf("lsp_query = %q, want the read rule to refuse it", script.results["query"])
	}
	if !strings.Contains(out.String(), "done") {
		t.Errorf("output = %q", out.String())
	}
}
