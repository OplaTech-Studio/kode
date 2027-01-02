package lsp_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/lsp"
)

// TestLSPStdioHelperProcess is the language server the default starter runs:
// the test binary itself, speaking LSP on its stdin and stdout.
func TestLSPStdioHelperProcess(t *testing.T) {
	if os.Getenv("KODE_LSP_STDIO_HELPER") == "" {
		return
	}
	if why := os.Getenv("KODE_LSP_STDIO_FAILS"); why != "" {
		_, _ = os.Stderr.WriteString("info: looking\n" + why + "\n")
		os.Exit(1)
	}
	_, _ = os.Stderr.WriteString("lsp helper up\n")
	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	for {
		msg, code, ok := readHelperFrame(in)
		if !ok {
			os.Exit(code)
		}
		code, ok = answerHelperMessage(out, msg)
		if !ok {
			os.Exit(code)
		}
	}
}

func readHelperFrame(in *bufio.Reader) (map[string]json.RawMessage, int, bool) {
	contentLen := -1
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return nil, 0, false
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		if after, ok := strings.CutPrefix(strings.ToLower(line), "content-length:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(after))
			if err != nil {
				return nil, 1, false
			}
			contentLen = n
		}
	}
	if contentLen < 0 {
		return nil, 1, false
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(in, buf); err != nil {
		return nil, 0, false
	}
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(buf, &msg); err != nil {
		return map[string]json.RawMessage{}, 0, true
	}
	return msg, 0, true
}

func answerHelperMessage(out *bufio.Writer, msg map[string]json.RawMessage) (int, bool) {
	var method string
	_ = json.Unmarshal(msg["method"], &method)
	id, hasID := msg["id"]
	if !hasID {
		if method == "exit" {
			return 0, false
		}
		return 0, true
	}
	var result any
	if method == "initialize" {
		result = map[string]any{"capabilities": map[string]any{"textDocumentSync": 1, "definitionProvider": true}}
	} else if method != "shutdown" && method != "textDocument/definition" {
		if err := writeHelperFrame(out, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "no such method"}}); err != nil {
			return 1, false
		}
		return 0, true
	}
	if err := writeHelperFrame(out, map[string]any{"jsonrpc": "2.0", "id": id, "result": result}); err != nil {
		return 1, false
	}
	return 0, true
}

func writeHelperFrame(out *bufio.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "Content-Length: %d\r\n\r\n", len(raw)); err != nil {
		return err
	}
	if _, err := out.Write(raw); err != nil {
		return err
	}
	return out.Flush()
}

func testLSPConfig() config.Config {
	cfg := config.DefaultConfig()
	cfg.LSP.Enabled = true
	cfg.LSP.Servers = map[string]config.LSPServerConfig{
		"go": {
			Command: "kode-test-lsp", Args: []string{"-test.run=^TestLSPStdioHelperProcess$"},
			Extensions: []string{".go"}, LanguageID: "go",
		},
	}
	return cfg
}

