package tools_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A server started with &, or that leaves the command by itself, is gone when the command is over,
// which the model cannot see.
func TestTheModelHearsThatAServerEndedWithItsCommand(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.authorizer, ReadTracker: env.tracker,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Approver: &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
			return ui.ApprovalResult{Approved: true}, nil
		}},
		Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stdout: []byte("200\n")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	for command, told := range map[string]bool{
		"./serve & sleep 1": true, "./serve --once": false, "pg_ctl -D data -l log start": true, "pg_ctl -D data status": false,
		"redis-server --port 7000 --daemonize yes": true, "redis-server --port 7000": false, "nginx -c $PWD/n.conf": true, "nginx -t": false,
	} {
		out := execToolOK(t, reg, "bash", map[string]any{"command": command})
		if strings.Contains(out.Content, "run_in_background keeps a server running") != told {
			t.Errorf("%s gives %q, want the note: %v", command, out.Content, told)
		}
	}
}
