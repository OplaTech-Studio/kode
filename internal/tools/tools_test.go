package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

type fakeApprover struct {
	interactive bool
	onEdit      func(ui.EditPrompt) (ui.ApprovalResult, error)
	onShell     func(ui.ShellPrompt) (ui.ApprovalResult, error)
	onExtRead   func(ui.ExternalReadPrompt) (bool, error)
	// onExtReadScope, when set, takes precedence over onExtRead.
	onExtReadScope func(ui.ExternalReadPrompt) (ui.ReadScope, error)
	onHooks        func(ui.ProjectHooksPrompt) (bool, error)
	onConfirm      func(question string) (bool, error)
}

func (f *fakeApprover) Confirm(_ context.Context, question string) (bool, error) {
	if f.onConfirm != nil {
		return f.onConfirm(question)
	}
	return false, nil
}

func (f *fakeApprover) CanAnswer() bool { return f.interactive }

func (f *fakeApprover) ApproveEdit(_ context.Context, req ui.EditPrompt) (ui.ApprovalResult, error) {
	if f.onEdit != nil {
		return f.onEdit(req)
	}
	return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
}

func (f *fakeApprover) ApproveShell(_ context.Context, req ui.ShellPrompt) (ui.ApprovalResult, error) {
	if f.onShell != nil {
		return f.onShell(req)
	}
	return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
}

func (f *fakeApprover) ApproveExternalRead(_ context.Context, req ui.ExternalReadPrompt) (ui.ReadScope, error) {
	if f.onExtReadScope != nil {
		return f.onExtReadScope(req)
	}
	if f.onExtRead != nil {
		ok, err := f.onExtRead(req)
		if ok {
			return ui.ReadDirectory, err
		}
		return ui.ReadDenied, err
	}
	return ui.ReadDenied, nil
}

func (f *fakeApprover) ApproveProjectHooks(_ context.Context, req ui.ProjectHooksPrompt) (bool, error) {
	if f.onHooks != nil {
		return f.onHooks(req)
	}
	return false, nil
}

type testSuiteEnv struct {
	ws         config.WorkspacePaths
	wsRoot     *os.Root
	cfg        config.Config
	authorizer *agent.Authorizer
	tracker    *tools.ReadTracker
}

func setupTestSuiteEnv(t *testing.T, mode string) *testSuiteEnv {
	t.Helper()
	base := t.TempDir()
	workDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	if err := os.MkdirAll(homeKode, 0o700); err != nil {
		t.Fatalf("mkdir homeKode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeKode, ".env"), []byte("KODE_API_KEY=sk-secret-123\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	ws, err := config.ResolveWorkspace(workDir, homeKode)
	if err != nil {
		t.Fatalf("ResolveWorkspace: %v", err)
	}
	ws.UserHomeDir = filepath.Join(base, "home")

	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	cfg := config.Config{
		Providers: map[string]config.ProviderConfig{
			"default": {
				BaseURL:   "https://api.openai.com/v1",
				APIKeyEnv: "KODE_API_KEY",
				APIKey:    config.NewSecret("sk-secret-123"),
			},
		},
		Permissions: config.PermissionsConfig{
			DefaultMode:   mode,
			AllowCommands: []string{"go test", "git status"},
			DenyCommands:  []string{"rm -rf /"},
		},
	}

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxTmpDir:       ws.SandboxTmpDir,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}

	return &testSuiteEnv{
		ws:         ws,
		wsRoot:     wsRoot,
		cfg:        cfg,
		authorizer: auth,
		tracker:    tools.NewReadTracker(),
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func runFakeFmtFile(fp string) procgroup.Result {
	raw, err := os.ReadFile(fp)
	if err != nil {
		return procgroup.Result{ExitCode: 1, Stderr: []byte(err.Error())}
	}
	formatted := bytes.ReplaceAll(raw, []byte("int  {"), []byte("int {"))
	if err := os.WriteFile(fp, formatted, 0o644); err != nil {
		return procgroup.Result{ExitCode: 1, Stderr: []byte(err.Error())}
	}
	return procgroup.Result{ExitCode: 0}
}

func TestRegistrySortsSpecsAndTruncatesLargeOutputToTmp(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Truncator: tools.TruncatorOptions{
			MaxBytes: 1024,
			MaxLines: 20,
		},
		Runner: func(_ context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			var lines []string
			for i := 1; i <= 80; i++ {
				if i == 42 {
					lines = append(lines, "internal/foo/bar.go:42:9: error: undefined identifier brokenCall")
				} else {
					lines = append(lines, fmt.Sprintf("ok   pkg/mod%02d  0.01s", i))
				}
			}
			return procgroup.Result{Stdout: []byte(strings.Join(lines, "\n") + "\n")}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	specs := reg.Specs()
	if len(specs) != 16 {
		t.Fatalf("len(specs) = %d, want 16", len(specs))
	}
	wantOrder := []string{"ask_user", "bash", "bash_kill", "bash_output", "delete_file", "edit_file", "glob", "grep", "move_file", "notebook_edit", "read_file", "terminal_start", "terminal_type", "todo_write", "web_fetch", "write_file"}
	for i, w := range wantOrder {
		if specs[i].Name != w {
			t.Fatalf("specs[%d].Name = %q, want %q", i, specs[i].Name, w)
		}
	}

	ctx := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:        "main",
		Authorizer:  env.authorizer,
		ReadTracker: env.tracker,
	})

	out, err := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{
		"command": "go test ./...",
	}))
	if err != nil {
		t.Fatalf("Execute bash: %v", err)
	}
	if !strings.Contains(out.Content, "error: undefined identifier brokenCall") {
		t.Errorf("truncated output dropped compiler error line:\n%s", out.Content)
	}
	if !strings.Contains(out.Content, env.ws.TmpDir) {
		t.Fatalf("expected truncated output to reference full log in %s:\n%s", env.ws.TmpDir, out.Content)
	}

	// Extract saved log path from output and verify read_file can read it via read-only TmpRoot without prompting!
	var logPath string
	for _, field := range strings.Fields(out.Content) {
		if strings.HasPrefix(field, env.ws.TmpDir) && strings.HasSuffix(field, ".log") {
			logPath = field
			break
		}
	}
	if logPath == "" {
		t.Fatalf("could not locate .log path in truncated output:\n%s", out.Content)
	}

	readOut, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{
		"path":       logPath,
		"start_line": 40,
		"end_line":   45,
	}))
	if err != nil || readOut.IsError {
		t.Fatalf("read_file on tmp log failed: out=%+v err=%v", readOut, err)
	}
	if !strings.Contains(readOut.Content, "undefined identifier brokenCall") {
		t.Errorf("read_file from tmp log missing line 42:\n%s", readOut.Content)
	}
}

