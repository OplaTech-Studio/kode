package dap_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A manager that was never built refuses every call and reports itself idle
// instead of panicking.
func TestAnAbsentManagerRefusesEveryCall(t *testing.T) {
	t.Parallel()

	var mgr *dap.Manager
	mgr.SetOnPauseChange(func(ui.DebugPauseState) {})
	mgr.Reset()
	if err := mgr.Close(); err != nil {
		t.Errorf("Close() of an absent manager = %v", err)
	}
	if st := mgr.Status(); st.Active || st.State != "idle" {
		t.Errorf("Status() of an absent manager = %+v, want an idle one", st)
	}
	ctx := context.Background()
	calls := []struct {
		tool string
		call func() (tools.CallOutput, error)
	}{
		{"debug_start", func() (tools.CallOutput, error) { return mgr.Start(ctx, dap.StartRequest{Program: "."}) }},
		{"debug_attach", func() (tools.CallOutput, error) { return mgr.Attach(ctx, os.Getpid()) }},
		{"debug_break", func() (tools.CallOutput, error) { return mgr.Break(ctx, dap.BreakRequest{Action: "list"}) }},
		{"debug_continue", func() (tools.CallOutput, error) { return mgr.Continue(ctx) }},
		{"debug_step", func() (tools.CallOutput, error) { return mgr.Step(ctx, "over") }},
		{"debug_stack", func() (tools.CallOutput, error) { return mgr.Stack(ctx) }},
		{"debug_eval", func() (tools.CallOutput, error) { return mgr.Eval(ctx, dap.EvalRequest{Expr: "x"}) }},
		{"debug_stop", func() (tools.CallOutput, error) { return mgr.StopTool(ctx) }},
	}
	for _, tc := range calls {
		out, err := tc.call()
		if err != nil || !out.IsError || !strings.Contains(out.Content, "debugger manager is not initialized") {
			t.Errorf("%s = (%+v, %v), want a refusal that says the manager is not initialized", tc.tool, out, err)
		}
	}
}

// A debugger needs a workspace it can guard: without a root, or with a
// directory of the workspace that is gone, it is not built.
func TestAManagerNeedsAWorkspaceItCanGuard(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	missing := filepath.Join(env.base, "gone")
	for name, tc := range map[string]struct {
		change func(*dap.ManagerOptions)
		want   string
	}{
		"no workspace root": {
			func(opts *dap.ManagerOptions) { opts.WorkspaceRoot = nil },
			"dap: WorkspaceRoot (*os.Root) is required",
		},
		"a worktree that is gone": {
			func(opts *dap.ManagerOptions) { opts.Workspace.WorktreeRoot = missing },
			"dap: stat worktree",
		},
		"an added directory that is gone": {
			func(opts *dap.ManagerOptions) { opts.Workspace.AddedDirs = []string{missing} },
			"dap: stat worktree",
		},
	} {
		t.Run(name, func(t *testing.T) {
			opts := dap.ManagerOptions{
				Config:        config.DefaultConfig(),
				Workspace:     env.ws,
				WorkspaceRoot: env.wsRoot,
				Authorizer:    env.auth,
				Approver:      env.approver,
			}
			tc.change(&opts)
			mgr, err := dap.NewManager(opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) || mgr != nil {
				t.Fatalf("NewManager with %s = (%v, %v), want an error that says %q", name, mgr, err, tc.want)
			}
		})
	}
}

// Without a permission authorizer no debug tool can tell whether it may run,
// so every one of them refuses.
func TestADebuggerWithoutAnAuthorizerRefusesEveryTool(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	mgr := env.managerWith(t, func(opts *dap.ManagerOptions) { opts.Authorizer = nil })
	ctx := context.Background()
	calls := []struct {
		tool string
		call func() (tools.CallOutput, error)
	}{
		{"debug_start", func() (tools.CallOutput, error) { return mgr.Start(ctx, dap.StartRequest{Program: "."}) }},
		{"debug_attach", func() (tools.CallOutput, error) { return mgr.Attach(ctx, os.Getpid()) }},
		{"debug_break", func() (tools.CallOutput, error) { return mgr.Break(ctx, dap.BreakRequest{File: "main.go", Line: 4}) }},
		{"debug_continue", func() (tools.CallOutput, error) { return mgr.Continue(ctx) }},
		{"debug_step", func() (tools.CallOutput, error) { return mgr.Step(ctx, "over") }},
		{"debug_stack", func() (tools.CallOutput, error) { return mgr.Stack(ctx) }},
		{"debug_eval", func() (tools.CallOutput, error) { return mgr.Eval(ctx, dap.EvalRequest{Expr: "x"}) }},
		{"debug_stop", func() (tools.CallOutput, error) { return mgr.StopTool(ctx) }},
	}
	for _, tc := range calls {
		out, err := tc.call()
		want := tc.tool + ": permission authorizer is not configured"
		if err != nil || !out.IsError || !strings.Contains(out.Content, want) {
			t.Errorf("%s = (%+v, %v), want a refusal that says %q", tc.tool, out, err, want)
		}
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started without an authorizer", n)
	}
}

