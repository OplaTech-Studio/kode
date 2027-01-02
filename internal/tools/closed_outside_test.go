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

// What a program prints that the sandbox stopped seldom says why, and a wrong reason is worse
// than none: on a system where nobody may create files in the root of the project, every refusal
// was explained with that.
func TestTheReasonOfARefusalIsTheRightOne(t *testing.T) {
	t.Parallel()
	const (
		root, memory, tmp = "directly in the root of the project", "shared memory with a name", "/tmp is closed"
		pip, home         = "virtual environment", "put HOME=$TMPDIR in front"
		network           = "no network access"
		semaphore         = "  File \"/usr/lib/python3.12/multiprocessing/synchronize.py\", line 57, in __init__\n    sl = self._semlock = _multiprocessing.SemLock(\n                         ^^^^^^^^\nPermissionError: [Errno 13] Permission denied"
	)
	env := setupTestSuiteEnv(t, "default")
	env.ws.UserHomeDir = t.TempDir()
	for name, tc := range map[string]struct{ printed, want string }{ // all notes, one behind the other
		"a semaphore of Python":     {semaphore, memory},
		"shared memory":             {"PermissionError: [Errno 13] Permission denied: '/psm_39cb9aa6'", memory},
		"shared memory by its path": {"bash: /dev/shm/x: Permission denied", memory},
		"a file in /tmp":            {"PermissionError: [Errno 13] Permission denied: '/tmp/kode-none'", tmp},
		"pip without a venv":        {"ERROR: Could not install packages due to an OSError: [Errno 13] Permission denied: '/home/u/.local/lib'\nCheck the permissions.", pip},
		"a program with a home":     {"Error: EACCES: permission denied, mkdir '" + filepath.Join(env.ws.UserHomeDir, ".config", "create-app") + "'", home},
		"cargo without a home":      {"error: failed to open: " + env.ws.UserHomeDir + "/.cargo/.crates.toml\n\nCaused by:\n  failed to create directory\n\nCaused by:\n  Permission denied (os error 13)", home},
		"a port in Rust":            {"called `Result::unwrap()` on an `Err` value: Os { code: 13, kind: PermissionDenied, message: \"Permission denied\" }", root + network},
		"Poetry without network":    {"All attempts to connect to pypi.org failed.", network},
		"a port":                    {"Error: listen EACCES: permission denied 0.0.0.0:3456", network},
		"a folder in the root":      {"npm error code EACCES\nnpm error path " + env.ws.WorktreeRoot + "/deps\nnpm error Error: EACCES: permission denied, mkdir '" + env.ws.WorktreeRoot + "/deps'", root},
		"a file without its folder": {"touch: cannot touch 'go.sum': Permission denied", root},
		"a place of the system":     {"npm error code EACCES\nnpm error Error: EACCES: permission denied, mkdir '/usr/local/lib/x'", ""},
		"no refusal":                {"FAIL", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					return procgroup.Result{ExitCode: 1, Stderr: []byte(tc.printed + "\n")}, nil
				}
				o.Workspace = env.ws
				o.SandboxStatus = sandbox.Status{Available: true, Backend: "landlock", Gap: func(context.Context) string { return "closed" }}
				o.Approver = &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
					return ui.ApprovalResult{Approved: true}, nil
				}}
			})
			out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "make check"}))
			if err != nil {
				t.Fatal(err)
			}
			for _, note := range []string{root, memory, tmp, pip, home, network} {
				if told := strings.Contains(out.Content, note); told != strings.Contains(tc.want, note) {
					t.Errorf("%q is said: %v\n%s", note, told, out.Content)
				}
			}
		})
	}
}