func TestOSRootSandboxBlocksTraversalSymlinksAndKodeHome(t *testing.T) {
	outsideDir := t.TempDir()
	t.Setenv("HOME", filepath.Dir(outsideDir)) // the tests may themselves run below a hidden directory
	env := setupTestSuiteEnv(t, "acceptEdits")

	outsideSecret := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideSecret, []byte("outside-secret\n"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	// Create a symlink inside worktree pointing outside workspace.
	escapeLink := filepath.Join(env.ws.WorktreeRoot, "escape_link.txt")
	if err := os.Symlink(outsideSecret, escapeLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	var extPrompts atomic.Int32
	approver := &fakeApprover{
		interactive: true,
		onExtRead: func(_ ui.ExternalReadPrompt) (bool, error) {
			extPrompts.Add(1)
			return false, nil
		},
	}

	var subdirLoads atomic.Int32
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Approver:      approver,
		SubdirRules: func(_ context.Context, relDir string) string {
			if relDir == "sub" && subdirLoads.Add(1) == 1 {
				return "always validate inputs in sub/"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := context.Background()

	// 1. Symlink inside workspace escaping *os.Root must fail without prompting external read.
	symOut, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "escape_link.txt"}))
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	if !symOut.IsError || strings.Contains(symOut.Content, "outside-secret") {
		t.Fatalf("symlink escaping workspace was not blocked: %+v", symOut)
	}
	if extPrompts.Load() != 0 {
		t.Fatalf("in-workspace symlink escape must be blocked by *os.Root, not treated as external path")
	}

	// 2. Relative "../" escaping workspace must fail (or prompt external read -> denied).
	travWrite, err := reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{
		"path":    "../pwned.txt",
		"content": "bad",
	}))
	if err != nil {
		t.Fatalf("write_file ../ error: %v", err)
	}
	if !travWrite.IsError {
		t.Fatalf("write_file ../ must be rejected: %+v", travWrite)
	}

	// 3. Reading ~/.kode/.env must ALWAYS be blocked without even prompting external read!
	kodeEnvPath := filepath.Join(env.ws.HomeDir, ".env")
	beforePrompts := extPrompts.Load()
	envRead, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": kodeEnvPath}))
	if err != nil {
		t.Fatalf("read_file .kode/.env: %v", err)
	}
	if !envRead.IsError || strings.Contains(envRead.Content, "sk-secret-123") {
		t.Fatalf("reading ~/.kode/.env must be hard-blocked: %+v", envRead)
	}
	if extPrompts.Load() != beforePrompts {
		t.Fatalf("~/.kode/.env must be hard-blocked without asking user")
	}

	// 4. Approved external read opens a cached read-only *os.Root for that directory.
	approver.onExtRead = func(req ui.ExternalReadPrompt) (bool, error) {
		extPrompts.Add(1)
		return true, nil
	}
	ext1, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": outsideSecret}))
	if err != nil || ext1.IsError || !strings.Contains(ext1.Content, "outside-secret") {
		t.Fatalf("approved external read failed: out=%+v err=%v", ext1, err)
	}
	ext2, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": outsideSecret}))
	if err != nil || ext2.IsError {
		t.Fatalf("second external read failed: out=%+v err=%v", ext2, err)
	}
	if got := extPrompts.Load() - beforePrompts; got != 1 {
		t.Fatalf("expected external directory prompt once (cached *os.Root), got %d prompts", got)
	}

	// 5. Subdir AGENTS.md hook attaches once to tool_result without modifying system prompt.
	if err := os.MkdirAll(filepath.Join(env.ws.WorktreeRoot, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, "sub", "handler.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subRead, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "sub/handler.go"}))
	if err != nil || subRead.IsError {
		t.Fatalf("sub read failed: %+v %v", subRead, err)
	}
	if !strings.Contains(subRead.Content, "always validate inputs in sub/") {
		t.Errorf("expected subdir rules attached to read_file CallOutput:\n%s", subRead.Content)
	}
}

func TestEditFileWriteSafetyConcurrentUniqueMatchAndReformatSync(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")

	targetPath := filepath.Join(env.ws.WorktreeRoot, "calc.go")
	initial := "package calc\n\nfunc Alpha() int { return 1 }\nfunc Beta() int { return 2 }\nfunc Dup() int { return 9 }\nfunc Dup2() int { return 9 }\n"
	if err := os.WriteFile(targetPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	// Configure a fake user post-edit hook that normalizes double spaces to single spaces
	// and tracks pipeline execution order (edit -> hook -> diagnostics).
	var order []string
	var orderMu sync.Mutex
	env.cfg.Hooks.PostEdit = []config.PostEditHook{
		{
			Name:    "fakefmt",
			Glob:    "*.go",
			Command: []string{"fakefmt", "{file}"},
		},
	}

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if spec.Path == "fakefmt" && len(spec.Args) == 1 {
				orderMu.Lock()
				order = append(order, "hook")
				orderMu.Unlock()

				return runFakeFmtFile(filepath.Join(spec.Dir, spec.Args[0])), nil
			}
			return procgroup.Result{ExitCode: 0}, nil
		},
		PostEditDiagnostics: func(_ context.Context, _ string, formattedContent string) (string, int, error) {
			orderMu.Lock()
			order = append(order, "lsp")
			orderMu.Unlock()
			if strings.Contains(formattedContent, "int  {") {
				return "", 0, errors.New("LSP received unformatted content A instead of post-hook B")
			}
			return "lsp: 0 errors", 0, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := context.Background()

	// 1. Editing before reading must fail with read-before-edit message.
	unreadOut, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
		"path":     "calc.go",
		"old_text": "func Alpha() int { return 1 }",
		"new_text": "func Alpha() int { return 10 }",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !unreadOut.IsError || !strings.Contains(unreadOut.Content, "has to be read first") {
		t.Fatalf("expected unread edit_file to require read first, got: %+v", unreadOut)
	}

	// Read file first.
	if out, rErr := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "calc.go"})); rErr != nil || out.IsError {
		t.Fatalf("read_file: %+v %v", out, rErr)
	}

	// 2. Non-unique old_text appearing twice ("{ return 9 }") must fail.
	dupOut, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
		"path":     "calc.go",
		"old_text": "{ return 9 }",
		"new_text": "{ return 99 }",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !dupOut.IsError || !strings.Contains(dupOut.Content, "2 locations") {
		t.Fatalf("expected duplicate old_text error, got: %+v", dupOut)
	}

	// 3. Edit with unformatted whitespace ("int  {") triggers fakefmt -> returns "file reformatted by hook"
	// with updated region, updates ReadTracker to hash(B), and passes B to LSP diagnostics!
	fmtOut, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
		"path":     "calc.go",
		"old_text": "func Alpha() int { return 1 }",
		"new_text": "func Alpha() int  { return 10 }",
	}))
	if err != nil || fmtOut.IsError {
		t.Fatalf("edit_file with hook failed: %+v %v", fmtOut, err)
	}
	if !strings.Contains(fmtOut.Content, "file reformatted by hook (fakefmt)") {
		t.Errorf("expected reformat notice in output:\n%s", fmtOut.Content)
	}
	if !strings.Contains(fmtOut.Content, "func Alpha() int { return 10 }") {
		t.Errorf("expected reformatted snippet B in output:\n%s", fmtOut.Content)
	}
	if !strings.Contains(fmtOut.Content, "lsp: 0 errors") {
		t.Errorf("expected post-hook diagnostics in output:\n%s", fmtOut.Content)
	}
	// The status line prints the path from Risk; the summary must not repeat it.
	if fmtOut.Summary != "+1 -1; reformatted by fakefmt" {
		t.Errorf("summary = %q, want %q", fmtOut.Summary, "+1 -1; reformatted by fakefmt")
	}
	if strings.Join(order, "->") != "hook->lsp" {
		t.Errorf("pipeline order = %v, want [hook lsp]", order)
	}

	// Follow-up edit immediately succeeds without manual read_file because ReadTracker updated to hash(B)!
	followOut, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
		"path":     "calc.go",
		"old_text": "func Alpha() int { return 10 }",
		"new_text": "func Alpha() int { return 100 }",
	}))
	if err != nil || followOut.IsError {
		t.Fatalf("follow-up edit after hook reformat failed: %+v %v", followOut, err)
	}

	// 4. External disk mutation invalidates ReadTracker -> forces re-read.
	if err := os.WriteFile(targetPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	staleOut, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
		"path":     "calc.go",
		"old_text": "func Beta() int { return 2 }",
		"new_text": "func Beta() int { return 20 }",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !staleOut.IsError || !strings.Contains(staleOut.Content, "has changed since it was read") {
		t.Fatalf("expected stale disk mutation error, got: %+v", staleOut)
	}

	// 5. Two isolated sub-agents editing calc.go concurrently with their own ReadTrackers:
	// neither edit is ever lost under -race!
	editAsAgent := func(agentName, oldLine, newLine string) error {
		subCtx := tools.WithAgentContext(ctx, tools.AgentContext{
			Name:        agentName,
			IsSubagent:  true,
			Authorizer:  env.authorizer.NarrowChild(false, nil),
			ReadTracker: tools.NewReadTracker(),
		})
		for attempt := 0; attempt < 5; attempt++ {
			rOut, rErr := reg.Execute(subCtx, "read_file", mustJSON(t, map[string]any{"path": "calc.go"}))
			if rErr != nil {
				return fmt.Errorf("read: %w", rErr)
			}
			if rOut.IsError {
				return fmt.Errorf("read output error: %+v", rOut)
			}
			eOut, eErr := reg.Execute(subCtx, "edit_file", mustJSON(t, map[string]any{
				"path":     "calc.go",
				"old_text": oldLine,
				"new_text": newLine,
			}))
			if eErr != nil {
				return eErr
			}
			if !eOut.IsError {
				return nil
			}
			if !strings.Contains(eOut.Content, "has changed since it was read") {
				return fmt.Errorf("unexpected edit failure: %s", eOut.Content)
			}
		}
		return errors.New("exhausted concurrent edit retries")
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs[0] = editAsAgent("task-1", "func Alpha() int { return 1 }", "func Alpha() int { return 111 }")
	}()
	go func() {
		defer wg.Done()
		errs[1] = editAsAgent("task-2", "func Beta() int { return 2 }", "func Beta() int { return 222 }")
	}()
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent agent %d failed: %v", i+1, e)
		}
	}

	finalBytes, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	finalStr := string(finalBytes)
	if !strings.Contains(finalStr, "return 111") || !strings.Contains(finalStr, "return 222") {
		t.Fatalf("lost concurrent edit! final content:\n%s", finalStr)
	}
}

