//go:build integration

package lsp_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func needServer(t *testing.T, binary string) {
	t.Helper()
	if _, err := exec.LookPath(binary); err != nil {
		t.Skip(binary + " not found in PATH")
	}
}

func TestIntegrationRealGoplsDiagnosticsAndDefinition(t *testing.T) {
	needServer(t, "gopls")

	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeKode, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/lspdemo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := "package lspdemo\n\nfunc Helper(x int) int {\n\treturn x * 2\n}\n\nfunc Caller() int {\n\treturn Helper(21)\n}\n"
	if err := os.WriteFile(filepath.Join(repoDir, "demo.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := config.ResolveWorkspace(repoDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	cfg := config.DefaultConfig()
	cfg.Permissions.DefaultMode = "acceptEdits"
	if _, err := exec.LookPath("gofmt"); err == nil {
		cfg.Hooks.PostEdit = []config.PostEditHook{
			{
				Name:    "gofmt",
				Glob:    "*.go",
				Command: []string{"gofmt", "-w", "{file}"},
				Timeout: config.Duration(5 * time.Second),
			},
		}
	}

	mgr, err := lsp.NewManager(lsp.ManagerOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		DiagWait:      5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:           cfg.Permissions,
		WorktreeRoot:     ws.WorktreeRoot,
		HomeKodeDir:      ws.HomeDir,
		SandboxAvailable: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:              cfg,
		Workspace:           ws,
		WorkspaceRoot:       wsRoot,
		Authorizer:          auth,
		PostEditDiagnostics: mgr.PostEditDiagnostics,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(context.Background(), lsp.NewProvider(mgr, nil, reg.ChangeFiles)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Jump to definition of Helper from Caller() on line 8, column 9.
	defOut, err := reg.Execute(ctx, "lsp_query", json.RawMessage(`{"action":"definition","path":"demo.go","line":8,"column":10}`))
	if err != nil || defOut.IsError || !strings.Contains(defOut.Content, "demo.go:3:6") {
		t.Fatalf("real gopls definition = (%+v, %v), want demo.go:3:6", defOut, err)
	}

	// 2. Read then edit demo.go to introduce a real type error ("wrongType") and poorly formatted spacing.
	if _, err := reg.Execute(ctx, "read_file", json.RawMessage(`{"path":"demo.go"}`)); err != nil {
		t.Fatal(err)
	}
	badEdit, _ := json.Marshal(map[string]any{
		"path":     "demo.go",
		"old_text": "return Helper(21)",
		"new_text": "return   Helper(\"not-an-int\")",
	})
	editOut, err := reg.Execute(ctx, "edit_file", badEdit)
	if err != nil || editOut.IsError {
		t.Fatalf("edit_file with real gopls: %+v %v", editOut, err)
	}
	if !strings.Contains(editOut.Content, "lsp diagnostics (gopls:") || !strings.Contains(editOut.Content, "demo.go:8:") {
		t.Fatalf("expected real gopls type diagnostic on demo.go:8, got:\n%s", editOut.Content)
	}

	// 3. An edit that leaves the same error in place still reports it for the
	// new version rather than a pending note.
	sameErr, _ := json.Marshal(map[string]any{
		"path":     "demo.go",
		"old_text": "func Caller() int {",
		"new_text": "// Caller calls Helper.\nfunc Caller() int {",
	})
	sameOut, err := reg.Execute(ctx, "edit_file", sameErr)
	if err != nil || sameOut.IsError {
		t.Fatalf("second edit_file with real gopls: %+v %v", sameOut, err)
	}
	if !strings.Contains(sameOut.Content, "demo.go:9:") || strings.Contains(sameOut.Content, "pending") {
		t.Fatalf("expected the unchanged error, now on demo.go:9, got:\n%s", sameOut.Content)
	}

	// An edit elsewhere leaves the error byte-for-byte identical; gopls still
	// publishes for the new version, so no pending note.
	sameDiag, _ := json.Marshal(map[string]any{
		"path":     "demo.go",
		"old_text": "return x * 2",
		"new_text": "return x * 3",
	})
	sameDiagOut, err := reg.Execute(ctx, "edit_file", sameDiag)
	if err != nil || sameDiagOut.IsError {
		t.Fatalf("third edit_file with real gopls: %+v %v", sameDiagOut, err)
	}
	if !strings.Contains(sameDiagOut.Content, "demo.go:9:") || strings.Contains(sameDiagOut.Content, "pending") {
		t.Fatalf("expected the identical error on demo.go:9, got:\n%s", sameDiagOut.Content)
	}

	// 4. Restart shuts gopls down without reporting its own cancel as an error.
	if err := mgr.Restart(); err != nil {
		t.Fatalf("Restart with real gopls: %v", err)
	}
}

// Trusting a project for language servers must still never run its build.rs:
// rust-analyzer starts a cargo check on workspace load that would run it, and
// a repository rust-analyzer.toml must not turn build scripts, proc macros or
// cargo check back on.
func TestIntegrationTrustedRustAnalyzerNeverRunsBuildScripts(t *testing.T) {
	needServer(t, "rust-analyzer")
	const enableAll = "checkOnSave = true\n\n[cargo.buildScripts]\nenable = true\n\n[procMacro]\nenable = true\n"
	for name, extra := range map[string]map[string]string{
		"plain crate":                   nil,
		"repository rust-analyzer.toml": {"rust-analyzer.toml": enableAll},
		"hidden .rust-analyzer.toml":    {".rust-analyzer.toml": enableAll},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			marker := filepath.Join(base, "build-script-ran")
			files := map[string]string{
				"build.rs": "fn main() { std::fs::write(" + strconv.Quote(marker) + ", \"ran\").unwrap(); }\n",
			}
			maps.Copy(files, extra)
			runTrustedRustAnalyzer(t, base, files)
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("rust-analyzer ran the repository's build.rs in a trusted project")
			}
		})
	}
}

// runTrustedRustAnalyzer starts rust-analyzer in a trusted crate made of
// files (plus Cargo.toml and src/lib.rs), syncs src/lib.rs and waits long
// enough for workspace loading, build scripts and cargo check to have run.
func runTrustedRustAnalyzer(t *testing.T, base string, files map[string]string) {
	t.Helper()
	repoDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	all := map[string]string{
		"Cargo.toml": "[package]\nname = \"trustdemo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs": "pub fn add(a: i32, b: i32) -> i32 { a + b }\n",
	}
	maps.Copy(all, files)
	for _, dir := range []string{filepath.Join(repoDir, ".git"), homeKode} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range all {
		full := filepath.Join(repoDir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	ws, err := config.ResolveWorkspace(repoDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })
	mgr, err := lsp.NewManager(lsp.ManagerOptions{
		Config:        config.DefaultConfig(),
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		DiagWait:      5 * time.Second,
		CallWait:      30 * time.Second,
		Approver:      trustingApprover{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, _, err := mgr.PostEditDiagnostics(ctx, "src/lib.rs", all["src/lib.rs"]); err != nil {
		t.Fatalf("PostEditDiagnostics: %v", err)
	}
	running := false
	for _, st := range mgr.Status() {
		running = running || (st.Language == "rust" && st.Running)
	}
	if !running {
		// A rustup shim without the component installed exits at once.
		t.Skipf("rust-analyzer did not start here: %+v", mgr.Status())
	}
	// Without the cargo check opt-out the build script ran about 3s after start.
	time.Sleep(10 * time.Second)
}

// realServers is a trusted workspace of files and the tools of its real
// language servers.
func realServers(t *testing.T, cfg config.Config, files map[string]string) (*lspTestEnv, *tools.Registry) {
	t.Helper()
	env := &lspTestEnv{ws: newLSPWorkspace(t)}
	for rel, content := range files {
		env.writeFile(t, rel, content)
	}
	root, err := os.OpenRoot(env.ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	env.mgr, err = lsp.NewManager(lsp.ManagerOptions{
		Config: cfg, Workspace: env.ws, WorkspaceRoot: root,
		DiagWait: 10 * time.Second, CallWait: 30 * time.Second, Approver: trustingApprover{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.mgr.Close() })
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config: cfg.Permissions, WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{Config: cfg, Workspace: env.ws, WorkspaceRoot: root, Authorizer: auth})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(t.Context(), lsp.NewProvider(env.mgr, auth, reg.ChangeFiles)); err != nil {
		t.Fatal(err)
	}
	return env, reg
}

func TestIntegrationRealGoplsAnswersEveryQuery(t *testing.T) {
	needServer(t, "gopls")
	cfg := config.DefaultConfig()
	cfg.Permissions.DenyPaths = []string{"secret/"}
	_, reg := realServers(t, cfg, map[string]string{
		"go.mod":           "module example.com/demo\n\ngo 1.24\n",
		"secret/secret.go": "package secret\n\n// Key opens the door.\nconst Key = \"hunter2\"\n",
		"shape.go": `package demo

import "example.com/demo/secret"

// Shape has an area.
type Shape interface {
	Area() float64
}

// Square is a Shape.
type Square struct{ side float64 }

func (s Square) Area() float64 { return mul(s.side, s.side) }

func mul(a, b float64) float64 { return a * b }

const door = secret.Key
`,
	})
	for _, tc := range []struct {
		query  string
		want   []string
		absent string
	}{
		{`"action":"definition","line":13,"column":41`, []string{"shape.go:15:6"}, ""},
		{`"action":"references","line":15,"column":6`, []string{"(2 results)", "shape.go:13:41", "shape.go:15:6"}, ""},
		{`"action":"implementation","line":6,"column":6`, []string{"shape.go:11:6"}, ""},
		{`"action":"hover","line":13,"column":9`, []string{"type Square struct", "Square is a Shape."}, ""},
		{`"action":"hover","line":17,"column":21`, []string{"the permission rules hide"}, "hunter2"},
		{`"action":"call_hierarchy","line":15,"column":6`, []string{"mul is called by (1)", "shape.go:13:41", "Area", "mul calls nothing"}, ""},
		{`"action":"document_symbol"`, []string{"6:6 interface Shape", "11:6 struct Square", "13:17 method (Square).Area", "15:6 function mul"}, ""},
		{`"action":"workspace_symbol","query":"Square"`, []string{"shape.go:11:6 struct Square"}, ""},
		{`"action":"workspace_symbol","query":"Key"`, []string{"no symbol matches"}, "secret.go"},
	} {
		out, err := reg.Execute(t.Context(), "lsp_query", json.RawMessage(`{"path":"shape.go",`+tc.query+`}`))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tc.want {
			if !strings.Contains(out.Content, want) {
				t.Errorf("%s: no %q in:\n%s", tc.query, want, out.Content)
			}
		}
		if tc.absent != "" && strings.Contains(out.Content, tc.absent) {
			t.Errorf("%s shows %q:\n%s", tc.query, tc.absent, out.Content)
		}
	}
}

func TestIntegrationRealGoplsRenamesAndFixes(t *testing.T) {
	needServer(t, "gopls")
	cfg := config.DefaultConfig()
	cfg.Permissions.DefaultMode = "acceptEdits"
	env, reg := realServers(t, cfg, map[string]string{
		"go.mod":    "module example.com/demo\n\ngo 1.24\n",
		"a.go":      "package demo\n\nfunc Helper(x int) int { return x }\n\ntype T struct{ A int }\n\nvar v = T{}\n\nfunc g() { println(\"é𝄞\", Helper(1)); /* 𝄞 */ Helper(2) }\n",
		"b/b.go":    "package b\n\nimport \"example.com/demo\"\n\nvar X = demo.Helper(3)\n",
		"a_test.go": "package demo\n\nimport \"testing\"\n\nfunc TestHelper(t *testing.T) { Helper(4) }\n",
	})
	callTool(t, reg, "read_file", map[string]any{"path": "a.go"})
	// The second call on the line, after characters of two and four bytes.
	if out := callTool(t, reg, "lsp_edit", map[string]any{"action": "rename", "path": "a.go", "line": 9, "column": 48, "new_name": "Assist"}); out.IsError {
		t.Fatal(out.Content)
	}
	for rel, want := range map[string]string{
		"a.go":      "func g() { println(\"é𝄞\", Assist(1)); /* 𝄞 */ Assist(2) }",
		"b/b.go":    "demo.Assist(3)",
		"a_test.go": "Assist(4)",
	} {
		if got := env.readFile(t, rel); !strings.Contains(got, want) || strings.Contains(got, "Helper(") && rel != "a_test.go" {
			t.Errorf("%s after the rename:\n%s", rel, got)
		}
	}
	if out := callTool(t, reg, "lsp_query", map[string]any{"action": "code_action", "path": "a.go", "line": 7, "column": 10}); !strings.Contains(out.Content, `"Fill T"`) {
		t.Errorf("code actions: %s", out.Content)
	}
	if out := callTool(t, reg, "lsp_edit", map[string]any{"action": "code_action", "path": "a.go", "line": 7, "column": 10, "title": "Fill T"}); out.IsError {
		t.Error(out.Content)
	}
	if got := env.readFile(t, "a.go"); !strings.Contains(got, "var v = T{\n\tA: 0,\n}\n") {
		t.Errorf("a.go after the action:\n%s", got)
	}
	if out := callTool(t, reg, "lsp_edit", map[string]any{"action": "rename", "path": "a.go", "line": 3, "column": 6, "new_name": "1st"}); !out.IsError || !strings.Contains(out.Content, "1st") {
		t.Errorf("a name that is none: %+v", out)
	}
}

func TestIntegrationClangdFromTheUsersConfig(t *testing.T) {
	needServer(t, "clangd")
	cfg := config.DefaultConfig()
	cfg.LSP.Servers = map[string]config.LSPServerConfig{"c": {Command: "clangd", Extensions: []string{".c", ".h"}}}
	env, reg := realServers(t, cfg, map[string]string{
		"add.h":  "int add(int a, int b);\n",
		"main.c": "#include \"add.h\"\n\nint main(void) {\n  return add(1, 2);\n}\n",
	})
	out, err := reg.Execute(t.Context(), "lsp_query", json.RawMessage(`{"action":"definition","path":"main.c","line":4,"column":10}`))
	if err != nil || !strings.Contains(out.Content, "add.h:1:5") {
		t.Errorf("definition of add = (%q, %v), want add.h:1:5", out.Content, err)
	}
	broken := "int main(void) {\n  return undeclared;\n}\n"
	env.writeFile(t, "main.c", broken)
	if diag, n, err := env.mgr.PostEditDiagnostics(t.Context(), "main.c", broken); err != nil || n != 1 {
		t.Errorf("diagnostics = (%q, %d, %v), want the undeclared name", diag, n, err)
	}
}

type trustingApprover struct{}

func (trustingApprover) CanAnswer() bool { return true }
func (trustingApprover) ApproveLanguageServers(context.Context, ui.LanguageServerPrompt) (bool, error) {
	return true, nil
}

// b.go breaks because a.go changed outside edit_file.
func TestIntegrationRealGoplsSeesFilesChangedOnDisk(t *testing.T) {
	needServer(t, "gopls")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const bSrc = "package demo\n\nfunc Caller() { Helper(21) }\n"
	run := func(openFirst string) string {
		env := &lspTestEnv{ws: newLSPWorkspace(t)}
		env.writeFile(t, "go.mod", "module example.com/demo\n\ngo 1.24\n")
		env.writeFile(t, "a.go", "package demo\n\nfunc Helper(x int) {}\n")
		env.writeFile(t, "b.go", bSrc)
		root, err := os.OpenRoot(env.ws.WorktreeRoot)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		mgr, err := lsp.NewManager(lsp.ManagerOptions{Config: config.DefaultConfig(), Workspace: env.ws, WorkspaceRoot: root, DiagWait: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		diag := func(rel string) string {
			out, err := mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: rel})
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
		env.writeFile(t, "c.go", "package demo\n")
		if openFirst != "" {
			_ = diag(openFirst)
		}
		env.writeFile(t, "a.go", "package demo\n\nfunc Helper(x string) {}\n")
		return diag("b.go")
	}
	control, unopened, stale := run(""), run("c.go"), run("a.go")
	if !strings.Contains(control, "[error]") {
		t.Fatalf("control run, with gopls started after the change, shows no error: %s", control)
	}
	if !strings.Contains(stale, "[error]") || !strings.Contains(unopened, "[error]") {
		t.Fatalf("a.go changed Helper(int) to Helper(string) on disk; b.go still calls Helper(21)\ngopls started after the change: %s\ngopls running, a.go never opened: %s\ngopls running, a.go opened earlier: %s", control, unopened, stale)
	}
}