// With no Starter given, the manager runs its language server as a real
// process over stdin/stdout and answers a query from it.
func TestDefaultManagerRunsItsLanguageServerProcess(t *testing.T) {
	t.Setenv("KODE_LSP_STDIO_HELPER", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ws := newLSPWorkspace(t)
	if err := os.WriteFile(filepath.Join(ws.WorktreeRoot, "main.go"), []byte("package main\n\nfunc f() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	mgr, err := lsp.NewManager(lsp.ManagerOptions{
		Config:        testLSPConfig(),
		Workspace:     ws,
		WorkspaceRoot: root,
		LookPath:      func(string) (string, error) { return exe, nil },
		Approver:      &fakeLSPApprover{canAnswer: true, answer: true},
		CallWait:      20 * time.Second,
		DiagWait:      time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryDefinition, Path: "main.go", Line: 3, Column: 6})
	if err != nil {
		t.Fatalf("Query against the helper process: %v", err)
	}
	if !strings.Contains(out, "no locations found") {
		t.Errorf("Query = %q, want the helper's empty answer", out)
	}
	var found bool
	for _, st := range mgr.Status() {
		if st.Language == "go" {
			found = st.Running && st.Binary == "kode-test-lsp" && st.OpenDocuments == 1
		}
	}
	if !found {
		t.Errorf("Status = %+v, want the helper go server running with the open file", mgr.Status())
	}
	if err := mgr.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// A server that does not start is a failed start, which the query does not wait for, and says why:
// "EOF" is no reason, and another start does not help where a part is not installed.
func TestDefaultStarterReportsAServerThatDoesNotStart(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	notExec := filepath.Join(t.TempDir(), "kode-test-lsp")
	if err := os.WriteFile(notExec, []byte("plain file, not a program"), 0o644); err != nil {
		t.Fatal(err)
	}
	const missing = "error: 'rust-analyzer' is not installed for the toolchain 'stable'"
	t.Setenv("KODE_LSP_STDIO_HELPER", "1")
	t.Setenv("KODE_LSP_STDIO_FAILS", missing)
	for name, c := range map[string]struct{ program, want string }{
		"no program":          {notExec, "failed to start: "},
		"a program that ends": {exe, "failed to start: it ended at once: " + missing + ";"},
	} {
		t.Run(name, func(t *testing.T) {
			ws := newLSPWorkspace(t)
			root, err := os.OpenRoot(ws.WorktreeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })
			if err := os.WriteFile(filepath.Join(ws.WorktreeRoot, "main.go"), []byte("package main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var hints []string
			mgr, err := lsp.NewManager(lsp.ManagerOptions{
				Config:        testLSPConfig(),
				Workspace:     ws,
				WorkspaceRoot: root,
				LookPath:      func(string) (string, error) { return c.program, nil },
				Approver:      &fakeLSPApprover{canAnswer: true, answer: true},
				CallWait:      5 * time.Second,
				OnHint:        func(h string) { hints = append(hints, h) },
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mgr.Close() })
			_, err = mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryDefinition, Path: "main.go", Line: 1, Column: 1})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Query = %v, want %q", err, c.want)
			}
			if !strings.Contains(strings.Join(hints, "\n"), c.want) {
				t.Errorf("hints = %q, want %q", hints, c.want)
			}
		})
	}
}

func TestNewManagerWithoutStarterFillsDefaultsAndRejectsBadOptions(t *testing.T) {
	t.Parallel()

	if _, err := lsp.NewManager(lsp.ManagerOptions{Workspace: newLSPWorkspace(t)}); err == nil {
		t.Error("NewManager accepted a nil WorkspaceRoot")
	}
	ws := newLSPWorkspace(t)
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	mgr, err := lsp.NewManager(lsp.ManagerOptions{Config: testLSPConfig(), Workspace: ws, WorkspaceRoot: root})
	if err != nil {
		t.Fatalf("NewManager with defaults: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// A nil manager is the same as no language server at all.
func TestNilManagerDoesNothingAndReportsNoServer(t *testing.T) {
	t.Parallel()

	var mgr *lsp.Manager
	if got := mgr.Status(); got != nil {
		t.Errorf("Status on nil = %+v", got)
	}
	if err := mgr.Restart(); err != nil {
		t.Errorf("Restart on nil = %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Errorf("Close on nil = %v", err)
	}
	if _, err := mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryDefinition, Path: "a.go"}); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Errorf("Query on nil = %v", err)
	}
	if _, err := mgr.Edits(t.Context(), lsp.EditRequest{Action: "rename", NewName: "y"}); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Errorf("Edits on nil = %v", err)
	}
}