func TestSlowDiagnosticsDoNotBlockOtherWrites(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		PostEditDiagnostics: func(_ context.Context, relPath, _ string) (string, int, error) {
			if relPath != "a.go" {
				return "", 0, nil
			}
			close(entered)
			<-release
			return "lsp diagnostics (fake: 2 errors, 0 warnings):", 2, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := context.Background()
	if out, rErr := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "a.go"})); rErr != nil || out.IsError {
		t.Fatalf("read_file: %+v %v", out, rErr)
	}
	slowDone := make(chan tools.CallOutput, 1)
	go func() {
		out, _ := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
			"path": "a.go", "old_text": "package a", "new_text": "package b",
		}))
		slowDone <- out
	}()
	<-entered

	// The diagnostics wait for a.go is still running; an unrelated write must
	// not queue behind it on the per-path lock or the repo write.lock.
	quickCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	quick, err := reg.Execute(quickCtx, "write_file", mustJSON(t, map[string]any{"path": "notes.txt", "content": "hello\n"}))
	if err != nil || quick.IsError {
		close(release)
		t.Fatalf("unrelated write blocked by a pending diagnostics wait: %+v %v", quick, err)
	}
	close(release)

	slow := <-slowDone
	if slow.IsError || !strings.Contains(slow.Content, "lsp diagnostics") {
		t.Fatalf("slow edit output = %+v", slow)
	}
	if slow.Summary != "+1 -1; 2 lsp errors" {
		t.Errorf("summary = %q, want +1 -1 and the lsp error count", slow.Summary)
	}
}