func TestDebugStepRefusesAKindItDoesNotHave(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	mgr := env.newManager(t, "")
	for _, kind := range []string{"", "next", "Sideways"} {
		out, err := mgr.Step(context.Background(), kind)
		if err != nil || !out.IsError || !strings.Contains(out.Content, "debug_step: invalid kind") ||
			!strings.Contains(out.Content, "over, in, or out") {
			t.Errorf("debug_step(%q) = (%+v, %v), want the three kinds listed", kind, out, err)
		}
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started for a step that was refused", n)
	}
}

func TestDebugStartRefusesFieldsItCannotPassOn(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	mgr := env.newManager(t, "")
	for name, tc := range map[string]struct {
		req  dap.StartRequest
		want string
	}{
		"a NUL in the target": {
			dap.StartRequest{Program: "main\x00.go"},
			"target path must not contain NUL bytes",
		},
		"more arguments than are allowed": {
			dap.StartRequest{Program: ".", Args: slices.Repeat([]string{"-v"}, 65)},
			"at most 64 target arguments are allowed",
		},
		"a NUL in an argument": {
			dap.StartRequest{Program: ".", Args: []string{"-v", "a\x00b"}},
			"args[1] contains a NUL byte",
		},
		"an argument over 4 KiB": {
			dap.StartRequest{Program: ".", Args: []string{strings.Repeat("a", 4097)}},
			"args[0] exceeds 4096 bytes",
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := mgr.Start(context.Background(), tc.req)
			if err != nil || !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("debug_start(%+v) = (%+v, %v), want a refusal that says %q", tc.req, out, err, tc.want)
			}
		})
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started with fields that were refused", n)
	}
}

// A breakpoint goes into a source file of the workspace: a flag, a directory,
// a file too big or binary, a link into kode's configuration and a file that
// is gone are all refused before anything is sent.
func TestADebugBreakTargetMustBeAWorkspaceSourceFile(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	env.write(t, "big.go", strings.Repeat("// a line of source\n", (1<<20)/20+2), 0o600)
	env.write(t, "data.go", "package main\x00\x01", 0o600)
	env.write(t, "sub/main.go", "package sub\n", 0o600)
	if err := os.WriteFile(filepath.Join(env.ws.HomeDir, "secret.txt"), []byte("key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(env.ws.HomeDir, "secret.txt"), filepath.Join(env.repoDir, "leak.go")); err != nil {
		t.Fatal(err)
	}
	mgr := env.newManager(t, "")
	cases := []struct {
		name, file, want string
	}{
		{"a flag instead of a path", "-flag.go", "leading '-' flags are not allowed in target path"},
		{"a flag behind a dot", "./-flag.go", "leading '-' flags are not allowed in target path"},
		{"the workspace root", ".", "breakpoint target must be a source file, not a directory"},
		{"a directory", "sub", "sub is not a regular file"},
		{"a file over 1 MiB", "big.go", "big.go exceeds 1 MiB source limit"},
		{"a binary file", "data.go", "data.go appears to be a binary file"},
		{"a link into kode's configuration", "leak.go", "access to protected path (~/.kode or outside workspace) is blocked"},
		{"a file that is not there", "missing.go", "workspace target missing.go"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := mgr.Break(context.Background(), dap.BreakRequest{File: tc.file, Line: 4})
			if err != nil || !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("debug_break in %q = (%+v, %v), want a refusal that names %q", tc.file, out, err, tc.want)
			}
		})
	}

	// An absolute path inside the workspace names that file and no way out.
	abs := filepath.Join(env.repoDir, "main.go")
	out, err := mgr.Break(context.Background(), dap.BreakRequest{File: abs, Line: 4})
	if err != nil || out.IsError || !strings.Contains(out.Content, "queued at main.go:4") {
		t.Errorf("debug_break in %q = (%+v, %v), want it queued at main.go:4", abs, out, err)
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started for breakpoints", n)
	}
}

