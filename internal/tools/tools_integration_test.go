//go:build integration

package tools_test

import (
	"context"
	"encoding/json"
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

func TestIntegrationRealGofmtPostEditHook(t *testing.T) {
	t.Parallel()

	gofmtPath, err := exec.LookPath("gofmt")
	if err != nil {
		t.Fatalf("gofmt is required for integration test: %v", err)
	}

	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostEdit = []config.PostEditHook{
		{
			Name:    "gofmt",
			Glob:    "*.go",
			Command: []string{gofmtPath, "-w", "{file}"},
			Timeout: config.Duration(10 * time.Second),
		},
	}

	selfExe, _ := os.Executable()
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:         env.cfg,
		Workspace:      env.ws,
		WorkspaceRoot:  env.wsRoot,
		Authorizer:     env.authorizer,
		ReadTracker:    env.tracker,
		SandboxStatus:  sandbox.Detect(selfExe),
		SelfExecutable: selfExe,
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := context.Background()

	// Write deliberately badly-formatted Go code via write_file -> gofmt reformats it -> output reports updated region.
	wOut, err := reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{
		"path":    "format_me.go",
		"content": "package main\nfunc   Sum( a int,b int )int{return a+b}\n",
	}))
	if err != nil || wOut.IsError {
		t.Fatalf("write_file failed: %+v %v", wOut, err)
	}
	if !strings.Contains(wOut.Content, "file reformatted by hook (gofmt)") {
		t.Fatalf("expected gofmt reformat report:\n%s", wOut.Content)
	}
	if !strings.Contains(wOut.Content, "func Sum(a int, b int) int") {
		t.Fatalf("expected gofmt-formatted signature in output:\n%s", wOut.Content)
	}

	// Subsequent edit_file matching gofmt's canonical formatting must succeed without re-reading.
	eOut, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
		"path":     "format_me.go",
		"old_text": "return a + b",
		"new_text": "return a + b + 1",
	}))
	if err != nil || eOut.IsError {
		t.Fatalf("follow-up edit_file after gofmt failed: %+v %v", eOut, err)
	}
}

