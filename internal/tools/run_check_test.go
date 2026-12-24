package tools_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestACheckRunsOnlyInTheSandbox(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	var policy *sandbox.Policy
	open := func(available bool, run tools.CommandRunner) *tools.Registry {
		reg, err := tools.NewCoreRegistry(tools.CoreOptions{
			Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.authorizer, ReadTracker: env.tracker,
			SandboxStatus: sandbox.Status{Available: available}, Runner: run,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		return reg
	}
	fails := func(_ context.Context, spec procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
		policy = p
		return procgroup.Result{ExitCode: 3, Stdout: []byte(strings.Join(spec.Args, " ")), Stderr: []byte("no")}, nil
	}
	ws := env.ws
	ws.WorktreeRoot = t.TempDir()
	command := tools.CheckCommand{Command: "make check", Workspace: ws, Timeout: time.Minute}

	if _, _, err := open(false, fails).RunCheck(t.Context(), command); err == nil || policy != nil {
		t.Errorf("it ran without a sandbox: %v", err)
	}
	code, out, err := open(true, fails).RunCheck(t.Context(), command)
	if code != 3 || err != nil || !strings.Contains(out, "make check") || !strings.HasSuffix(out, "no") {
		t.Errorf("got %d, %q, %v", code, out, err)
	}
	if policy == nil || policy.WorktreeRoot != ws.WorktreeRoot || policy.AllowNetwork {
		t.Errorf("the policy is %+v", policy)
	}
	// Go asks git for the version of a program, and git has no history here.
	var flags []string
	hidden := command
	hidden.Workspace.HiddenPaths = []string{"/secret"}
	for _, c := range []tools.CheckCommand{command, hidden} {
		if _, _, err := open(true, func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			flags = append(flags, strings.Join(slices.DeleteFunc(slices.Clone(spec.Env), func(kv string) bool { return !strings.HasPrefix(kv, "GOFLAGS=") }), " "))
			return procgroup.Result{}, nil
		}).RunCheck(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(flags[0], "-buildvcs") || !strings.HasSuffix(flags[1], "-buildvcs=false") {
		t.Errorf("GOFLAGS without and with hidden files: %q", flags)
	}

	command.Timeout = time.Millisecond
	code, out, err = open(true, func(ctx context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
		<-ctx.Done()
		return procgroup.Result{}, ctx.Err()
	}).RunCheck(t.Context(), command)
	if code == 0 || err != nil || !strings.Contains(out, "stopped after 1ms") {
		t.Errorf("a command that hangs: %d, %q, %v", code, out, err)
	}

	// One that the user has not seen needs the permission a command of an agent
	// needs, and nobody is there to give it.
	ran := false
	reg := open(true, func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
		ran = true
		return procgroup.Result{}, nil
	})
	command.Timeout = time.Minute
	for _, tc := range []struct {
		command string
		bounds  agent.Bounds
		mode    agent.Mode
		err     string
	}{
		{"ls", agent.Bounds{}, agent.ModeAuto, ""},
		{"make check", agent.Bounds{}, agent.ModeAcceptEdits, "requires interactive approval"},
		{"curl https://example.com", agent.Bounds{NoNetwork: true}, agent.ModeAuto, agent.OutOfBounds},
	} {
		if err := env.authorizer.SetMode(tc.mode); err != nil {
			t.Fatal(err)
		}
		ran, command.Command = false, tc.command
		command.Asker = &tools.AgentContext{Name: "checks", IsSubagent: true, Authorizer: env.authorizer.NarrowChild(false, nil).WithBounds(tc.bounds)}
		_, _, err := reg.RunCheck(t.Context(), command)
		if ran != (tc.err == "") || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s in %s: ran %v, %v", tc.command, tc.mode, ran, err)
		}
	}
}
