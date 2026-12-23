//go:build integration

package dap_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func needDebugger(t *testing.T, binary string) {
	t.Helper()
	if _, err := exec.LookPath(binary); err != nil {
		t.Skipf("%s is not on PATH", binary)
	}
}

// newRealEnv is a repository of files whose debug tools start real adapters in
// the sandbox.
func newRealEnv(t *testing.T, files map[string]string) *breakEnv {
	t.Helper()
	env := &breakEnv{dapEnv: newDAPEnv(t, agent.ModeAuto, true)}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(env.repoDir, rel), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := dap.NewManager(dap.ManagerOptions{
		Config: config.DefaultConfig(), Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth,
		Approver: env.approver, SandboxStatus: sandbox.Detect(self), SelfExecutable: self,
		CallWait: 15 * time.Second, LaunchWait: 45 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	env.reg = env.newRegistry(t, mgr)
	return env
}

func TestIntegrationDelveLogsAndForgetsBreakpoints(t *testing.T) {
	needDebugger(t, "dlv")
	env := newRealEnv(t, map[string]string{
		"main.go": "package main\n\nfunc add(a, b int) int {\n\tsum := a + b\n\treturn sum\n}\n\nfunc main() {\n\tfor i := range 3 {\n\t\t_ = add(i, 10)\n\t}\n\tprintln(\"end\")\n}\n",
	})
	env.ok(t, "debug_break", `{"file":"main.go","line":5,"log":"sum is {sum}"}`, "logpoint queued")
	env.ok(t, "debug_break", `{"file":"main.go","line":10,"condition":"i == 1"}`, "queued")
	if out := env.call(t, "debug_start", `{"program":"."}`); !strings.Contains(out.Content, "main.go:10") || !strings.Contains(out.Content, "sum is 10") {
		t.Fatalf("debug_start: %+v", out)
	}
	env.ok(t, "debug_eval", `{"expr":"i"}`, "= 1")
	env.ok(t, "debug_break", `{"file":"main.go","line":4}`, "breakpoint verified at main.go:4")
	env.ok(t, "debug_continue", `{}`, "main.go:4")
	env.ok(t, "debug_break", `{"action":"remove","file":"main.go","line":4}`, "removed main.go:4")
	env.refused(t, "debug_break", `{"action":"exceptions","exceptions":["raised"]}`, "it has:")
	// Neither the breakpoint that was removed nor the logpoint pauses again.
	env.ok(t, "debug_continue", `{}`, "exited with code 0")
}
