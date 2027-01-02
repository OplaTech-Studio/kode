package agent_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// All worktrees of a repository have one stash. Who looked there whether a test failed before
// its change, and had none, took out what the user had put away.
func TestNobodyInAWorktreeOfItsOwnUsesTheStash(t *testing.T) {
	for _, mode := range []agent.Mode{agent.ModeDefault, agent.ModeAuto, agent.ModeBypass} {
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{WorktreeRoot: t.TempDir(), HomeKodeDir: t.TempDir(), SandboxOff: true, Config: config.PermissionsConfig{DefaultMode: string(mode)}})
		if err != nil {
			t.Fatal(err)
		}
		own := auth.NarrowChild(false, nil).WithWorktreeRoot(t.TempDir())
		for command, refused := range map[string]bool{
			"git stash; go test ./...; git stash pop": true,
			"git stash":                         true,
			"git -C . stash push -m x":          true,
			"timeout 5 git stash pop":           true,
			"cd sub && git stash apply":         true,
			"bash -c 'git stash && make'":       true,
			"out=$(git stash drop)":             true,
			"git --no-pager stash clear":        true,
			"git stash list":                    false,
			"git stash show -p":                 false,
			"git log --grep stash":              false,
			"git commit -m 'stash pop'":         false,
			"echo git stash":                    false,
			"grep -r stash .":                   false,
			"git diff > \"$TMPDIR/mine.patch\"": false,
		} {
			plan := own.EvaluateShell(command)
			if got := plan.Decision == agent.DecisionDeny && strings.Contains(plan.Reason, "one git stash"); got != refused {
				t.Errorf("%s: %q refused %v (%v, %s), want %v", mode, command, got, plan.Decision, plan.Reason, refused)
			}
			if plan := auth.EvaluateShell(command); strings.Contains(plan.Reason, "one git stash") {
				t.Errorf("%s: %q is refused in the checkout of the user", mode, command)
			}
		}
	}
}
