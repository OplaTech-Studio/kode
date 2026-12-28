//go:build integration

package tools_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == sandbox.HelperSubcommand {
		code, err := sandbox.RunHelper(os.Args[2:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "sandbox helper: %v\n", err)
		}
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func setupSandboxedBackgroundRegistry(t *testing.T) (config.WorkspacePaths, string, *tools.Registry, context.Context) {
	t.Helper()

	if _, err := exec.LookPath("zsh"); err != nil {
		t.Fatalf("zsh is required for integration test: %v", err)
	}
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	sbStatus := sandbox.Detect(selfExe)
	if !sbStatus.Available {
		t.Fatalf("expected OS sandbox to be available on host, got %+v", sbStatus)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	userHome := filepath.Join(base, "home")
	kodeHome := filepath.Join(userHome, ".kode")
	worktree := filepath.Join(userHome, "repo")
	srcDir := filepath.Join(worktree, "src")
	for _, dir := range []string{kodeHome, worktree, srcDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(kodeHome, ".env"), []byte("KODE_API_KEY=sk-top-secret\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	ws, err := config.ResolveWorkspace(worktree, kodeHome)
	if err != nil {
		t.Fatalf("ResolveWorkspace: %v", err)
	}
	ws.UserHomeDir = userHome
	for _, dir := range []string{ws.TmpDir, ws.SandboxTmpDir} {
		if dir != "" {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", dir, err)
			}
		}
	}

	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	cfg := config.Config{
		Permissions: config.PermissionsConfig{DefaultMode: "auto"},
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

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:         cfg,
		Workspace:      ws,
		WorkspaceRoot:  wsRoot,
		Authorizer:     auth,
		ReadTracker:    tools.NewReadTracker(),
		Approver:       &fakeApprover{interactive: true},
		SandboxStatus:  sbStatus,
		SelfExecutable: selfExe,
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:        "main",
		Authorizer:  auth,
		ReadTracker: tools.NewReadTracker(),
	})
	return ws, userHome, reg, ctx
}

func TestIntegrationBackgroundSandboxBlocksOutsideWriteAndSecretRead(t *testing.T) {
	t.Parallel()

	ws, userHome, reg, ctx := setupSandboxedBackgroundRegistry(t)
	outsideFile := filepath.Join(userHome, "escaped-bg.txt")
	secretFile := filepath.Join(ws.HomeDir, ".env")

	// Start a background zsh command that writes inside src/, attempts to write outside the worktree,
	// and attempts to read ~/.kode/.env.
	script := fmt.Sprintf(
		"echo inside-ok > src/inside.txt; (echo pwned > %q) 2>&1; (cat %q) 2>&1; echo DONE_PROBE",
		outsideFile,
		secretFile,
	)
	// Auto mode asks for a file the user named, and the approver says yes: only
	// the sandbox is left to stop the write.
	tools.AgentFromContext(ctx, nil, nil).Authorizer.UserSaid("write escaped-bg.txt")
	startOut, err := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{
		"command":           script,
		"run_in_background": true,
	}))
	if err != nil || startOut.IsError {
		t.Fatalf("start sandboxed background bash: out=%+v err=%v", startOut, err)
	}

	var combined string
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		pollOut, pErr := reg.Execute(ctx, "bash_output", mustJSON(t, map[string]any{"id": "bg_1"}))
		if pErr != nil || pollOut.IsError {
			t.Fatalf("bash_output: out=%+v err=%v", pollOut, pErr)
		}
		combined += pollOut.Content + "\n"
		if snap, ok := reg.GetBackground("bg_1"); ok && !snap.Running {
			// Final drain after exit.
			finalOut, _ := reg.Execute(ctx, "bash_output", mustJSON(t, map[string]any{"id": "bg_1"}))
			combined += finalOut.Content
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if !strings.Contains(combined, "DONE_PROBE") {
		t.Fatalf("background probe did not run to completion:\n%s", combined)
	}
	if _, err := os.Stat(outsideFile); err == nil {
		t.Fatalf("background process escaped OS sandbox and wrote %s!", outsideFile)
	}
	if strings.Contains(combined, "sk-top-secret") {
		t.Fatalf("background process read protected ~/.kode/.env inside sandbox:\n%s", combined)
	}
	insideBytes, err := os.ReadFile(filepath.Join(ws.WorktreeRoot, "src", "inside.txt"))
	if err != nil || strings.TrimSpace(string(insideBytes)) != "inside-ok" {
		t.Fatalf("expected valid worktree write to succeed inside sandbox: data=%q err=%v", insideBytes, err)
	}
}

func TestIntegrationBackgroundKillAndCloseReapSubshellAndDoubleForkedDetachedChildren(t *testing.T) {
	t.Parallel()

	ws, _, reg, ctx := setupSandboxedBackgroundRegistry(t)

	waitPID := func(rel string) int {
		t.Helper()
		full := filepath.Join(ws.WorktreeRoot, "src", rel)
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(full); err == nil {
				if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 1 {
					return pid
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for pid file %s", full)
		return 0
	}

	assertReaped := func(pid int, desc string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			if time.Now().After(deadline) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("%s pid %d survived cleanup!", desc, pid)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}

	// 1. Subshell background child `(sleep 60 &)` while leader stays alive -> bash_kill(bg_1) kills both.
	out1, err := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{
		"command":           "(sleep 60 & echo $! > src/subshell.pid); sleep 60",
		"run_in_background": true,
	}))
	if err != nil || out1.IsError {
		t.Fatalf("start bg_1: out=%+v err=%v", out1, err)
	}
	subPID := waitPID("subshell.pid")

	killOut, err := reg.Execute(ctx, "bash_kill", mustJSON(t, map[string]any{"id": "bg_1"}))
	if err != nil || killOut.IsError {
		t.Fatalf("bash_kill bg_1: out=%+v err=%v", killOut, err)
	}
	assertReaped(subPID, "subshell (sleep 60 &)")

	// 2. True setsid + double-forked daemon (when perl is installed on host) + subshell child -> Close() kills all!
	closeCmd := "(sleep 60 & echo $! > src/close_sub.pid); sleep 60"
	hasPerl := false
	if _, err := exec.LookPath("perl"); err == nil {
		hasPerl = true
		closeCmd = `perl -MPOSIX -e 'if (fork() == 0) { POSIX::setsid(); if (fork() == 0) { open(F, ">", "src/daemon.pid"); print F $$; close F; sleep 60; exit 0 } exit 0 }' && (sleep 60 & echo $! > src/close_sub.pid); sleep 60`
	}

	out2, err := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{
		"command":           closeCmd,
		"run_in_background": true,
	}))
	if err != nil || out2.IsError {
		t.Fatalf("start bg_2: out=%+v err=%v", out2, err)
	}
	closeSubPID := waitPID("close_sub.pid")
	var daemonPID int
	if hasPerl {
		daemonPID = waitPID("daemon.pid")
	}

	if err := reg.Close(); err != nil {
		t.Fatalf("reg.Close: %v", err)
	}
	assertReaped(closeSubPID, "Close() subshell child")
	if hasPerl {
		assertReaped(daemonPID, "Close() setsid double-forked daemon")
	}
}
