package agent_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// What the approval prompt shows for a decision, including one this version
// does not know.
func TestDecisionStringNamesEachAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		decision agent.Decision
		want     string
	}{
		{agent.DecisionAllow, "allow"},
		{agent.DecisionAsk, "ask"},
		{agent.DecisionDeny, "deny"},
		{agent.Decision(9), "unknown"},
	} {
		if got := tc.decision.String(); got != tc.want {
			t.Errorf("Decision(%d).String() = %q, want %q", tc.decision, got, tc.want)
		}
	}
}

// Starting a session refuses what it cannot honour, and a session grant given
// apart from the config still counts.
func TestNewAuthorizerAcceptsAndRefusesWhatItIsGiven(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "repo")

	t.Run("every mode has its name", func(t *testing.T) {
		for mode, want := range map[string]agent.Mode{
			"":            agent.ModeDefault,
			"default":     agent.ModeDefault,
			"acceptEdits": agent.ModeAcceptEdits,
			"auto":        agent.ModeAuto,
			"plan":        agent.ModePlan,
		} {
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
				Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: mode}, WorktreeRoot: worktree,
			})
			if err != nil {
				t.Fatalf("NewAuthorizer(default_mode=%q): %v", mode, err)
			}
			if got := auth.Mode(); got != want {
				t.Errorf("Mode() = %q, want %q", got, want)
			}
		}
		if _, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "yolo"}, WorktreeRoot: worktree,
		}); err == nil || !strings.Contains(err.Error(), `invalid permission mode "yolo"`) {
			t.Errorf("NewAuthorizer(default_mode=yolo) = %v, want it refused by name", err)
		}
	})

	t.Run("a permissions file that does not load stops the session", func(t *testing.T) {
		permFile := filepath.Join(base, "projects", "p", "permissions.yaml")
		if err := os.MkdirAll(filepath.Dir(permFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(permFile, []byte("allow_commands: [oops\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "default"},
			WorktreeRoot: worktree, PermissionsFilePath: permFile,
		}); err == nil || !strings.Contains(err.Error(), permFile) {
			t.Errorf("NewAuthorizer with a broken permissions.yaml = %v, want an error naming the file", err)
		}
	})

	t.Run("a session grant the config does not carry still counts", func(t *testing.T) {
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "default", AllowCommands: []string{"go test"}},
			WorktreeRoot: worktree, SandboxAvailable: true, SessionAllow: []string{"make build"},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"global/allow/go test", "session/allow/make build"}
		if got := ruleStrings(auth.Rules()); !slices.Equal(got, want) {
			t.Errorf("Rules() = %q, want %q", got, want)
		}
		if plan := auth.EvaluateShell("make build ./..."); plan.Decision != agent.DecisionAllow {
			t.Errorf("make build = %v (%s), want allow by the session grant", plan.Decision, plan.Reason)
		}
	})
}

// A machine that cannot name the home directory still runs: "~" then lands at
// the filesystem root, outside the worktree, so nothing is read unasked and a
// rule written with "~" covers nothing.
func TestAnAuthorizerWithoutAHomeKeepsTildeOutsideTheWorktree(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "repo")
	home := filepath.Join(base, "home")
	credentials := filepath.Join(home, ".aws", "credentials")
	for _, dir := range []string{worktree, filepath.Dir(credentials)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(credentials, []byte("[default]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newAuth := func() *agent.Authorizer {
		t.Helper()
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{"~/.aws"}},
			WorktreeRoot: worktree, SandboxAvailable: true,
		})
		if err != nil {
			t.Fatalf("NewAuthorizer: %v", err)
		}
		return auth
	}

	t.Setenv("HOME", home)
	withHome := newAuth()
	if dec, reason := withHome.CheckRead(credentials); dec != agent.DecisionDeny || !strings.Contains(reason, "~/.aws") {
		t.Errorf(`CheckRead(credentials) with a home = %v (%s), want deny by the "~/.aws" rule`, dec, reason)
	}

	t.Setenv("HOME", "")
	withoutHome := newAuth()
	if dec, reason := withoutHome.CheckRead(credentials); dec != agent.DecisionAllow {
		t.Errorf(`CheckRead(credentials) without a home = %v (%s), want allow: "~/.aws" names nothing then`, dec, reason)
	}
	plan := withoutHome.EvaluateShell("cat ~/x")
	if plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, "outside the workspace") {
		t.Errorf("cat ~/x without a home = %v (%s), want it refused as outside the workspace", plan.Decision, plan.Reason)
	}
}

// A session with no authorizer at all asks a person rather than allowing
// anything, and answers as safely where only a thin wrapper reaches it.
func TestANilAuthorizerRefusesWhatNeedsARule(t *testing.T) {
	t.Parallel()
	var auth *agent.Authorizer
	if auth.Unattended() {
		t.Error("a nil authorizer reported an unattended session")
	}
	if got := auth.MCPTools(); got != nil {
		t.Errorf("MCPTools() = %v, want none", got)
	}
	if auth.CanPersistMCPTool() {
		t.Error("a nil authorizer may not record an MCP tool grant")
	}
	if dec, reason := auth.EvaluateMCPTool("mcp__git__status", "mcp__git__status"); dec != agent.DecisionDeny || reason != "permission authorizer is not configured" {
		t.Errorf("EvaluateMCPTool = %v (%s), want deny for want of a configuration", dec, reason)
	}
	for name, err := range map[string]error{
		"PersistMCPTool": auth.PersistMCPTool("mcp__git__status"),
		"EditMCPTool":    auth.EditMCPTool(config.SourceProject, "", config.RuleAllow, "mcp__git__status"),
	} {
		if !errors.Is(err, agent.ErrSubagentCannotWidenPolicy) {
			t.Errorf("%s on a nil authorizer = %v, want %v", name, err, agent.ErrSubagentCannotWidenPolicy)
		}
	}
}