func TestIntegrationShellZshProcessGroupKill(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("zsh"); err != nil {
		t.Fatalf("zsh is required for integration test: %v", err)
	}

	env := setupTestSuiteEnv(t, "acceptEdits")
	// Pre-authorize a compound zsh command via Approver so it executes through zsh -c inside procgroup.
	approver := &fakeApprover{interactive: true}

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Approver:      approver,
		// Disable OS sandbox for this process-group test so sleep PID inspection focuses purely on Setsid/-pgid kill.
		SandboxStatus: sandbox.Status{Available: false},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	pidFile := filepath.Join(env.ws.WorktreeRoot, "grandchild.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, runErr := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{
			"command": "sleep 60 & echo $! > grandchild.pid; wait",
		}))
		done <- runErr
	}()

	var grandchildPID int
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		raw, rErr := os.ReadFile(pidFile)
		if rErr == nil {
			if parsed, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && parsed > 0 {
				grandchildPID = parsed
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if grandchildPID == 0 {
		cancel()
		t.Fatalf("timed out waiting for grandchild PID file")
	}

	cancel()
	select {
	case runErr := <-done:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("bash tool did not return promptly after ctx cancel")
	}

	// Verify grandchild process was terminated with the process group.
	reapDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(reapDeadline) {
		if err := syscall.Kill(grandchildPID, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("grandchild process %d survived process-group cancellation", grandchildPID)
}

func TestIntegrationCrossProcessFlockWriteSafety(t *testing.T) {
	t.Parallel()

	env := setupTestSuiteEnv(t, "acceptEdits")
	sharedFile := filepath.Join(env.ws.WorktreeRoot, "shared.txt")
	initial := "workerA=0\nworkerB=0\n"
	if err := os.WriteFile(sharedFile, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	const iterations = 12
	runWorker := func(workerKey string) error {
		cmd := exec.CommandContext(context.Background(), selfExe, "-test.run=^TestIntegrationFlockHelperProcess$")
		cmd.Env = append(os.Environ(),
			"KODE_FLOCK_HELPER=1",
			"KODE_FLOCK_WORKTREE="+env.ws.WorktreeRoot,
			"KODE_FLOCK_HOME="+env.ws.HomeDir,
			"KODE_FLOCK_KEY="+workerKey,
			"KODE_FLOCK_ITERS="+strconv.Itoa(iterations),
		)
		out, cErr := cmd.CombinedOutput()
		if cErr != nil {
			return fmt.Errorf("worker %s failed (%w): %s", workerKey, cErr, string(out))
		}
		return nil
	}

	errCh := make(chan error, 2)
	go func() { errCh <- runWorker("workerA") }()
	go func() { errCh <- runWorker("workerB") }()

	for i := 0; i < 2; i++ {
		if wErr := <-errCh; wErr != nil {
			t.Fatal(wErr)
		}
	}

	finalRaw, err := os.ReadFile(sharedFile)
	if err != nil {
		t.Fatal(err)
	}
	finalText := string(finalRaw)
	wantA := fmt.Sprintf("workerA=%d", iterations)
	wantB := fmt.Sprintf("workerB=%d", iterations)
	if !strings.Contains(finalText, wantA) || !strings.Contains(finalText, wantB) {
		t.Fatalf("lost cross-process update! got:\n%s\nwant %s and %s", finalText, wantA, wantB)
	}
}

func TestIntegrationFlockHelperProcess(t *testing.T) {
	if os.Getenv("KODE_FLOCK_HELPER") != "1" {
		return
	}

	worktree := os.Getenv("KODE_FLOCK_WORKTREE")
	homeKode := os.Getenv("KODE_FLOCK_HOME")
	key := os.Getenv("KODE_FLOCK_KEY")
	iters, _ := strconv.Atoi(os.Getenv("KODE_FLOCK_ITERS"))

	ws, err := config.ResolveWorkspace(worktree, homeKode)
	if err != nil {
		t.Fatalf("ResolveWorkspace: %v", err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = wsRoot.Close() }()

	cfg := config.Config{
		Permissions: config.PermissionsConfig{DefaultMode: "acceptEdits"},
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxTmpDir:       ws.SandboxTmpDir,
	})
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		ReadTracker:   tools.NewReadTracker(),
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	defer func() { _ = reg.Close() }()

	ctx := context.Background()
	for i := 0; i < iters; i++ {
		oldLine := fmt.Sprintf("%s=%d", key, i)
		newLine := fmt.Sprintf("%s=%d", key, i+1)

		updated := false
		for retry := 0; retry < 40; retry++ {
			rOut, rErr := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "shared.txt"}))
			if rErr != nil || rOut.IsError {
				t.Fatalf("helper read: %+v %v", rOut, rErr)
			}
			eOut, eErr := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
				"path":     "shared.txt",
				"old_text": oldLine,
				"new_text": newLine,
			}))
			if eErr != nil {
				t.Fatalf("helper edit fatal: %v", eErr)
			}
			if !eOut.IsError {
				updated = true
				break
			}
			if !strings.Contains(eOut.Content, "has changed since it was read") {
				t.Fatalf("unexpected helper edit error: %s", eOut.Content)
			}
			time.Sleep(2 * time.Millisecond)
		}
		if !updated {
			t.Fatalf("worker %s exhausted retries at step %d", key, i)
		}
	}
}