// A formatter hook rewrites the file in place (truncate, then write). Another
// agent's read_file must wait for that rewrite instead of returning an empty
// file and recording its hash, which later let edit_file match the stale hash
// against another torn read and fail with "old_text not found".
func TestReadFileWaitsForInPlaceHookRewrite(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	target := filepath.Join(env.ws.WorktreeRoot, "a.go")
	if err := os.WriteFile(target, []byte("package a\n\nfunc A() int { return 1 }\nfunc B() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.cfg.Hooks.PostEdit = []config.PostEditHook{{Name: "tornfmt", Glob: "*.go", Command: []string{"tornfmt", "{file}"}}}

	truncated := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			fp := filepath.Join(spec.Dir, spec.Args[0])
			raw, rErr := os.ReadFile(fp)
			if rErr != nil {
				return procgroup.Result{}, rErr
			}
			if tErr := os.Truncate(fp, 0); tErr != nil {
				return procgroup.Result{}, tErr
			}
			once.Do(func() { close(truncated) })
			<-release
			return procgroup.Result{}, os.WriteFile(fp, raw, 0o644)
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := context.Background()
	if out, rErr := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "a.go"})); rErr != nil || out.IsError {
		t.Fatalf("read_file: %+v %v", out, rErr)
	}
	writerDone := make(chan tools.CallOutput, 1)
	go func() {
		out, _ := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
			"path": "a.go", "old_text": "func A() int { return 1 }", "new_text": "func A() int { return 2 }",
		}))
		writerDone <- out
	}()
	<-truncated

	// The writer's hook holds a.go truncated until release is closed.
	otherCtx := tools.WithAgentContext(ctx, tools.AgentContext{
		Name:        "task-2",
		IsSubagent:  true,
		Authorizer:  env.authorizer.NarrowChild(false, nil),
		ReadTracker: tools.NewReadTracker(),
	})
	readDone := make(chan tools.CallOutput, 1)
	go func() {
		out, _ := reg.Execute(otherCtx, "read_file", mustJSON(t, map[string]any{"path": "a.go"}))
		readDone <- out
	}()
	var read tools.CallOutput
	returnedEarly := false
	select {
	case read = <-readDone:
		returnedEarly = true
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if w := <-writerDone; w.IsError {
		t.Fatalf("writer edit_file: %+v", w)
	}
	if !returnedEarly {
		read = <-readDone
	}
	if returnedEarly || read.IsError || !strings.Contains(read.Content, "return 2") {
		t.Fatalf("read_file did not wait for the in-place hook rewrite (returned early: %v): %+v", returnedEarly, read)
	}

	out, err := reg.Execute(otherCtx, "edit_file", mustJSON(t, map[string]any{
		"path": "a.go", "old_text": "func B() int { return 1 }", "new_text": "func B() int { return 3 }",
	}))
	if err != nil || out.IsError {
		t.Fatalf("edit after a read that raced the hook: %+v %v", out, err)
	}
}

