package tools_test

import (
	"context"
	"errors"
	"os"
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
	if err := os.Symlink(disk, filepath.Join(env.ws.WorktreeRoot, "data")); err != nil {
		t.Fatal(err)
	}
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
		"behind a link":            {"PermissionError: [Errno 13] Permission denied: 'data/out.csv'", true},
		"beside the workspace":     {"b.sh: 1: cannot create ../x: Permission denied", true},
		"a key from beside it":     {"cat: " + upTo(t, env.ws.WorktreeRoot, filepath.Join(home, ".ssh", "id_rsa")) + ": Permission denied", false},
		"no link":                  {"b.sh: 1: cannot create out/x: Permission denied", false},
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

// upTo is the way from dir to file, whose directory it makes, through "..".
func upTo(t *testing.T, dir, file string) string {
	t.Helper()
	rel, err := filepath.Rel(dir, file)
	if err := errors.Join(err, os.MkdirAll(filepath.Dir(file), 0o700)); err != nil {
		t.Fatal(err)
	}
	return rel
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
		semaphore         = "  File \"/usr/lib/python3.12/multiprocessing/synchronize.py\", line 57, in __init__\n    sl = self._semlock = _multiprocessing.SemLock(\n         ~~~~~~~^\n      kind, value, maxvalue, self._make_name(),\n         ^^^^^^^^\n      unlink_now)\n         ^^^^^^^\nPermissionError: [Errno 13] Permission denied"
	)
	env := setupTestSuiteEnv(t, "default")
	env.ws.UserHomeDir = t.TempDir()
	for name, tc := range map[string]struct{ printed, want string }{ // all notes, one behind the other
		"a semaphore of Python":     {semaphore, memory},
		"shared memory":             {"PermissionError: [Errno 13] Permission denied: '/psm_39cb9aa6'", memory},
		"shared memory by its path": {"bash: /dev/shm/x: Permission denied", memory},
		"a file in /tmp":            {"PermissionError: [Errno 13] Permission denied: '/tmp/kode-none'", tmp},
		"a folder called tmp":       {"b.sh: 1: cannot create data/tmp/out: Permission denied", root},
		"expect":                    {"- You have too many files are open.  Close some files or increase your per-process descriptor limit.", "terminal_start"},
		"no file left to open":      {"OSError: [Errno 24] Too many open files: 'x'", ""},
		"pip without a venv":        {"ERROR: Could not install packages due to an OSError: [Errno 13] Permission denied: '/home/u/.local/lib'\nCheck the permissions.", pip},
		"a program with a home":     {"Error: EACCES: permission denied, mkdir '" + filepath.Join(env.ws.UserHomeDir, ".config", "create-app") + "'", home},
		"Java without a home":       {"java.nio.file.AccessDeniedException: " + env.ws.UserHomeDir + "/.sbt/boot/sbt.boot.lock", home},
		".NET without a home":       {"System.UnauthorizedAccessException: Access to the path '" + env.ws.UserHomeDir + "/.aspnet/https' is denied.", home},
		"Hatch without a home":      {"Unable to create config file located at `" + env.ws.UserHomeDir + "/.config/hatch/config.toml`. Please check your permissions.", home},
		"cargo without a home":      {"error: failed to open: " + env.ws.UserHomeDir + "/.cargo/.crates.toml\n\nCaused by:\n  failed to create directory\n\nCaused by:\n  Permission denied (os error 13)", home},
		"a port in Rust":            {"called `Result::unwrap()` on an `Err` value: Os { code: 13, kind: PermissionDenied, message: \"Permission denied\" }", root + network},
		"Poetry without network":    {"All attempts to connect to pypi.org failed.", network},
		"tsx":                       {"Error: listen EACCES: permission denied /home/u/.kode/t/2/s/tsx-1000/7178.pipe", "node --import tsx --test" + network},
		"Gradle without network":    {"   > Could not determine a usable wildcard IP for this machine.", network},
		"sudo in a script":          {"sudo: The \"no new privileges\" flag is set, which prevents sudo from running as root.", "rights of root"},
		"Gradle's wrapper offline":  {"Exception in thread \"main\" java.net.UnknownHostException: services.gradle.org", network},
		"a port in .NET":            {"Unhandled exception: System.Net.Sockets.SocketException (13): Permission denied", network},
		"a port in Java":            {"java.net.SocketException: Permission denied", network},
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
			for _, note := range []string{root, memory, tmp, pip, home, network, "node --import tsx --test", "rights of root", "terminal_start"} {
				if told := strings.Contains(out.Content, note); told != strings.Contains(tc.want, note) {
					t.Errorf("%q is said: %v\n%s", note, told, out.Content)
				}
			}
		})
	}
}

// Java is the only program that has to be told where the temporary directory is, and it is told from
// the first refusal on.
func TestJavaThatMayNotWriteInTmpIsToldToRunAgain(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	if err := os.MkdirAll(env.ws.SandboxTmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.SandboxStatus = sandbox.Status{Available: true, Backend: "landlock"}
		o.Approver = &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
			return ui.ApprovalResult{Approved: true}, nil
		}}
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{ExitCode: 1, Stderr: []byte("java.nio.file.AccessDeniedException: /tmp/junit123\n")}, nil
		}
	})
	for _, want := range []string{"it is told of $TMPDIR", "/tmp is closed"} {
		if out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "make check"})); err != nil || !strings.Contains(out.Content, want) {
			t.Errorf("%q, %v, want %q", out.Content, err, want)
		}
	}
}
