//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// A task in its own worktree sees what the compiler says about its edits, and
// can debug them once the project was trusted for the debugger.
func TestIntegrationWorktreeSubagentHasLanguageServersAndDebugger(t *testing.T) {
	dlv := needWorktreeTool(t, "dlv")
	needWorktreeTool(t, "gopls")
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	homeDir, repoDir := filepath.Join(base, "home"), filepath.Join(base, "repo")
	runGit := initWorktreeTestRepo(t, repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module x\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", "go.mod")
	runGit(repoDir, "commit", "-m", "module")

	steps := []struct{ id, tool, args, want string }{
		{"broken", "write_file", `{"path":"main.go","content":"package main\n\nfunc main() {\n\tn := 40 + 2\n}\n"}`, "declared and not used"},
		{"fixed", "write_file", `{"path":"main.go","content":"package main\n\nfunc main() {\n\tn := 40 + 2\n\tprintln(n)\n}\n"}`, "main.go"},
		{"break", "debug_break", `{"file":"main.go","line":5}`, "queued"},
		{"start", "debug_start", `{"program":"."}`, "paused (breakpoint"},
		{"eval", "debug_eval", `{"expr":"n"}`, "42"},
		{"stop", "debug_stop", `{}`, "stopped"},
	}
	var mu sync.Mutex
	results := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string
				Content    string
				ToolCallID string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		last := body.Messages[len(body.Messages)-1]
		next := 0
		for i, s := range steps {
			if last.ToolCallID == s.id {
				next = i + 1
			}
		}
		mu.Lock()
		results[last.ToolCallID] = last.Content
		mu.Unlock()
		delta := `{"content":"done"}`
		switch {
		case last.Content == "delegate":
			delta = toolCallDelta([3]string{"parent", "task", `{"description":"fix","prompt":"fix","worktree":true}`})
		case last.ToolCallID != "parent" && next < len(steps):
			delta = toolCallDelta([3]string{steps[next].id, steps[next].tool, steps[next].args})
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":`+delta+"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	writeTestProviderConfig(t, homeDir, srv.URL)
	appendConfig(t, homeDir, "tools:\n  packs: [debug]\n")

	ws, err := config.ResolveWorkspace(repoDir, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(dlv)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if err := config.SaveDebugAdapterTrust(config.DebugTrustPath(ws), ws.WorktreeRoot, dlv, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "auto", PrintPrompt: "delegate"}, strings.NewReader(""), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}
	for _, s := range steps {
		if !strings.Contains(results[s.id], s.want) {
			t.Errorf("%s said %q, want %q", s.id, results[s.id], s.want)
		}
	}
	if strings.Contains(results["fixed"], "declared and not used") {
		t.Errorf("the fixed file still has the old diagnostics: %q", results["fixed"])
	}
	if _, err := os.Stat(filepath.Join(repoDir, "main.go")); err == nil {
		t.Error("main.go landed in the main checkout")
	}
}

func needWorktreeTool(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not installed", name)
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		t.Fatal(err)
	}
	return path
}