// A file the user denied reading is no place for a breakpoint or a launch.
func TestADeniedPathIsNoDebugTarget(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	perms := config.DefaultConfig().Permissions
	perms.DefaultMode = string(agent.ModeAuto)
	perms.DenyPaths = []string{"main.go"}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:           perms,
		WorktreeRoot:     env.ws.WorktreeRoot,
		HomeKodeDir:      env.ws.HomeDir,
		SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.auth = auth
	mgr := env.newManager(t, "")
	ctx := context.Background()

	out, err := mgr.Break(ctx, dap.BreakRequest{File: "main.go", Line: 4})
	if err != nil || !out.IsError || !strings.Contains(out.Content, `is blocked by deny_paths rule "main.go"`) {
		t.Errorf("debug_break in a denied file = (%+v, %v)", out, err)
	}
	out, err = mgr.Start(ctx, dap.StartRequest{Program: "main.go"})
	if err != nil || !out.IsError || !strings.Contains(out.Content, `is blocked by deny_paths rule "main.go"`) {
		t.Errorf("debug_start on a denied file = (%+v, %v)", out, err)
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started for a denied file", n)
	}
}

// poisonEmptyDebugger is a dlv with no bytes in it.
func poisonEmptyDebugger(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
}

// poisonUnrunnableDebugger is a dlv without the execute bit.
func poisonUnrunnableDebugger(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// poisonPipedDebugger is a named pipe where dlv should be.
func poisonPipedDebugger(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

// poisonUnreadableDebugger is a dlv the user may not open. Root opens it and
// finds it empty, which is refused too.
func poisonUnreadableDebugger(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
}

// A debugger binary that is empty, has no execute bit, is a pipe, or cannot be
// opened is not used as the debugger of this workspace.
func TestABadDebuggerInPathIsNotUsed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, want string
		poison     func(*testing.T, string)
	}{
		{"an empty file", "adapter binary size out of bounds", poisonEmptyDebugger},
		{"a file without the execute bit", "adapter candidate is not executable", poisonUnrunnableDebugger},
		{"a named pipe", "adapter candidate is not a regular file", poisonPipedDebugger},
		{"a file kode cannot open", "no safe dlv binary found in PATH", poisonUnreadableDebugger},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newDAPEnv(t, agent.ModeAuto, true)
			poisonDir := filepath.Join(env.base, "poison")
			if err := os.MkdirAll(poisonDir, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.poison(t, filepath.Join(poisonDir, "dlv"))
			mgr := env.newManager(t, poisonDir)
			out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
			if err != nil || !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("debug_start with %s in PATH = (%+v, %v), want a refusal that says %q", tc.name, out, err, tc.want)
			}
			if n := env.spawned.Load(); n != 0 {
				t.Errorf("%d debug adapters were started with only %s in PATH", n, tc.name)
			}
		})
	}
}