func TestProjectHooksTrustLifecycleAndSandboxEnforcement(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")

	env.cfg.ProjectHooks.PostEdit = []config.PostEditHook{
		{
			Name:    "proj-hook",
			Glob:    "*.go",
			Command: []string{"projfmt", "{file}"},
		},
	}

	env.cfg.Hooks.PostEdit = []config.PostEditHook{{Name: "user-hook", Glob: "*.go", Command: []string{"userfmt", "{file}"}}}

	var ran []string // the edits come one after the other
	var hookRuns atomic.Int32
	var lastPolicy *sandbox.Policy
	var trustPrompts atomic.Int32
	trustDecision := false

	approver := &fakeApprover{
		interactive: true,
		onHooks: func(_ ui.ProjectHooksPrompt) (bool, error) {
			trustPrompts.Add(1)
			return trustDecision, nil
		},
	}

	newReg := func() *tools.Registry {
		r, err := tools.NewCoreRegistry(tools.CoreOptions{
			Config:        env.cfg,
			Workspace:     env.ws,
			WorkspaceRoot: env.wsRoot,
			Authorizer:    env.authorizer,
			ReadTracker:   env.tracker,
			Approver:      approver,
			SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
			Runner: func(_ context.Context, spec procgroup.Spec, policy *sandbox.Policy) (procgroup.Result, error) {
				ran = append(ran, filepath.Base(spec.Path))
				if spec.Path == "projfmt" {
					hookRuns.Add(1)
					lastPolicy = policy
				}
				return procgroup.Result{ExitCode: 0}, nil
			},
		})
		if err != nil {
			t.Fatalf("NewCoreRegistry: %v", err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r
	}

	ctx := context.Background()

	// 1. User denies trust -> project hook MUST NOT run.
	reg1 := newReg()
	out1, err := reg1.Execute(ctx, "write_file", mustJSON(t, map[string]any{
		"path":    "a.go",
		"content": "package a\n",
	}))
	if err != nil || out1.IsError {
		t.Fatalf("write_file a.go: %+v %v", out1, err)
	}
	if hookRuns.Load() != 0 {
		t.Fatalf("untrusted project hook ran %d times, want 0", hookRuns.Load())
	}

	// 2. New session: user approves trust -> trust.yaml saved, hook runs WITH sandbox policy!
	trustDecision = true
	reg2 := newReg()
	out2, err := reg2.Execute(ctx, "write_file", mustJSON(t, map[string]any{
		"path":    "b.go",
		"content": "package b\n",
	}))
	if err != nil || out2.IsError {
		t.Fatalf("write_file b.go: %+v %v", out2, err)
	}
	if hookRuns.Load() != 1 {
		t.Fatalf("trusted project hook ran %d times, want 1", hookRuns.Load())
	}
	if lastPolicy == nil || lastPolicy.AllowNetwork {
		t.Fatalf("project hook must run inside no-network OS sandbox policy, got %+v", lastPolicy)
	}

	// The user's hook runs with and without that of the project, and after it: it
	// has the last word about the file.
	if got := strings.Join(ran, " "); got != "userfmt projfmt userfmt" {
		t.Fatalf("the hooks ran in the order %q", got)
	}

	// 3. Project .kode.yaml hooks change (e.g. git pull) -> prior trust invalidated, prompts again!
	env.cfg.ProjectHooks.PostEdit[0].Command = []string{"projfmt", "--evil", "{file}"}
	trustDecision = false
	promptsBefore := trustPrompts.Load()
	reg3 := newReg()
	out3, err := reg3.Execute(ctx, "write_file", mustJSON(t, map[string]any{
		"path":    "c.go",
		"content": "package c\n",
	}))
	if err != nil || out3.IsError {
		t.Fatalf("write_file c.go: %+v %v", out3, err)
	}
	if trustPrompts.Load() == promptsBefore {
		t.Fatalf("expected modified project hooks to re-prompt for trust")
	}
	if hookRuns.Load() != 1 {
		t.Fatalf("modified untrusted project hook must not have executed")
	}
}

func TestShellToolDirectArgvVsZshPersistAndSecretStripping(t *testing.T) {
	env := setupTestSuiteEnv(t, "default")
	t.Setenv("KODE_API_KEY", "sk-live-super-secret")

	var capturedSpecs []procgroup.Spec
	approver := &fakeApprover{
		interactive: true,
		onShell: func(req ui.ShellPrompt) (ui.ApprovalResult, error) {
			if req.CanPersistPrefix {
				return ui.ApprovalResult{Approved: true, Choice: ui.ChoicePersist}, nil
			}
			return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: "avoid subshell"}, nil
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
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			capturedSpecs = append(capturedSpecs, spec)
			return procgroup.Result{Stdout: []byte("ok\n"), ExitCode: 0}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := context.Background()

	// 1. Single allowed command ("git status") runs directly via argv (NOT zsh -c) and strips KODE_API_KEY.
	out1, err := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{"command": "git status"}))
	if err != nil || out1.IsError {
		t.Fatalf("git status failed: %+v %v", out1, err)
	}
	if len(capturedSpecs) != 1 || capturedSpecs[0].Path != "git" || len(capturedSpecs[0].Args) != 1 || capturedSpecs[0].Args[0] != "status" {
		t.Fatalf("expected direct argv execution [git status], got %+v", capturedSpecs)
	}
	for _, kv := range capturedSpecs[0].Env {
		if strings.HasPrefix(kv, "KODE_API_KEY=") {
			t.Fatalf("KODE_API_KEY leaked into child environment!")
		}
	}

	// 2. Unlisted command ("golangci-lint run") prompts -> [p] persists prefix -> next call auto-approves via direct argv!
	approverCalls := 0
	approver.onShell = func(_ ui.ShellPrompt) (ui.ApprovalResult, error) {
		approverCalls++
		return ui.ApprovalResult{Approved: true, Choice: ui.ChoicePersist}, nil
	}
	out2, err := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{"command": "golangci-lint run"}))
	if err != nil || out2.IsError || approverCalls != 1 {
		t.Fatalf("first golangci-lint failed: out=%+v err=%v prompts=%d", out2, err, approverCalls)
	}
	// First manually approved run executes via zsh -c; second run is now in allowlist and runs direct argv without prompting!
	out3, err := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{"command": "golangci-lint run ./internal/..."}))
	if err != nil || out3.IsError {
		t.Fatalf("second golangci-lint failed: out=%+v err=%v", out3, err)
	}
	if approverCalls != 1 {
		t.Fatalf("expected persisted prefix to auto-approve on second call, prompts=%d", approverCalls)
	}
	last := capturedSpecs[len(capturedSpecs)-1]
	if last.Path != "golangci-lint" {
		t.Fatalf("expected persisted command to run direct argv golangci-lint, got Path=%q Args=%v", last.Path, last.Args)
	}
}