// With language servers turned off, a query says so as plain output and an edit
// refuses with the same reason.
func TestDisabledServerRefusesQueryAndEdit(t *testing.T) {
	t.Parallel()

	ws := newLSPWorkspace(t)
	if err := os.WriteFile(filepath.Join(ws.WorktreeRoot, "a.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	cfg := config.DefaultConfig()
	cfg.LSP.Enabled = false
	mgr, err := lsp.NewManager(lsp.ManagerOptions{Config: cfg, Workspace: ws, WorkspaceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	out, err := mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryDefinition, Path: "a.go", Line: 1, Column: 1})
	if err != nil || !strings.Contains(out, "language servers are disabled") {
		t.Errorf("Query with servers disabled = %q, %v", out, err)
	}
	list, err := lsp.NewProvider(mgr, nil, nil).Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	res, err := list[1].Execute(t.Context(), json.RawMessage(`{"action":"rename","path":"a.go","line":1,"column":1,"new_name":"y"}`))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "language servers are disabled") {
		t.Errorf("edit with servers disabled = %+v, %v", res, err)
	}
}

func TestPostEditDiagnosticsSkipsWhatItCannotSend(t *testing.T) {
	t.Parallel()

	env := newLSPTestEnv(t, lspEnvOptions{})
	big := strings.Repeat("x", maxTestDocumentBytes) + "y"
	if out, n, err := env.mgr.PostEditDiagnostics(t.Context(), "a.go", big); err != nil || out != "" || n != 0 {
		t.Errorf("huge content = %q, %d, %v; want nothing sent", out, n, err)
	}
	if out, n, err := env.mgr.PostEditDiagnostics(t.Context(), "notes.txt", "hello"); err != nil || out != "" || n != 0 {
		t.Errorf("unknown language = %q, %d, %v; want nothing sent", out, n, err)
	}
	for _, tc := range []struct {
		name, rel, content string
		setup              func(t *testing.T, rel string)
	}{
		{name: "missing file", rel: "d.go", content: "package d\n"},
		{name: "binary file", rel: "bin.go", content: "a\x00b", setup: func(t *testing.T, rel string) {
			if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, rel), []byte("a\x00b"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "oversized file", rel: "big.go", content: "package big\n", setup: func(t *testing.T, rel string) {
			if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, rel), []byte(strings.Repeat("x", maxTestDocumentBytes+1)), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "directory named like a file", rel: "dir.go", content: "package dir\n", setup: func(t *testing.T, rel string) {
			if err := os.MkdirAll(filepath.Join(env.ws.WorktreeRoot, rel), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup(t, tc.rel)
			}
			if out, n, err := env.mgr.PostEditDiagnostics(t.Context(), tc.rel, tc.content); err != nil || out != "" || n != 0 {
				t.Errorf("PostEditDiagnostics(%s) = %q, %d, %v; want nothing sent", tc.rel, out, n, err)
			}
		})
	}
}

func TestPostEditSendsTypeScriptDialectsWithContent(t *testing.T) {
	t.Parallel()

	env := newLSPTestEnv(t, lspEnvOptions{diagWait: time.Second, approver: &fakeLSPApprover{canAnswer: true, answer: true}})
	for _, rel := range []string{"a.tsx", "b.js", "c.jsx", "d.mjs", "e.cts"} {
		content := "const x: number = 1\n"
		env.writeFile(t, rel, content)
		if out, _, err := env.mgr.PostEditDiagnostics(t.Context(), rel, content); err != nil || out != "" {
			t.Errorf("%s: %q, %v", rel, out, err)
		}
		changed := content + "\n"
		env.writeFile(t, rel, changed)
		if out, _, err := env.mgr.PostEditDiagnostics(t.Context(), rel, changed); err != nil || out != "" {
			t.Errorf("%s second edit: %q, %v", rel, out, err)
		}
	}
	if !env.server(0).hasEvent("didOpen") {
		t.Errorf("server events = %v, want didOpen for the TypeScript files", env.server(0).eventsCopy())
	}
}

const maxTestDocumentBytes = 1 << 20
