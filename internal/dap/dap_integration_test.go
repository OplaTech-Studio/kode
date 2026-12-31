//go:build integration

package dap_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type autoTrustApprover struct{}

func (autoTrustApprover) CanAnswer() bool { return true }
func (autoTrustApprover) ApproveDebug(context.Context, ui.DebugTrustPrompt) (ui.ApprovalResult, error) {
	return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
}
func (autoTrustApprover) ApproveDebugStart(context.Context, ui.DebugStartPrompt) (ui.ApprovalResult, error) {
	return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
}
func (autoTrustApprover) ApproveDebugEval(context.Context, ui.DebugEvalPrompt) (ui.ApprovalResult, error) {
	return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
}

func TestIntegrationRealDelveDAPProgramAndTestInsideSandbox(t *testing.T) {
	if _, err := exec.LookPath("dlv"); err != nil {
		t.Skip("dlv not found in PATH")
	}

	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	outsideTarget := filepath.Join(base, "outside-escape.txt")
	for _, dir := range []string{filepath.Join(repoDir, ".git"), filepath.Join(repoDir, "run"), homeKode} { // on some Linux nothing is created in the root itself
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secretFile := filepath.Join(homeKode, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("SUPER_SECRET_TOKEN"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/dapdemo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mainSrc := `package main

import (
	"os"
	"os/exec"
	"strconv"
)

func addAndProbe(a, b int, outsidePath, secretPath string) int {
	_ = os.WriteFile("run/debuggee.pid", strconv.AppendInt(nil, int64(os.Getpid()), 10), 0o600)
	bg := exec.Command("sleep", "60")
	if err := bg.Start(); err == nil && bg.Process != nil {
		_ = os.WriteFile("run/child.pid", strconv.AppendInt(nil, int64(bg.Process.Pid), 10), 0o600)
	}
	outsideBlocked := os.WriteFile(outsidePath, []byte("escaped"), 0o600) != nil
	_, readErr := os.ReadFile(secretPath)
	secretBlocked := readErr != nil
	sum := a + b
	doubled := sum * 2
	if !outsideBlocked || !secretBlocked {
		return -1
	}
	return doubled
}

func main() {
	res := addAndProbe(19, 23, ` + strconv.Quote(outsideTarget) + `, ` + strconv.Quote(secretFile) + `)
	_ = res
}
`
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	testSrc := `package main

import "testing"

func multiply(x, y int) int {
	prod := x * y
	return prod
}

func TestMultiply(t *testing.T) {
	got := multiply(6, 7)
	if got != 42 {
		t.Fatalf("got %d", got)
	}
}
`
	if err := os.WriteFile(filepath.Join(repoDir, "main_test.go"), []byte(testSrc), 0o644); err != nil {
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

	selfExe, _ := os.Executable()
	sbStatus := sandbox.Detect(selfExe)

	cfg := config.DefaultConfig()
	cfg.Permissions.DefaultMode = string(agent.ModeAuto)
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxAvailable:    sbStatus.Available,
	})
	if err != nil {
		t.Fatal(err)
	}

	var latestPause ui.DebugPauseState
	mgr, err := dap.NewManager(dap.ManagerOptions{
		Config:         cfg,
		Workspace:      ws,
		WorkspaceRoot:  wsRoot,
		Authorizer:     auth,
		Approver:       autoTrustApprover{},
		SandboxStatus:  sbStatus,
		SelfExecutable: selfExe,
		CallWait:       15 * time.Second,
		LaunchWait:     45 * time.Second,
		OnPauseChange:  func(st ui.DebugPauseState) { latestPause = st },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		SandboxStatus: sbStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(context.Background(), dap.NewProvider(mgr)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// 1. Set breakpoint on `doubled := sum * 2` (line 19 of main.go) before launch.
	bpOut, err := reg.Execute(ctx, "debug_break", json.RawMessage(`{"file":"main.go","line":19}`))
	if err != nil || bpOut.IsError {
		t.Fatalf("debug_break: %+v %v", bpOut, err)
	}

	// 2. Start debugging main package.
	startOut, err := reg.Execute(ctx, "debug_start", json.RawMessage(`{"program":"."}`))
	if err != nil || startOut.IsError {
		t.Fatalf("debug_start: %+v %v", startOut, err)
	}
	if !strings.Contains(startOut.Content, "main.go:19") || !strings.Contains(startOut.Content, "sum") {
		t.Fatalf("expected stop at main.go:19 with sum local:\n%s", startOut.Content)
	}
	if !latestPause.Paused || latestPause.Location != "main.go:19" {
		t.Fatalf("expected live UI pause state at main.go:19, got %+v", latestPause)
	}

	// If OS sandbox is available on this host (Seatbelt / Landlock), verify
	// confinement blocked both outside write and ~/.kode secret read!
	if sbStatus.Available {
		if _, statErr := os.Stat(outsideTarget); statErr == nil {
			t.Fatal("debuggee wrote outside the workspace despite OS sandbox")
		}
		// Delve may or may not report variable types, so accept both forms.
		blocked := regexp.MustCompile(`(?m)^\s*outsideBlocked( \(bool\))? = true$`)
		secret := regexp.MustCompile(`(?m)^\s*secretBlocked( \(bool\))? = true$`)
		if !blocked.MatchString(startOut.Content) || !secret.MatchString(startOut.Content) {
			t.Fatalf("expected OS sandbox to block outside write and ~/.kode secret read:\n%s", startOut.Content)
		}
	}

	// 3. Inspect stack trace.
	stackOut, err := reg.Execute(ctx, "debug_stack", json.RawMessage(`{}`))
	if err != nil || stackOut.IsError || !strings.Contains(stackOut.Content, "main.addAndProbe") {
		t.Fatalf("debug_stack: %+v %v", stackOut, err)
	}

	// 4. Step over line 19 (`doubled := sum * 2`) to line 20.
	stepOut, err := reg.Execute(ctx, "debug_step", json.RawMessage(`{"kind":"over"}`))
	if err != nil || stepOut.IsError || !strings.Contains(stepOut.Content, "main.go:20") {
		t.Fatalf("debug_step over: %+v %v", stepOut, err)
	}

	// 5. Evaluate `sum + doubled` (42 + 84 = 126).
	evalOut, err := reg.Execute(ctx, "debug_eval", json.RawMessage(`{"expr":"sum + doubled"}`))
	if err != nil || evalOut.IsError || !strings.Contains(evalOut.Content, "126") {
		t.Fatalf("debug_eval: %+v %v", evalOut, err)
	}

	debuggeePID := readPIDFile(t, filepath.Join(repoDir, "run", "debuggee.pid"))
	childPID := readPIDFile(t, filepath.Join(repoDir, "run", "child.pid"))

	// 6. Stop debug session and verify zero orphan processes and clean workspace.
	stopOut, err := reg.Execute(ctx, "debug_stop", json.RawMessage(`{}`))
	if err != nil || stopOut.IsError {
		t.Fatalf("debug_stop: %+v %v", stopOut, err)
	}
	if latestPause.Paused {
		t.Fatalf("expected UI pause cleared on debug_stop, got %+v", latestPause)
	}
	waitForProcessGone(t, debuggeePID, "debuggee")
	waitForProcessGone(t, childPID, "debuggee background child")

	entries, err := os.ReadDir(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "__debug_bin") || strings.HasPrefix(ent.Name(), "__kode_debug_") {
			t.Errorf("leftover compiled debug binary in workspace: %s", ent.Name())
		}
	}

	// 7. Debug a Go test (`mode: "test"`), hit breakpoint in main_test.go, and continue to exit.
	mgr.Reset()
	if out, bErr := reg.Execute(ctx, "debug_break", json.RawMessage(`{"file":"main_test.go","line":7}`)); bErr != nil || out.IsError {
		t.Fatalf("debug_break main_test.go: %+v %v", out, bErr)
	}
	testStartOut, err := reg.Execute(ctx, "debug_start", json.RawMessage(`{"test":".","args":["-test.run","^TestMultiply$"]}`))
	if err != nil || testStartOut.IsError || !strings.Contains(testStartOut.Content, "main_test.go:7") {
		t.Fatalf("debug_start test mode: %+v %v", testStartOut, err)
	}
	contOut, err := reg.Execute(ctx, "debug_continue", json.RawMessage(`{}`))
	if err != nil || contOut.IsError || !strings.Contains(contOut.Content, "exited") {
		t.Fatalf("debug_continue test mode: %+v %v", contOut, err)
	}
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid %q in %s: %v", string(raw), path, err)
	}
	return pid
}

func waitForProcessGone(t *testing.T, pid int, label string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s process (pid %d) is still alive after debug_stop", label, pid)
}

// With real Delve, what the program writes to stdout and stderr is part of the
// result, however it was written.
func TestIntegrationRealDelveReportsProgramOutput(t *testing.T) {
	if _, err := exec.LookPath("dlv"); err != nil {
		t.Skip("dlv not found in PATH")
	}
	cases := []struct {
		name, src string
		want      []string
	}{
		{
			"both streams and the exit code",
			"package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc main() {\n\tfmt.Println(\"answer is 42\")\n\tfmt.Fprintln(os.Stderr, \"warning on stderr\")\n\tos.Exit(3)\n}\n",
			[]string{"exited with code 3", "answer is 42", "warning on stderr"},
		},
		{
			"many lines, then one written in pieces",
			"package main\n\nimport (\n\t\"fmt\"\n\t\"time\"\n)\n\nfunc main() {\n\tfor i := range 200 {\n\t\tfmt.Println(\"line\", i)\n\t}\n\tfor range 80 {\n\t\tfmt.Print(\".\")\n\t\ttime.Sleep(2 * time.Millisecond)\n\t}\n\tfmt.Println(\"done\")\n}\n",
			[]string{"earlier line(s) dropped", "line 199\n" + strings.Repeat(".", 80) + "done"},
		},
		{
			// The child outlives the launch wait, so only the program's own
			// exit can end it in time.
			"an exit while a child still holds the output",
			"package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"os/exec\"\n)\n\nfunc main() {\n\tchild := exec.Command(\"sleep\", \"61\")\n\tchild.Stdout, child.Stderr = os.Stdout, os.Stderr\n\tif err := child.Start(); err != nil {\n\t\tpanic(err)\n\t}\n\tfmt.Println(\"parent done\")\n\tos.Exit(3)\n}\n",
			[]string{"exited with code 3", "parent done"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newDAPEnv(t, agent.ModeAuto, true)
			if err := os.WriteFile(filepath.Join(env.repoDir, "main.go"), []byte(tc.src), 0o600); err != nil {
				t.Fatal(err)
			}
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			mgr, err := dap.NewManager(dap.ManagerOptions{
				Config: config.DefaultConfig(), Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth,
				Approver: autoTrustApprover{}, SandboxStatus: sandbox.Detect(self), SelfExecutable: self,
				CallWait: 15 * time.Second, LaunchWait: 45 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mgr.Close() })
			out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
			if err != nil || out.IsError {
				t.Fatalf("start: %+v %v", out, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.Content, want) {
					t.Errorf("result lacks %q:\n%s", want, out.Content)
				}
			}
		})
	}
}
