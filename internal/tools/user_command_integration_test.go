//go:build integration

package tools_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestIntegrationUserCommandInterruptKillsTheProcessGroup(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Fatalf("zsh is required for integration test: %v", err)
	}
	env := setupTestSuiteEnv(t, "default")
	// The user has started kode below the root.
	env.ws.CWD = filepath.Join(env.ws.WorktreeRoot, "below it")
	mkdirAll(t, env.ws.CWD)
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		// A sandbox is reported available: bash mode must still not wrap the
		// command, or writing outside the worktree below would fail.
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	// A real command first: it runs where the user is, with stdin from /dev/null.
	res, err := reg.RunUserCommand(context.Background(), "pwd -P; cat; echo err >&2; exit 4")
	wantDir, _ := filepath.EvalSymlinks(env.ws.CWD)
	if err != nil || res.Stdout != wantDir || res.Stderr != "err" || res.ExitCode != 4 {
		t.Fatalf("RunUserCommand = %+v, %v; want stdout %q, stderr \"err\", exit 4", res, err, wantDir)
	}

	outside := filepath.Join(t.TempDir(), "outside-the-worktree")
	if _, err := reg.RunUserCommand(context.Background(), "touch "+outside); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("an unsandboxed command must write where the user's shell can: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, runErr := reg.RunUserCommand(ctx, "sleep 60 & echo $! > bash-mode.pid; wait")
		done <- runErr
	}()
	pidFile := filepath.Join(env.ws.CWD, "bash-mode.pid")
	var pid int
	for deadline := time.Now().Add(30 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if raw, rErr := os.ReadFile(pidFile); rErr == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
	}
	if pid == 0 {
		t.Fatal("timed out waiting for the background child")
	}
	cancel()
	select {
	case runErr := <-done:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunUserCommand did not return after the interrupt")
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
	}
	t.Fatalf("child %d survived the interrupt", pid)
}
