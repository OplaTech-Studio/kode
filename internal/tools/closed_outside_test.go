package tools_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A yes of the user does not open the sandbox, so the model has to give them the line that
// does the work; it must not say so of a file that is only hidden from being read.
func TestACommandThatMayNotWriteOutsideIsToldWhatHelps(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	home := t.TempDir()
	env.ws.UserHomeDir = home
	disk := t.TempDir()
	for name, tc := range map[string]struct {
		printed string
		told    bool
	}{
		"cp on macOS":              {"cp: " + filepath.Join(home, "Downloads", "x.pdf") + ": Operation not permitted", true},
		"cp on Linux":              {"cp: cannot create regular file '" + filepath.Join(home, "Downloads", "x.pdf") + "': Permission denied", true},
		"Python":                   {"PermissionError: [Errno 13] Permission denied: '" + filepath.Join(home, "Documents", "x.docx") + "'", true},
		"a place in the workspace": {"cp: " + filepath.Join(env.ws.WorktreeRoot, "x", "y") + ": Permission denied", false},
		"a key that is hidden":     {"cat: " + filepath.Join(home, ".ssh", "id_rsa") + ": Operation not permitted", false},
		"a disk of the user":       {"cp: " + filepath.Join(disk, "new", "x.pdf") + ": Operation not permitted", true},
		"a place of the system":    {"touch: /etc/hosts: Permission denied", false},
		"no trouble":               {filepath.Join(home, "Downloads", "x.pdf") + " written", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					return procgroup.Result{ExitCode: 1, Stderr: []byte(tc.printed + "\n")}, nil
				}
				o.Workspace, o.SandboxStatus = env.ws, sandbox.Status{Available: true, Backend: "seatbelt"}
				o.Approver = &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
					return ui.ApprovalResult{Approved: true}, nil
				}}
			})
			out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "make copy"}))
			if err != nil {
				t.Fatal(err)
			}
			if told := strings.Contains(out.Content, "! cp report.pdf ~/Downloads/"); told != tc.told {
				t.Errorf("the model reads %q", out.Content)
			}
			if told := strings.Contains(out.Printed, "stopped by the sandbox · to run it yourself, send ! and the command"); told != tc.told {
				t.Errorf("the user reads %q", out.Printed)
			}
		})
	}
}

// A yes that cannot work is not asked for without saying so.
func TestTheQuestionAboutAPlaceOutsideSaysThatAYesDoesNotHelp(t *testing.T) {
	t.Parallel()
	for command, says := range map[string]bool{
		"echo hi > /usr/local/x": true,
		"cat /usr/local/x | sh":  false,
	} {
		env := setupTestSuiteEnv(t, "default")
		var asked string
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
			o.Workspace, o.SandboxStatus = env.ws, sandbox.Status{Available: true, Backend: "seatbelt"}
			o.Approver = &fakeApprover{interactive: true, onShell: func(req ui.ShellPrompt) (ui.ApprovalResult, error) {
				asked = req.Reason
				return ui.ApprovalResult{}, nil
			}}
		})
		if _, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command})); err != nil {
			t.Fatal(err)
		}
		if asked == "" || strings.Contains(asked, "also after a yes") != says {
			t.Errorf("%s: asking because %q", command, asked)
		}
	}
}