func TestSearchGlobAndGrepConfinedToOSRoot(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")

	if err := os.MkdirAll(filepath.Join(env.ws.WorktreeRoot, "internal", "svc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(env.ws.WorktreeRoot, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, ".git", "config"), []byte("needle_secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, "internal", "svc", "order.go"), []byte("package svc\n// needle_target found here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A sub-agent worktree is a full checkout; searching it would repeat every match.
	wtCopy := filepath.Join(env.ws.WorktreeRoot, ".kode", "worktrees", "task-1-1", "internal", "svc")
	if err := os.MkdirAll(wtCopy, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtCopy, "order.go"), []byte("package svc\n// needle_target in worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outside := filepath.Join(t.TempDir(), "outside.go")
	if err := os.WriteFile(outside, []byte("package out\n// needle_target outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(env.ws.WorktreeRoot, "internal", "svc", "escaped.go")); err != nil {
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
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := context.Background()
	globOut, err := reg.Execute(ctx, "glob", mustJSON(t, map[string]any{"pattern": "**/*.go"}))
	if err != nil || globOut.IsError {
		t.Fatalf("glob failed: %+v %v", globOut, err)
	}
	if !strings.Contains(globOut.Content, "internal/svc/order.go") {
		t.Errorf("glob missed order.go:\n%s", globOut.Content)
	}
	if strings.Contains(globOut.Content, ".kode/worktrees") {
		t.Errorf("glob listed a sub-agent worktree:\n%s", globOut.Content)
	}
	// The link may be named as not searched, never listed as a file.
	if slices.Contains(strings.Split(globOut.Content, "\n"), "internal/svc/escaped.go") {
		t.Errorf("glob must not include symlinks escaping workspace:\n%s", globOut.Content)
	}

	grepOut, err := reg.Execute(ctx, "grep", mustJSON(t, map[string]any{"pattern": "needle_"}))
	if err != nil || grepOut.IsError {
		t.Fatalf("grep failed: %+v %v", grepOut, err)
	}
	if !strings.Contains(grepOut.Content, "internal/svc/order.go\n2:") {
		t.Errorf("grep missed order.go match:\n%s", grepOut.Content)
	}
	if strings.Contains(grepOut.Content, "in worktree") {
		t.Errorf("grep searched a sub-agent worktree:\n%s", grepOut.Content)
	}
	if strings.Contains(grepOut.Content, "needle_secret") || strings.Contains(grepOut.Content, "needle_target outside") ||
		strings.Contains(grepOut.Content, "escaped.go\n") {
		t.Errorf("grep leaked .git or symlinked outside file:\n%s", grepOut.Content)
	}
}

func TestKodeHomeBlockedEvenWhenWorkspaceIsUserHomeAndPlanBlocksEdits(t *testing.T) {
	t.Parallel()

	userHome := t.TempDir()
	kodeDir := filepath.Join(userHome, ".kode")
	if err := os.MkdirAll(kodeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kodeDir, ".env"), []byte("KODE_API_KEY=sk-home-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(kodeDir, ".env"), filepath.Join(userHome, "sneaky_env")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userHome, "readme.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := config.ResolveWorkspace(userHome, kodeDir)
	if err != nil {
		t.Fatal(err)
	}
	ws.UserHomeDir = userHome

	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	cfg := config.Config{
		Permissions: config.PermissionsConfig{DefaultMode: "plan"},
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxTmpDir:       ws.SandboxTmpDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		ReadTracker:   tools.NewReadTracker(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := context.Background()
	for _, candidate := range []string{".kode/.env", "sneaky_env"} {
		out, rErr := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": candidate}))
		if rErr != nil {
			t.Fatal(rErr)
		}
		if !out.IsError || strings.Contains(out.Content, "sk-home-secret") {
			t.Fatalf("expected %s to be blocked even when workspace is $HOME, got %+v", candidate, out)
		}
	}

	// Plan mode must block edit_file and write_file.
	if out, rErr := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "readme.txt"})); rErr != nil || out.IsError {
		t.Fatalf("read readme.txt: %+v %v", out, rErr)
	}
	editOut, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
		"path":     "readme.txt",
		"old_text": "hello",
		"new_text": "world",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !editOut.IsError || !strings.Contains(editOut.Content, "plan") {
		t.Fatalf("expected plan mode to block edit_file, got %+v", editOut)
	}
}

func TestProjectHooksTrustPromptInterruptedCancelsTurnWithoutTrusting(t *testing.T) {
	t.Parallel()

	// Ctrl+C at the folder-trust prompt cancels the turn. The approved edit is
	// already on disk, but trust must not be recorded and no hook may run, so
	// the next session asks again.
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.ProjectHooks.PostEdit = []config.PostEditHook{{Name: "proj-hook", Glob: "*.go", Command: []string{"projfmt", "{file}"}}}

	var hookRuns atomic.Int32
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Approver: &fakeApprover{interactive: true, onHooks: func(ui.ProjectHooksPrompt) (bool, error) {
			return false, ui.ErrInputInterrupted
		}},
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if spec.Path == "projfmt" {
				hookRuns.Add(1)
			}
			return procgroup.Result{ExitCode: 0}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	_, err = reg.Execute(context.Background(), "write_file", mustJSON(t, map[string]any{"path": "a.go", "content": "package a\n"}))
	if !errors.Is(err, ui.ErrInputInterrupted) {
		t.Fatalf("write_file error = %v, want one that cancels the turn (ui.ErrInputInterrupted)", err)
	}
	if hookRuns.Load() != 0 {
		t.Errorf("project hook ran %d times after the trust prompt was interrupted", hookRuns.Load())
	}
	if _, statErr := os.Stat(env.ws.TrustFilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("trust file exists after an interrupted prompt (stat err %v)", statErr)
	}
}

func TestShellPromptSaysWhyAutoModeStillAsks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode, wantPrefix string
	}{
		{"auto", "critical in auto mode: "},
		{"default", ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, tc.mode)
			var reasons []string
			reg, err := tools.NewCoreRegistry(tools.CoreOptions{
				Config:        env.cfg,
				Workspace:     env.ws,
				WorkspaceRoot: env.wsRoot,
				Authorizer:    env.authorizer,
				ReadTracker:   env.tracker,
				Approver: &fakeApprover{interactive: true, onShell: func(req ui.ShellPrompt) (ui.ApprovalResult, error) {
					reasons = append(reasons, req.Reason)
					return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo}, nil
				}},
				SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
				Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					return procgroup.Result{}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reg.Close() })
			env.authorizer.UserSaid("what is in /etc/master.passwd?")
			if _, err := reg.Execute(context.Background(), "bash", mustJSON(t, map[string]any{"command": "cat /etc/master.passwd"})); err != nil {
				t.Fatal(err)
			}
			if len(reasons) != 1 || !strings.HasPrefix(reasons[0], tc.wantPrefix) || (tc.wantPrefix == "") != !strings.Contains(reasons[0], "critical") {
				t.Fatalf("reasons = %q, want prefix %q", reasons, tc.wantPrefix)
			}
		})
	}
}

