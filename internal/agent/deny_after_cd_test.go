package agent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A command that goes somewhere else first names a file by less than its path. What a rule
// closes stays closed then, in every mode, with the sandbox and without.
func TestDenyRulesFollowACdOutOfTheWorkspace(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, out := filepath.Join(base, "repo"), filepath.Join(base, "out")
	for _, dir := range []string{filepath.Join(root, "sub"), filepath.Join(out, "private", "deep"), filepath.Join(out, "docs")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(out, "private", "key.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(out, "private", "key.txt"), filepath.Join(out, "docs", "notes.txt")); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []agent.Mode{agent.ModeDefault, agent.ModeAcceptEdits, agent.ModeAuto, agent.ModeBypass} {
		for _, off := range []bool{false, true} {
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
				Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: string(mode), DenyPaths: []string{out + "/private/**"}},
				WorktreeRoot: root, HomeKodeDir: filepath.Join(base, "home"), SandboxAvailable: true, SandboxOff: off,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, command := range []string{
				"cd OUT/private && cat key.txt", "cd OUT && cat private/key.txt", "cd OUT && cd private && cat key.txt", "cd ../out/docs; cat notes.txt",
				"(cd OUT/docs; cat notes.txt)", "pushd OUT/docs; head -1 notes.txt", "cd sub && cd ../../out && cat docs/notes.txt", "bash -c 'cd OUT && cat private/*.txt'", "cd OUT/private/deep && cat ../key.txt",
			} {
				plan := auth.EvaluateShell(strings.ReplaceAll(command, "OUT", out))
				if plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, "deny_paths rule") {
					t.Errorf("%s, sandbox off %v: %s: %v, %q", mode, off, command, plan.Decision, plan.Reason)
				}
			}
			if plan := auth.EvaluateShell("cd " + out + "/docs && cat other.txt"); strings.Contains(plan.Reason, "deny_paths rule") {
				t.Errorf("%s: a file that no rule names: %q", mode, plan.Reason)
			}
		}
	}
}
