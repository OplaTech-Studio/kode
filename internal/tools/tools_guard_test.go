package tools_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// homeWorkspace builds a workspace rooted at a fake $HOME that contains
// ~/.kode/.env and a .git directory, the layout where spelling checks fail.
func homeWorkspace(t *testing.T, approver tools.Approver, runner tools.CommandRunner) (*tools.Registry, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kodeDir := filepath.Join(home, ".kode")
	for _, dir := range []string{kodeDir, filepath.Join(home, ".git", "hooks")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(kodeDir, ".env"), []byte("KODE_API_KEY=sk-home-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws, err := config.ResolveWorkspace(home, kodeDir)
	if err != nil {
		t.Fatal(err)
	}
	ws.UserHomeDir = home
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	cfg := config.Config{Permissions: config.PermissionsConfig{DefaultMode: "acceptEdits"}}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if runner == nil {
		runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{}, nil
		}
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		ReadTracker:   tools.NewReadTracker(),
		Approver:      approver,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Runner:        runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	return reg, home
}

func TestProtectedPathsBlockedByIdentity(t *testing.T) {
	t.Parallel()

	var prompts atomic.Int32
	approver := &fakeApprover{
		interactive: true,
		onExtRead: func(ui.ExternalReadPrompt) (bool, error) {
			prompts.Add(1)
			return true, nil
		},
	}
	reg, home := homeWorkspace(t, approver, nil)
	if err := os.Symlink(".git", filepath.Join(home, "g")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".kode", filepath.Join(home, "k")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "notes.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	reads := []string{
		".KODE/.env",
		".Kode/.env",
		"k/.env",
		filepath.Join(home, ".KODE", ".env"),
		filepath.Join(home, "k", ".env"),
		"sub/../.KODE/.env",
	}
	for _, p := range reads {
		out, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": p}))
		if err != nil {
			t.Fatalf("read_file %s: %v", p, err)
		}
		if !out.IsError || strings.Contains(out.Content, "sk-home-secret") {
			t.Errorf("read_file %s was not blocked: %+v", p, out)
		}
	}

	writes := map[string]string{
		".KODE/permissions.yaml":                      filepath.Join(home, ".kode", "permissions.yaml"),
		"k/permissions.yaml":                          filepath.Join(home, ".kode", "permissions.yaml"),
		".GIT/hooks/pre-commit":                       filepath.Join(home, ".git", "hooks", "pre-commit"),
		"g/hooks/x":                                   filepath.Join(home, ".git", "hooks", "x"),
		filepath.Join(home, ".Git", "config"):         filepath.Join(home, ".git", "config"),
		filepath.Join(home, "g", "hooks", "post-mrg"): filepath.Join(home, ".git", "hooks", "post-mrg"),
	}
	if _, err := os.Stat(filepath.Join(home, ".KODE")); err != nil {
		// Case-sensitive filesystem: .KODE is an ordinary new directory there.
		delete(writes, ".KODE/permissions.yaml")
	}
	for p, landed := range writes {
		out, err := reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": p, "content": "allow_commands: [curl]\n"}))
		if err != nil {
			t.Fatalf("write_file %s: %v", p, err)
		}
		if !out.IsError {
			t.Errorf("write_file %s was not blocked: %+v", p, out)
		}
		if _, statErr := os.Stat(landed); statErr == nil {
			t.Errorf("write_file %s created %s", p, landed)
		}
	}

	grepOut, err := reg.Execute(ctx, "grep", mustJSON(t, map[string]any{"pattern": "KODE_API_KEY|needle"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(grepOut.Content, "sk-home-secret") || !strings.Contains(grepOut.Content, "notes.txt") {
		t.Errorf("grep must find notes.txt and skip ~/.kode:\n%s", grepOut.Content)
	}
	for _, sub := range []string{".KODE", "k", ".GIT", "g"} {
		out, err := reg.Execute(ctx, "grep", mustJSON(t, map[string]any{"pattern": ".", "path": sub}))
		if err != nil {
			t.Fatal(err)
		}
		if !out.IsError || strings.Contains(out.Content, "sk-home-secret") {
			t.Errorf("grep path=%s was not blocked: %+v", sub, out)
		}
	}
	globOut, err := reg.Execute(ctx, "glob", mustJSON(t, map[string]any{"pattern": "**/.env"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(globOut.Content, ".env") && !strings.Contains(globOut.Content, "no files matched") {
		t.Errorf("glob listed a file inside ~/.kode:\n%s", globOut.Content)
	}

	if got := prompts.Load(); got != 0 {
		t.Errorf("protected paths must be refused without prompting, got %d prompts", got)
	}
}

func TestExternalKodeHomeReadRefusedWithoutPrompt(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")

	var prompts atomic.Int32
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Approver: &fakeApprover{interactive: true, onExtRead: func(ui.ExternalReadPrompt) (bool, error) {
			prompts.Add(1)
			return true, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	// The case-folded path names the kode home only on a case-insensitive
	// filesystem (the macOS default); elsewhere it is an ordinary outside path.
	upper := filepath.Join(filepath.Dir(env.ws.HomeDir), ".KODE", ".env")
	homeInfo, err := os.Stat(env.ws.HomeDir)
	if err != nil {
		t.Fatal(err)
	}
	if upperInfo, err := os.Stat(filepath.Dir(upper)); err != nil || !os.SameFile(homeInfo, upperInfo) {
		t.Skipf("filesystem is case-sensitive: %s is not the kode home", filepath.Dir(upper))
	}
	out, err := reg.Execute(context.Background(), "read_file", mustJSON(t, map[string]any{"path": upper}))
	if err != nil {
		t.Fatal(err)
	}
	if !out.IsError || strings.Contains(out.Content, "sk-secret-123") {
		t.Fatalf("external read of %s was not blocked: %+v", upper, out)
	}
	if prompts.Load() != 0 {
		t.Fatalf("external read of kode home must not prompt, got %d prompts", prompts.Load())
	}
}

func TestExternalReadFileOnlyGrantsNoDirectory(t *testing.T) {
	outside := t.TempDir()
	t.Setenv("HOME", filepath.Dir(outside)) // the tests may themselves run below a hidden directory
	env := setupTestSuiteEnv(t, "default")
	for _, name := range []string{"a.txt", "b.txt", ".env"} {
		if err := os.WriteFile(filepath.Join(outside, name), []byte("content of "+name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var prompts atomic.Int32
	scope := ui.ReadFileOnly
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Approver: &fakeApprover{interactive: true, onExtReadScope: func(ui.ExternalReadPrompt) (ui.ReadScope, error) {
			prompts.Add(1)
			return scope, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	ctx := context.Background()

	read := func(name string) tools.CallOutput {
		t.Helper()
		out, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": filepath.Join(outside, name)}))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	if out := read("a.txt"); out.IsError || !strings.Contains(out.Content, "content of a.txt") {
		t.Fatalf("file-only read failed: %+v", out)
	}
	if out := read("a.txt"); out.IsError {
		t.Fatalf("second file-only read failed: %+v", out)
	}
	if got := prompts.Load(); got != 2 {
		t.Fatalf("file-only approval must not be remembered: got %d prompts, want 2", got)
	}

	scope = ui.ReadDirectory
	if out := read("a.txt"); out.IsError {
		t.Fatalf("directory read failed: %+v", out)
	}
	if out := read("b.txt"); out.IsError || !strings.Contains(out.Content, "content of b.txt") {
		t.Fatalf("directory grant did not cover b.txt: %+v", out)
	}
	if got := prompts.Load(); got != 3 {
		t.Fatalf("directory approval must be remembered: got %d prompts, want 3", got)
	}
	if read(".env"); prompts.Load() != 4 {
		t.Errorf("a hidden file goes with the directory: %d prompts, want 4", prompts.Load())
	}
}

// What lies on the way to a file is looked at again after the question about it.
func TestADirectoryThatBecomesALinkWhileTheUserIsAsked(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	git, dir := filepath.Join(env.ws.WorktreeRoot, ".git"), filepath.Join(env.ws.WorktreeRoot, "docs")
	for _, d := range []string{git, dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onEdit: func(ui.EditPrompt) (ui.ApprovalResult, error) {
			if err := errors.Join(os.Remove(dir), os.Symlink(git, dir)); err != nil {
				t.Error(err)
			}
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
	})
	out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, map[string]any{"path": "docs/config", "content": "[core]\n"}))
	if err != nil || !out.IsError {
		t.Errorf("the write gives %+v, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(git, "config")); err == nil {
		t.Error("it went into git's own files")
	}
}

// Who reads the start of a small file reads on to its end, so it comes at once.
func TestASmallFileIsShownWhole(t *testing.T) {
	t.Parallel()
	file := func(lines, width int) string { return strings.Repeat(strings.Repeat("x", width)+"\n", lines) }
	for _, tc := range []struct {
		name            string
		content         string
		start, end      int
		first, last, of int
	}{
		{"short lines", file(1800, 4), 0, 0, 1, 1800, 1800},
		{"a page of a large file", file(1800, 40), 0, 0, 1, 200, 1800},
		{"the rest of a large file", file(1800, 40), 1500, 0, 1500, 1800, 1800},
		{"many short lines asked for", file(1800, 4), 10, 1000, 10, 1000, 1800},
		{"many long lines asked for", file(1800, 40), 10, 1000, 10, 509, 1800},
		{"the end before the start", file(1800, 4), 10, 5, 10, 10, 1800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text, first, last, of := tools.NumberedLines("a", tc.content, tc.start, tc.end, 0)
			if first != tc.first || last != tc.last || of != tc.of {
				t.Errorf("lines %d-%d of %d", first, last, of)
			}
			if more := strings.Contains(text, "more lines; pass start_line="); more != (last < of) {
				t.Errorf("says that there is more: %v", more)
			}
		})
	}
}

func TestReadFileByteBudgetAndLineCap(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, "min.js"), []byte(strings.Repeat("x", 9<<20)), 0o644); err != nil {
		t.Fatal(err)
	}
	var wide strings.Builder
	for i := range 400 {
		_, _ = fmt.Fprintf(&wide, "%04d %s\n", i, strings.Repeat("y", 1000))
	}
	if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, "wide.txt"), []byte(wide.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	out, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "min.js"}))
	if err != nil || out.IsError {
		t.Fatalf("read min.js: %+v %v", out, err)
	}
	if len(out.Content) > 70<<10 {
		t.Fatalf("single-line file produced %d bytes of output, want <= 64 KiB plus notes", len(out.Content))
	}
	if !strings.Contains(out.Content, "line truncated") {
		t.Fatalf("missing per-line truncation note:\n%.300s", out.Content)
	}

	out, err = reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "wide.txt", "start_line": 1, "end_line": 400}))
	if err != nil || out.IsError {
		t.Fatalf("read wide.txt: %+v %v", out, err)
	}
	if len(out.Content) > 70<<10 {
		t.Fatalf("wide file produced %d bytes, want <= 64 KiB plus notes", len(out.Content))
	}
	if !strings.Contains(out.Content, "start_line=") {
		t.Fatalf("byte budget note must tell the model where to continue:\n%s", out.Content[len(out.Content)-300:])
	}
}

func TestGlobExponentialPatternFinishesUnderDeadline(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	deep := env.ws.WorktreeRoot
	for range 40 {
		deep = filepath.Join(deep, "a")
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "c"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	pattern := strings.Repeat("**/a/", 20) + "b"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	out, err := reg.Execute(ctx, "glob", mustJSON(t, map[string]any{"pattern": pattern}))
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("glob ran %s past a 2s deadline", elapsed)
	}
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if !strings.Contains(out.Content, "no files matched") {
		t.Fatalf("unexpected glob output: %+v", out)
	}

	// The memoized matcher must still match deep paths correctly.
	out, err = reg.Execute(context.Background(), "glob", mustJSON(t, map[string]any{"pattern": strings.Repeat("**/a/", 20) + "c"}))
	if err != nil || !strings.Contains(out.Content, "/c") {
		t.Fatalf("glob missed the deep file: %+v %v", out, err)
	}
}

func TestGlobHonorsCancelledContext(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := reg.Execute(ctx, "glob", mustJSON(t, map[string]any{"pattern": "**"})); !errors.Is(err, context.Canceled) {
		t.Fatalf("glob with cancelled ctx: err = %v, want context.Canceled", err)
	}
}

func TestHookRefusesEmbeddedFilePlaceholder(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostEdit = []config.PostEditHook{
		{Name: "shfmt", Glob: "*.go", Command: []string{"sh", "-c", "gofmt -w {file}"}},
		{Name: "fmt", Glob: "*.go", Command: []string{"gofmt", "-w", "{file}"}},
	}
	var argvs [][]string
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			argvs = append(argvs, append([]string{spec.Path}, spec.Args...))
			return procgroup.Result{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	name := "x;touch PWNED;.go"
	out, err := reg.Execute(context.Background(), "write_file", mustJSON(t, map[string]any{"path": name, "content": "package x\n"}))
	if err != nil || out.IsError {
		t.Fatalf("write_file: %+v %v", out, err)
	}
	if len(argvs) != 1 || argvs[0][0] != "gofmt" || argvs[0][2] != name {
		t.Fatalf("only the whole-token hook may run, with the file as its own argument; ran %q", argvs)
	}
	if !strings.Contains(out.Content, "shfmt") || !strings.Contains(out.Content, "{file}") {
		t.Fatalf("refused hook must be reported to the model:\n%s", out.Content)
	}
}

func TestShellWithoutSandboxAlwaysAsks(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")

	var runs, prompts atomic.Int32
	approve := false
	newReg := func(interactive bool) *tools.Registry {
		reg, err := tools.NewCoreRegistry(tools.CoreOptions{
			Config:        env.cfg,
			Workspace:     env.ws,
			WorkspaceRoot: env.wsRoot,
			Authorizer:    env.authorizer,
			ReadTracker:   env.tracker,
			SandboxStatus: sandbox.Status{Available: false},
			Approver: &fakeApprover{interactive: interactive, onShell: func(req ui.ShellPrompt) (ui.ApprovalResult, error) {
				prompts.Add(1)
				if !strings.Contains(req.Reason, "sandbox") {
					t.Errorf("prompt reason must mention the missing sandbox: %q", req.Reason)
				}
				return ui.ApprovalResult{Approved: approve, Choice: ui.ChoiceYes}, nil
			}},
			Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
				runs.Add(1)
				return procgroup.Result{}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		return reg
	}
	ctx := context.Background()
	args := mustJSON(t, map[string]any{"command": "git status"})

	out, err := newReg(false).Execute(ctx, "bash", args)
	if err != nil || !out.IsError || runs.Load() != 0 {
		t.Fatalf("non-interactive unsandboxed run must be refused: %+v %v runs=%d", out, err, runs.Load())
	}
	reg := newReg(true)
	if out, err = reg.Execute(ctx, "bash", args); err != nil || !out.UserRejected || runs.Load() != 0 || prompts.Load() != 1 {
		t.Fatalf("rejected unsandboxed run must not execute: %+v %v runs=%d prompts=%d", out, err, runs.Load(), prompts.Load())
	}
	approve = true
	if out, err = reg.Execute(ctx, "bash", args); err != nil || out.IsError || runs.Load() != 1 {
		t.Fatalf("approved unsandboxed run must execute: %+v %v runs=%d", out, err, runs.Load())
	}
}

func TestApprovalInterruptCancelsTurn(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	outside := filepath.Join(t.TempDir(), "o.txt")
	if err := os.WriteFile(outside, []byte("o\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	approver := &fakeApprover{interactive: true}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Approver:      approver,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	ctx := context.Background()

	calls := []struct {
		tool string
		args map[string]any
	}{
		{"write_file", map[string]any{"path": "new.txt", "content": "x"}},
		{"bash", map[string]any{"command": "curl example.com"}},
		{"read_file", map[string]any{"path": outside}},
	}

	interrupt := func() {
		approver.onEdit = func(ui.EditPrompt) (ui.ApprovalResult, error) {
			return ui.ApprovalResult{}, ui.ErrInputInterrupted
		}
		approver.onShell = func(ui.ShellPrompt) (ui.ApprovalResult, error) {
			return ui.ApprovalResult{}, ui.ErrInputInterrupted
		}
		approver.onExtReadScope = func(ui.ExternalReadPrompt) (ui.ReadScope, error) {
			return ui.ReadDenied, ui.ErrInputInterrupted
		}
	}
	interrupt()
	for _, c := range calls {
		if _, err := reg.Execute(ctx, c.tool, mustJSON(t, c.args)); !errors.Is(err, ui.ErrInputInterrupted) {
			t.Errorf("%s: Ctrl+C at the prompt must cancel the turn, got err=%v", c.tool, err)
		}
	}

	approver.onEdit = func(ui.EditPrompt) (ui.ApprovalResult, error) {
		return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: "use a.txt"}, nil
	}
	approver.onShell = func(ui.ShellPrompt) (ui.ApprovalResult, error) {
		return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: "no network"}, nil
	}
	approver.onExtReadScope = func(ui.ExternalReadPrompt) (ui.ReadScope, error) { return ui.ReadDenied, nil }
	for _, c := range calls {
		out, err := reg.Execute(ctx, c.tool, mustJSON(t, c.args))
		if err != nil || !out.UserRejected {
			t.Errorf("%s: a plain rejection must be a tool result, got out=%+v err=%v", c.tool, out, err)
		}
		if c.tool != "read_file" && out.Feedback == "" {
			t.Errorf("%s: rejection feedback lost: %+v", c.tool, out)
		}
	}
}

func TestWriteAndEditRefuseRuleFileSymlinksWithoutPrompting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		file  string
		setup func(t *testing.T, worktree, kodeHome, outside string)
	}{
		{
			name: "AGENTS.md symlink to outside file",
			file: "AGENTS.md",
			setup: func(t *testing.T, worktree, _, outside string) {
				if err := os.Symlink(outside, filepath.Join(worktree, "AGENTS.md")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "CLAUDE.md symlink to outside file",
			file: "CLAUDE.md",
			setup: func(t *testing.T, worktree, _, outside string) {
				if err := os.Symlink(outside, filepath.Join(worktree, "CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "CLAUDE.md dangling symlink outside workspace",
			file: "CLAUDE.md",
			setup: func(t *testing.T, worktree, _, outside string) {
				if err := os.Symlink(outside+".missing", filepath.Join(worktree, "CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "AGENTS.md symlink into kode home",
			file: "AGENTS.md",
			setup: func(t *testing.T, worktree, kodeHome, _ string) {
				if err := os.WriteFile(filepath.Join(kodeHome, ".env"), []byte("KODE_API_KEY=sk-secret\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(kodeHome, ".env"), filepath.Join(worktree, "AGENTS.md")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "CLAUDE.md symlink to in-workspace file",
			file: "CLAUDE.md",
			setup: func(t *testing.T, worktree, _, _ string) {
				if err := os.WriteFile(filepath.Join(worktree, "inner.md"), []byte("keep\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("inner.md", filepath.Join(worktree, "CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "CLAUDE.md dangling symlink inside workspace",
			file: "CLAUDE.md",
			setup: func(t *testing.T, worktree, _, _ string) {
				if err := os.Symlink("missing-inner.md", filepath.Join(worktree, "CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "default")
			outside := filepath.Join(t.TempDir(), "victim.md")
			if err := os.WriteFile(outside, []byte("victim\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, env.ws.WorktreeRoot, env.ws.HomeDir, outside)

			var editPrompts atomic.Int32
			approver := &fakeApprover{
				interactive: true,
				onEdit: func(ui.EditPrompt) (ui.ApprovalResult, error) {
					editPrompts.Add(1)
					return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
				},
			}
			reg, err := tools.NewCoreRegistry(tools.CoreOptions{
				Config:        env.cfg,
				Workspace:     env.ws,
				WorkspaceRoot: env.wsRoot,
				Authorizer:    env.authorizer,
				ReadTracker:   env.tracker,
				Approver:      approver,
				SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
				Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					return procgroup.Result{}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reg.Close() })

			ctx := context.Background()
			// Seed ReadTracker in case an in-workspace read succeeds before write/edit.
			_, _ = reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": tc.file}))

			wOut, err := reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{
				"path":    tc.file,
				"content": "overwritten\n",
			}))
			if err != nil || !wOut.IsError {
				t.Fatalf("write_file(%s) = (%+v, %v), want error", tc.file, wOut, err)
			}
			eOut, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
				"path":     tc.file,
				"old_text": "keep",
				"new_text": "changed",
			}))
			if err != nil || !eOut.IsError {
				t.Fatalf("edit_file(%s) = (%+v, %v), want error", tc.file, eOut, err)
			}
			if got := editPrompts.Load(); got != 0 {
				t.Fatalf("ApproveEdit called %d times on symbolic link %s, want 0", got, tc.file)
			}
			if got, _ := os.ReadFile(outside); string(got) != "victim\n" {
				t.Fatalf("outside victim modified: %q", got)
			}
			if _, statErr := os.Lstat(outside + ".missing"); statErr == nil {
				t.Fatalf("dangling outside target created")
			}
			if inner, readErr := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "inner.md")); readErr == nil && string(inner) != "keep\n" {
				t.Fatalf("in-workspace symlink target modified: %q", inner)
			}
			if _, statErr := os.Lstat(filepath.Join(env.ws.WorktreeRoot, "missing-inner.md")); statErr == nil {
				t.Fatalf("dangling in-workspace symlink target created")
			}
		})
	}
}

// In auto mode a file outside the workspace is a question only when the user
// named it; for any other the model gets the reason and the turn goes on.
func TestReadFileInAutoModeAsksOnlyForPlacesTheUserNamed(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	outside := filepath.Join(t.TempDir(), "reports-2026")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(outside, "a.txt")
	if err := os.WriteFile(file, []byte("content of a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var prompts atomic.Int32
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.authorizer, ReadTracker: env.tracker,
		Approver: &fakeApprover{interactive: true, onExtReadScope: func(ui.ExternalReadPrompt) (ui.ReadScope, error) {
			prompts.Add(1)
			return ui.ReadFileOnly, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	read := func() tools.CallOutput {
		t.Helper()
		out, err := reg.Execute(context.Background(), "read_file", mustJSON(t, map[string]any{"path": file}))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := read(); !out.IsError || out.UserRejected || !strings.Contains(out.Content, "auto mode does not ask") || prompts.Load() != 0 {
		t.Errorf("a file nobody named: %+v after %d questions, want a refusal that lets the turn go on", out, prompts.Load())
	}
	env.authorizer.UserSaid("Summarize the reports-2026 folder")
	if out := read(); out.IsError || !strings.Contains(out.Content, "content of a") || prompts.Load() != 1 {
		t.Errorf("a file the user named: %+v after %d questions, want one question and the text", out, prompts.Load())
	}
}