// A dlv that is no debugger is skipped for one that is.
func TestASafeDebuggerAfterABadOneIsUsed(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	poisonDir := filepath.Join(env.base, "poison")
	if err := os.MkdirAll(poisonDir, 0o700); err != nil {
		t.Fatal(err)
	}
	poisonPipedDebugger(t, filepath.Join(poisonDir, "dlv"))
	mgr := env.newManager(t, strings.Join([]string{poisonDir, env.safeBin}, string(filepath.ListSeparator)))
	out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
	if err != nil || out.IsError {
		t.Fatalf("debug_start with a pipe before the real dlv = (%+v, %v)", out, err)
	}
	canon, err := filepath.EvalSymlinks(env.dlvPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := env.lastBin.Load().(string); got != canon {
		t.Errorf("started %q, want the dlv after the pipe (%q)", got, canon)
	}
}

// The adapters are searched for on the PATH the child environment has, plus
// the places toolchains keep them; a config that hides PATH leaves nothing.
func TestTheAdapterSearchPathComesFromTheConfig(t *testing.T) {
	env := newDAPEnv(t, agent.ModeAuto, true)
	ctx := context.Background()

	t.Setenv("PATH", env.safeBin)
	mgr := env.managerWith(t, func(opts *dap.ManagerOptions) { opts.SearchPath = "" })
	out, err := mgr.Start(ctx, dap.StartRequest{Program: "."})
	if err != nil || out.IsError {
		t.Fatalf("debug_start with PATH = %q = (%+v, %v)", env.safeBin, out, err)
	}
	canon, err := filepath.EvalSymlinks(env.dlvPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := env.lastBin.Load().(string); got != canon {
		t.Errorf("started %q, want the dlv on PATH (%q)", got, canon)
	}
	if _, err := mgr.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	hidden := config.DefaultConfig()
	hidden.Remote.APIKeyEnv = "PATH" // the child environment is stripped of it
	before := env.spawned.Load()
	mgr = env.managerWith(t, func(opts *dap.ManagerOptions) {
		opts.Config = hidden
		opts.SearchPath = ""
	})
	out, err = mgr.Start(ctx, dap.StartRequest{Program: "."})
	if err != nil || !out.IsError || !strings.Contains(out.Content, "dlv not found in PATH") {
		t.Errorf("debug_start with PATH hidden from the child environment = (%+v, %v), want no dlv found", out, err)
	}
	if n := env.spawned.Load(); n != before {
		t.Errorf("a debug adapter was started without a PATH to find it on")
	}

	for name, lookPath := range map[string]func(string) (string, error){
		"a lookup that finds nothing": func(string) (string, error) { return "", nil },
		"a lookup that fails":         func(string) (string, error) { return "", errors.New("not on PATH") },
	} {
		mgr := env.managerWith(t, func(opts *dap.ManagerOptions) { opts.LookPath = lookPath })
		out, err := mgr.Start(ctx, dap.StartRequest{Program: "."})
		if err != nil || !out.IsError || !strings.Contains(out.Content, "dlv not found in PATH") {
			t.Errorf("debug_start with %s = (%+v, %v), want no dlv found", name, out, err)
		}
	}
}

// A launch whose commands cannot be written out for the permission rules is
// refused, instead of being judged on a line that says something else.
func TestALaunchWhoseCommandCannotBeQuotedIsRefused(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	spec := dap.AdapterSpec{
		Language:   "go",
		Name:       "dlv",
		Binary:     "dlv",
		Extensions: []string{".go"},
		Transport:  dap.TransportStdio,
		AdapterID:  "dlv",
		Commands: func(_, slashRel string) [][]string {
			return [][]string{{"go", "build", slashRel + "\x00"}}
		},
		BuildLaunchArgs: func(dap.LaunchTarget) (map[string]any, error) {
			return map[string]any{"request": "launch"}, nil
		},
	}
	mgr := env.managerWith(t, func(opts *dap.ManagerOptions) { opts.Adapters = []dap.AdapterSpec{spec} })
	out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
	if err != nil || !out.IsError || !strings.Contains(out.Content, "cannot be shell-quoted") {
		t.Fatalf("debug_start with an unquotable command = (%+v, %v), want a refusal", out, err)
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started for an unquotable command", n)
	}
}

// A first build without optimizations can take minutes. It gets more time than a program gets to
// stop, and when that is over the message names the build, not a deadline of kode's own.
func TestABuildThatTakesTooLongIsNamed(t *testing.T) {
	t.Parallel()
	for name, answers := range map[string]bool{"before the target is known": false, "before the launch is answered": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newDAPEnv(t, agent.ModeAuto, true)
			env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
				if cmd != "launch" {
					peer.defaultHandle(cmd)
				} else if answers {
					peer.event("initialized", map[string]any{})
				}
			}
			mgr := env.managerWith(t, func(opts *dap.ManagerOptions) { opts.LaunchWait = 300 * time.Millisecond })
			out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
			if err != nil || !out.IsError || !strings.Contains(out.Content, "dlv did not finish launch within 300ms, which builds the program first") {
				t.Fatalf("debug_start = (%+v, %v)", out, err)
			}
		})
	}
}