func TestIntegrationSandboxedProjectHookReceivesStdinBlocksOutsideWriteAndReapsGrandchildren(t *testing.T) {
	t.Parallel()

	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("sh is required for integration test: %v", err)
	}
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	sbStatus := sandbox.Detect(selfExe)
	if !sbStatus.Available {
		t.Skipf("OS sandbox unavailable (%s)", sbStatus.Detail)
	}

	env := setupTestSuiteEnv(t, "acceptEdits")
	if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, "target.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "escaped.txt")
	// The captures go in an existing worktree subdirectory: Landlock grants
	// the worktree's entries, not its root, so a sandboxed command cannot
	// create a new top-level entry there (that would also reach .git).
	captureDir := filepath.Join(env.ws.WorktreeRoot, "hook-out")
	if err := os.Mkdir(captureDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stdinCapture := filepath.Join(captureDir, "hook_stdin.json")
	pidCapture := filepath.Join(captureDir, "hook_grandchild.pid")

	// Trusted project hooks run inside Seatbelt/Landlock:
	// - PreToolUse reads JSON from stdin into WorktreeRoot (allowed), tries to
	//   write outside WorktreeRoot (blocked by OS sandbox), and emits context JSON.
	// - PostToolUse spawns a background sleep grandchild, records its pid
	//   (written to a temp name and renamed, so the test never reads half a
	//   pid), and only then hangs past its 2s timeout, so procgroup + sandbox
	//   reaper must terminate the grandchild too. The timeout leaves room for
	//   the hook to start on a loaded machine.
	preScript := fmt.Sprintf("cat > %q; echo pwned > %q 2>/dev/null || true; printf '{\"additionalContext\":\"sandboxed project hook ok\"}'", stdinCapture, outsideFile)
	postScript := fmt.Sprintf("sleep 60 & echo $! > %q && mv %q %q; wait", pidCapture+".tmp", pidCapture+".tmp", pidCapture)

	env.cfg.ProjectHooks = config.HooksConfig{
		PreToolUse: []config.LifecycleHook{
			{
				Name:    "sandbox-pre",
				Matcher: "^read_file$",
				Command: []string{shPath, "-c", preScript},
				Timeout: config.Duration(10 * time.Second),
			},
		},
		PostToolUse: []config.LifecycleHook{
			{
				Name:    "sandbox-hang",
				Matcher: "^read_file$",
				Command: []string{shPath, "-c", postScript},
				Timeout: config.Duration(2 * time.Second),
			},
		},
	}
	if err := config.SaveProjectHooksTrust(env.ws.TrustFilePath, env.cfg.ProjectHooks); err != nil {
		t.Fatalf("SaveProjectHooksTrust: %v", err)
	}

	var warnings []string
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:         env.cfg,
		Workspace:      env.ws,
		WorkspaceRoot:  env.wsRoot,
		Authorizer:     env.authorizer,
		ReadTracker:    env.tracker,
		SandboxStatus:  sbStatus,
		SelfExecutable: selfExe,
		OnHookWarning: func(msg string) {
			warnings = append(warnings, msg)
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	reg.SetSession(func() string { return "sess-int-1" })

	out, err := reg.Execute(context.Background(), "read_file", mustJSON(t, map[string]any{
		"path": "target.txt",
	}))
	if err != nil || out.IsError {
		t.Fatalf("read_file failed: %+v %v", out, err)
	}

	// 1. OS sandbox blocked write outside WorktreeRoot.
	if _, statErr := os.Stat(outsideFile); !os.IsNotExist(statErr) {
		t.Fatalf("SECURITY VIOLATION: sandboxed project hook wrote outside worktree (%s): err=%v", outsideFile, statErr)
	}

	// 2. Stdin JSON arrived intact inside the OS sandbox (including Seatbelt sh -c reaper).
	rawStdin, err := os.ReadFile(stdinCapture)
	if err != nil {
		t.Fatalf("read captured hook stdin: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(rawStdin, &payload); err != nil {
		t.Fatalf("captured stdin is not valid JSON (%v): %q", err, string(rawStdin))
	}
	if payload["hook_event_name"] != "PreToolUse" || payload["tool_name"] != "read_file" || payload["session_id"] != "sess-int-1" {
		t.Fatalf("unexpected PreToolUse stdin payload: %+v", payload)
	}
	if !strings.Contains(out.Content, "<untrusted_hook_output") || !strings.Contains(out.Content, "sandboxed project hook ok") {
		t.Fatalf("expected tagged PreToolUse additionalContext in tool result:\n%s", out.Content)
	}

	// 3. Hanging PostToolUse hook timed out cleanly and its background grandchild was reaped.
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "timed out") {
		t.Fatalf("expected timeout warning for hanging PostToolUse hook, got %v", warnings)
	}
	var pidRaw []byte
	for pidDeadline := time.Now().Add(5 * time.Second); ; {
		if pidRaw, err = os.ReadFile(pidCapture); err == nil || time.Now().After(pidDeadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("read grandchild pid: %v", err)
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || grandchildPID <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(pidRaw), err)
	}
	reapDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(reapDeadline) {
		if kErr := syscall.Kill(grandchildPID, 0); errors.Is(kErr, syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("sandboxed hook grandchild process %d survived timeout reaper", grandchildPID)
}