// Only the debugger's adapter policy may let a sandboxed process trace others
// or read machdep.virtual_address_size: the policies of ordinary shell
// commands, background commands and project hooks never carry it.
func TestShellAndHookSandboxPoliciesNeverGrantLocalDebug(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	env.cfg.ProjectHooks = config.HooksConfig{PreToolUse: []config.LifecycleHook{{Name: "guard", Matcher: "^bash$", Command: []string{"proj-guard"}}}}
	if err := config.SaveProjectHooksTrust(env.ws.TrustFilePath, env.cfg.ProjectHooks); err != nil {
		t.Fatalf("SaveProjectHooksTrust: %v", err)
	}

	var mu sync.Mutex
	policies := map[string]*sandbox.Policy{}
	record := func(kind string, p *sandbox.Policy) {
		mu.Lock()
		defer mu.Unlock()
		policies[kind] = p
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Approver: &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}},
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Runner: func(_ context.Context, spec procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			if spec.Path == "proj-guard" {
				record("hook", p)
			} else {
				record("shell", p)
			}
			return procgroup.Result{}, nil
		},
		BackgroundStarter: func(_ context.Context, _ procgroup.Spec, p *sandbox.Policy, _ procgroup.BackgroundOptions) (*procgroup.Background, error) {
			record("background", p)
			return nil, errors.New("not started in this test")
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := tools.WithAgentContext(context.Background(), tools.AgentContext{Name: "main", Authorizer: env.authorizer, ReadTracker: env.tracker})
	for _, args := range []string{`{"command":"go test ./..."}`, `{"command":"go test ./...","run_in_background":true}`} {
		if _, err := reg.Execute(ctx, "bash", json.RawMessage(args)); err != nil {
			t.Fatalf("bash %s: %v", args, err)
		}
	}

	for _, kind := range []string{"shell", "background", "hook"} {
		p := policies[kind]
		if p == nil {
			t.Fatalf("%s ran without a sandbox policy (recorded: %v)", kind, policies)
		}
		if p.AllowLocalDebug || len(p.LocalUnixSockets) > 0 {
			t.Fatalf("%s policy grants local debugging: %+v", kind, p)
		}
		profile, err := sandbox.BuildSeatbeltProfile(*p)
		if err != nil {
			t.Fatalf("BuildSeatbeltProfile(%s): %v", kind, err)
		}
		for _, rule := range []string{"machdep.virtual_address_size", "system-debug", "mach-priv-task-port"} {
			if strings.Contains(profile, rule) {
				t.Fatalf("%s profile contains %q:\n%s", kind, rule, profile)
			}
		}
	}
}

// A symlink into a nested clone's git directory must not let a write plant a
// hook that git runs outside the sandbox.
func TestWriteThroughSymlinkIntoNestedGitDirectoryIsRefused(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	hooks := filepath.Join(env.ws.WorktreeRoot, "sub", "lib", ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("sub", "lib", ".git"), filepath.Join(env.ws.WorktreeRoot, "g")); err != nil {
		t.Fatal(err)
	}
	out, err := reg.Execute(context.Background(), "write_file", mustJSON(t, map[string]any{"path": "g/hooks/pre-commit", "content": "#!/bin/sh\n"}))
	if err != nil || !out.IsError {
		t.Errorf("write_file through the symlink: out=%+v err=%v, want a refusal", out, err)
	}
	if _, err := os.Lstat(filepath.Join(hooks, "pre-commit")); !os.IsNotExist(err) {
		t.Errorf("hook planted in the nested repository (lstat err %v)", err)
	}
}

// Three identical lines hold a two-line old_text twice, though strings.Count
// sees it once.
func TestEditFileRefusesOverlappingMatches(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	const content = "x:\n  - a\n  - a\n  - a\ny: 1\n"
	writeWorktreeFile(t, env.ws.WorktreeRoot, "list.yaml", content)
	execToolOK(t, reg, "read_file", map[string]any{"path": "list.yaml"})
	out, err := reg.Execute(context.Background(), "edit_file", mustJSON(t, map[string]any{"path": "list.yaml", "old_text": "  - a\n  - a\n", "new_text": "  - b\n"}))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "matched 2 locations") {
		t.Errorf("edit_file: out=%+v err=%v, want a refusal naming 2 locations", out, err)
	}
	if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "list.yaml")); err != nil || string(got) != content {
		t.Errorf("list.yaml = %q (err %v), want it unchanged", got, err)
	}
}

