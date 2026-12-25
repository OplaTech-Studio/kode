package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestRunUserCommandRunsLikeTheUsersShell(t *testing.T) {
	// Not parallel: it sets process environment variables.
	t.Setenv("KODE_API_KEY", "sk-secret-123")
	t.Setenv("KODE_REMOTE_API_KEY", "remote-secret")
	t.Setenv("MY_PROVIDER_KEY", "provider-secret")
	t.Setenv("FROM_KODE_DOTENV", "dotenv-secret")
	t.Setenv("OPENAI_API_KEY", "sk-secret-123") // the same key under another name
	t.Setenv("GH_TOKEN", "ghp-user")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv("AWS_PROFILE", "dev")
	t.Setenv("KODE_TEST_PLAIN", "visible")
	env := setupTestSuiteEnv(t, "default")
	cfg := env.cfg
	cfg.Providers["other"] = config.ProviderConfig{APIKeyEnv: "MY_PROVIDER_KEY"}
	cfg.DotEnvKeys = []string{"FROM_KODE_DOTENV"}

	var specs []procgroup.Spec
	var policies []*sandbox.Policy
	prompts := 0
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Approver: &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
			prompts++
			return ui.ApprovalResult{}, nil
		}},
		Runner: func(_ context.Context, spec procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			specs, policies = append(specs, spec), append(policies, p)
			if strings.Contains(spec.Args[1], "false") {
				return procgroup.Result{Stderr: []byte("boom\n"), ExitCode: 2}, nil
			}
			return procgroup.Result{Stdout: []byte("main.go\n")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	ctx := context.Background()

	// "rm -rf /" is a deny rule for the model; the user typed this one.
	for _, cmd := range []string{"ls", "open .", "rm -rf / --help"} {
		if _, err := reg.RunUserCommand(ctx, cmd); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
	if prompts != 0 || len(specs) != 3 {
		t.Fatalf("bash mode must run every typed command without asking: prompts=%d runs=%d", prompts, len(specs))
	}
	for i, p := range policies {
		if p != nil {
			t.Fatalf("command %q was wrapped in the OS sandbox: %+v", specs[i].Args[1], p)
		}
	}
	spec := specs[0]
	if spec.Path != procgroup.DefaultShell().Name || !slices.Equal(spec.Args, []string{"-c", "ls"}) || spec.Dir != env.ws.WorktreeRoot {
		t.Fatalf("spec = %+v, want zsh -c in the worktree %s", spec, env.ws.WorktreeRoot)
	}
	joined := "\n" + strings.Join(spec.Env, "\n") + "\n"
	for _, secret := range []string{"KODE_API_KEY=", "KODE_REMOTE_API_KEY=", "MY_PROVIDER_KEY=", "FROM_KODE_DOTENV=", "OPENAI_API_KEY="} {
		if strings.Contains(joined, "\n"+secret) {
			t.Errorf("kode's own key %s reached the user's command", secret)
		}
	}
	for _, kept := range []string{"GH_TOKEN=ghp-user", "SSH_AUTH_SOCK=/tmp/agent.sock", "AWS_PROFILE=dev", "KODE_TEST_PLAIN=visible", "PATH="} {
		if !strings.Contains(joined, "\n"+kept) {
			t.Errorf("the user's %s is missing from the command's environment", kept)
		}
	}

	res, err := reg.RunUserCommand(ctx, "false")
	if err != nil || res.ExitCode != 2 || res.Stderr != "boom" || res.Stdout != "" {
		t.Fatalf("failing command = %+v, %v", res, err)
	}
}

func TestRunUserCommandReturnsWhatItPrintedWhenInterrupted(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	started := make(chan struct{})
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Runner: func(ctx context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			close(started)
			<-ctx.Done()
			return procgroup.Result{Stdout: []byte("partial\n"), ExitCode: -1}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	res, err := reg.RunUserCommand(ctx, "sleep 60")
	if !errors.Is(err, context.Canceled) || res.Stdout != "partial" {
		t.Fatalf("interrupted run = %+v, %v; want context.Canceled and the partial output", res, err)
	}
}

// The policy judges the model's command as written, so the shell that runs it
// must not rewrite words: no startup files and no "=cmd" expansion.
func TestBashRunsModelCommandsWithoutStartupFilesOrEqualsExpansion(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	var got []string
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			got = spec.Args
			return procgroup.Result{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	ctx := tools.WithAgentContext(context.Background(), tools.AgentContext{Name: "main", Authorizer: env.authorizer, ReadTracker: env.tracker})
	if _, err := reg.Execute(ctx, "bash", json.RawMessage(`{"command":"ls | head"}`)); err != nil {
		t.Fatal(err)
	}
	want := []string{"-f", "-o", "NO_EQUALS", "-o", "NO_NOMATCH", "-c", "ls | head"}
	if procgroup.DefaultShell().Name == "bash" {
		want = []string{"--noprofile", "--norc", "-p", "-c", "ls | head"}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("args of the shell = %q, want %q", got, want)
	}
}

func TestFailedCommandsThatSignInSayWhy(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	exit, says := 1, "denied"
	opts := tools.CoreOptions{
		Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.authorizer, ReadTracker: env.tracker,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Approver: &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
			return ui.ApprovalResult{Approved: true}, nil
		}},
		Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stderr: []byte(says + "\n"), ExitCode: exit}, nil
		},
	}
	reg, err := tools.NewCoreRegistry(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	noted := func(command string) bool {
		out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command}))
		if err != nil || !strings.Contains(out.Content, says) {
			t.Fatalf("%s = %+v, %v", command, out, err)
		}
		return strings.Contains(out.Content, `on a line that starts with "!"`)
	}
	for command, want := range map[string]bool{
		"git push -u origin main": true, "gh pr view 47": true, "git -C sub fetch": true, "cd sub && git pull": true,
		"git \\\n  push": true, "git remote update": true, "git submodule update --init": true, "git remote -v": false, "git submodule status; make update": false,
		"ssh host true": true, "go test ./...": false, "git commit -m 'push it'": false, "git log": false, "./gh-tool x": false,
	} {
		if got := noted(command); got != want {
			t.Errorf("%s: noted = %v, want %v", command, got, want)
		}
	}
	exit = 0
	if noted("git push") {
		t.Error("a push that worked got the note")
	}
	for _, says = range []string{
		"git@github.com: Permission denied (publickey).", "Host key verification failed.", "remote: Invalid username.\nfatal: Authentication failed for 'https://h/r'",
		"fatal: could not read Username for 'https://github.com': Device not configured", "To get started with GitHub CLI, please run:  gh auth login",
	} {
		if !noted("git push 2>&1 | tail -5") {
			t.Errorf("a pipe hides that git said %q", says)
		}
		if noted("cat push.log") {
			t.Errorf("a file that says %q got the note", says)
		}
	}
	exit, opts.SandboxStatus = 1, sandbox.Status{}
	if reg, err = tools.NewCoreRegistry(opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if noted("git push") {
		t.Error("without a sandbox, which hides the sign-ins, there is nothing to explain")
	}
}