// A "don't ask again" answer records each prefix once, refuses one that would
// allow any command, and is kept in memory alone when there is no file.
func TestPersistedShellPrefixesAreRecordedOnceAndKeptHonest(t *testing.T) {
	t.Parallel()
	auth, worktree, permFile := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "default"}, true)

	// Nothing to record is not a widening, so a read-only sub-agent is not refused.
	if err := auth.PersistShellPrefixes(nil); err != nil {
		t.Errorf("PersistShellPrefixes(nil) = %v, want nil", err)
	}
	if err := auth.NarrowChild(true, nil).PersistShellPrefixes([]string{}); err != nil {
		t.Errorf("PersistShellPrefixes(empty) on a read-only sub-agent = %v, want nil", err)
	}

	// Blank words and a command that would allow any command record nothing.
	if err := auth.PersistShellPrefixes([]string{"  ", "bash", "env"}); err != nil {
		t.Fatalf("PersistShellPrefixes(blank, wrapper) = %v", err)
	}
	if got := auth.Rules(); len(got) != 0 {
		t.Fatalf("rules after recording nothing = %v, want none", got)
	}
	if _, err := os.Stat(permFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("permissions.yaml exists after recording nothing: %v", err)
	}

	// The same prefix written twice, with the spacing of the shell, is one rule.
	if err := auth.PersistShellPrefixes([]string{"cargo  build", "cargo build"}); err != nil {
		t.Fatalf("PersistShellPrefixes(cargo build) = %v", err)
	}
	if plan := auth.EvaluateShell("cargo build ./..."); plan.Decision != agent.DecisionAllow {
		t.Errorf("cargo build = %v (%s), want allow at once", plan.Decision, plan.Reason)
	}
	if err := auth.PersistShellPrefixes([]string{"cargo build"}); err != nil {
		t.Fatalf("PersistShellPrefixes(cargo build) again = %v", err)
	}
	raw, err := os.ReadFile(permFile)
	if err != nil {
		t.Fatalf("read permissions.yaml: %v", err)
	}
	if n := strings.Count(string(raw), "cargo build"); n != 1 {
		t.Errorf("permissions.yaml = %q, want the prefix saved once", raw)
	}

	// Without a file the grant still holds for this session.
	noFile, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "default"},
		WorktreeRoot: worktree, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := noFile.PersistShellPrefixes([]string{"cargo build"}); err != nil {
		t.Fatalf("PersistShellPrefixes with no file = %v", err)
	}
	if plan := noFile.EvaluateShell("cargo build ./..."); plan.Decision != agent.DecisionAllow {
		t.Errorf("cargo build with no file = %v (%s), want allow for this session", plan.Decision, plan.Reason)
	}
}

// A rule that names the workspace root refuses the root itself and nothing
// below it, and a read that follows a link is judged by where the link leads:
// a file outside the worktree is not for a relative rule to name.
func TestReadsOfTheWorkspaceRootAndThroughLinks(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "repo")
	inside := filepath.Join(worktree, "sub")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{inside, outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		filepath.Join(worktree, "README.md"),
		filepath.Join(inside, "secret.txt"),
		filepath.Join(outside, "secret.txt"),
	} {
		if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(worktree, "outlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("sub", "secret.txt"), filepath.Join(worktree, "inlink")); err != nil {
		t.Fatal(err)
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "default", DenyPaths: []string{".", "secret.txt"}},
		WorktreeRoot: worktree, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, root := range []string{".", "./", worktree, worktree + string(filepath.Separator)} {
		dec, reason := auth.CheckRead(root)
		if dec != agent.DecisionDeny || !strings.Contains(reason, `reading "." is blocked by deny_paths rule "."`) {
			t.Errorf("CheckRead(%q) = %v (%s), want the root refused by the rule of its own", root, dec, reason)
		}
	}
	if dec, reason := auth.CheckRead("README.md"); dec != agent.DecisionAllow {
		t.Errorf("CheckRead(README.md) = %v (%s), want allow: the rule names the root alone", dec, reason)
	}

	if dec, reason := auth.CheckReadThroughLinks(worktree, "inlink"); dec != agent.DecisionDeny ||
		!strings.Contains(reason, `reading "sub/secret.txt" is blocked by deny_paths rule "secret.txt"`) {
		t.Errorf("CheckReadThroughLinks(inlink) = %v (%s), want deny where the link leads", dec, reason)
	}
	if dec, reason := auth.CheckReadThroughLinks(worktree, "outlink"); dec != agent.DecisionAllow {
		t.Errorf("CheckReadThroughLinks(outlink) = %v (%s), want allow: the file is outside the worktree", dec, reason)
	}
	if dec, reason := auth.CheckReadThroughLinks(worktree, "gone"); dec != agent.DecisionAllow {
		t.Errorf("CheckReadThroughLinks(gone) = %v (%s), want allow: there is nothing to read", dec, reason)
	}
}