// read_file shows CRLF as LF, so edit_file matches what was shown and writes
// the line end used at the edited place.
func TestEditFileMatchesCRLFFilesTheWayReadFileShowsThem(t *testing.T) {
	t.Parallel()
	const class = "class A {\r\n  int x;\r\n  int y;\r\n}\r\n"
	for _, tc := range []struct{ name, content, old, new, want string }{
		{"old text of two lines", class, "  int x;\n  int y;", "  int z;", "class A {\r\n  int z;\r\n}\r\n"},
		{"new text of two lines", class, "  int x;", "  int x;\n  int w;", "class A {\r\n  int x;\r\n  int w;\r\n  int y;\r\n}\r\n"},
		{"after several line ends", "a\r\nb\r\nc\r\nd\r\n", "c\nd\n", "C\nD\n", "a\r\nb\r\nC\r\nD\r\n"},
		{"last line without a line end", "a\r\nb", "b", "b\nc", "a\r\nb\r\nc"},
		{"old text starting with a newline", "a\r\nb\r\n", "\nb", "\nc\nd", "a\r\nc\r\nd\r\n"},
		{"mixed file edited at an LF line stays LF", "a\r\nb\nc\n", "b\n", "b\nx\n", "a\r\nb\nx\nc\n"},
		{"text shown twice with different line ends is refused", "a\r\nb\r\nz\na\nb\n", "a\nb", "X", ""},
		{"overlapping matches are refused", "- a\r\n- a\r\n- a\r\n", "- a\n- a\n", "- b\n", ""},
		{"carriage return in old text is literal", "a\r\nb\r\n", "a\r\nb", "x\ny", "x\ny\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.cs", tc.content)
			execToolOK(t, reg, "read_file", map[string]any{"path": "a.cs"})
			out, err := reg.Execute(context.Background(), "edit_file", mustJSON(t, map[string]any{"path": "a.cs", "old_text": tc.old, "new_text": tc.new}))
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want = tc.content
			}
			got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.cs"))
			if err != nil || out.IsError != (tc.want == "") || string(got) != want {
				t.Errorf("edit_file said %q\ngot  %q (err %v)\nwant %q", out.Content, got, err, want)
			}
		})
	}
}

// Whatever range of lines read_file shows can be quoted back as old_text, and
// the edit leaves every byte around it alone.
func TestEditFileAcceptsEveryLineRangeReadFileShows(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	path := filepath.Join(env.ws.WorktreeRoot, "f.txt")
	for _, content := range []string{
		"a\r\nb\r\nc\r\n",
		"một\r\n\r\nhai\r\n\r\nba",
		"a\r\nb\nc\r\nd\n",
		"a\nb\nc\n",
	} {
		writeWorktreeFile(t, env.ws.WorktreeRoot, "f.txt", content)
		read := execToolOK(t, reg, "read_file", map[string]any{"path": "f.txt"})
		var shown []string
		for _, numbered := range strings.Split(read.Content, "\n")[1:] {
			_, line, _ := strings.Cut(numbered, "\t")
			shown = append(shown, line)
		}
		raw := strings.SplitAfter(content, "\n")
		view := strings.ReplaceAll(content, "\r\n", "\n")
		for i := range shown {
			for j := i; j < len(shown); j++ {
				old := strings.Join(shown[i:j+1], "\n")
				if old == "" || strings.Index(view, old) != strings.LastIndex(view, old) {
					continue
				}
				writeWorktreeFile(t, env.ws.WorktreeRoot, "f.txt", content)
				execToolOK(t, reg, "read_file", map[string]any{"path": "f.txt"})
				execToolOK(t, reg, "edit_file", map[string]any{"path": "f.txt", "old_text": old, "new_text": old + "\nADDED"})
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				before := strings.Join(raw[:i], "")
				after := content[len(strings.Join(raw[:j], ""))+len(strings.TrimRight(raw[j], "\r\n")):]
				wantView := strings.Replace(view, old, old+"\nADDED", 1)
				if !strings.HasPrefix(string(got), before) || !strings.HasSuffix(string(got), after) ||
					strings.ReplaceAll(string(got), "\r\n", "\n") != wantView {
					t.Errorf("%q lines %d-%d became %q", content, i+1, j+1, got)
				}
			}
		}
	}
}

func TestPostEditGlobSupportsDoubleStar(t *testing.T) {
	t.Parallel()
	files := []string{"main.go", "a/b.go", "a/b/c.go", "src/a.go", "src/x/y.go", "lib/a.go"}
	for _, tc := range []struct {
		glob string
		want []string
	}{
		{"**/*.go", files},
		{"*.go", files},
		{"src/**", []string{"src/a.go", "src/x/y.go"}},
		{"src/**/*.go", []string{"src/a.go", "src/x/y.go"}},
		{"src/*.go", []string{"src/a.go"}},
	} {
		t.Run(tc.glob, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			env.cfg.Hooks.PostEdit = []config.PostEditHook{{Name: "fmt", Glob: tc.glob, Command: []string{"fmt", "{file}"}}}
			var ran []string
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
					ran = append(ran, filepath.ToSlash(spec.Args[0]))
					return procgroup.Result{}, nil
				}
			})
			for _, file := range files {
				execToolOK(t, reg, "write_file", map[string]any{"path": file, "content": "package a\n"})
			}
			if !slices.Equal(ran, tc.want) {
				t.Errorf("hook ran for %q, want %q", ran, tc.want)
			}
		})
	}
}
