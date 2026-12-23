package agent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A command may work in an added directory as in the worktree, within the same
// limits and rules, and nowhere else.
func TestCommandsInAnAddedDirectory(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"repo/.git", "lib/.git/hooks", "lib/sub", "lib/secrets", "lib-other", "outside", "home/.kode"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"lib/a", "lib/.env", "lib/secrets/key", "lib-other/f", "outside/f", "home/.kode/config.yaml"} {
		if err := os.WriteFile(filepath.Join(base, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for at, target := range map[string]string{
		"lib/out": "../outside", "lib/plain": ".env", "lib/hooks": ".git/hooks", "repo/into": "../lib", "lib/kode": "../home/.kode",
	} {
		if err := os.Symlink(target, filepath.Join(base, at)); err != nil {
			t.Fatal(err)
		}
	}
	const allow, ask, deny = agent.DecisionAllow, agent.DecisionAsk, agent.DecisionDeny
	for _, tc := range []struct {
		cmd               string // LIB stands for the added directory
		auto, acceptEdits agent.Decision
	}{
		{"cat LIB/a", allow, allow},
		{"cat ../lib/a into/a", allow, allow},
		{"cd LIB && cat a sub/../a", allow, allow},
		{"cp README.md LIB/sub/", allow, allow},
		{"mkdir LIB/new", allow, allow},
		{"rm LIB/a", allow, allow},
		{"ls LIB/a*", allow, ask},

		{"cat LIB/../outside/f", ask, ask},
		{"cat LIB-other/f", ask, ask},
		{"cat LIB/out/f", ask, ask},
		{"cd LIB && cat ../outside/f", ask, ask},
		{"cd LIB/.. && cat outside/f", ask, ask},
		{"cat LIB/kode/config.yaml", ask, ask},
		{"cp a LIB/hooks/pre-commit", allow, ask}, // the sandbox stops it
		{"cp a LIB/.git/config", allow, ask},
		{"rm -r LIB", allow, ask},

		{"cat LIB/.env", deny, deny},
		{"cat ../lib/.env", deny, deny},
		{"cat LIB/plain", deny, deny},
		{"cat into/plain", deny, deny},
		{"cat LIB/secrets/key", deny, deny},
		{"cat into/secrets/key", deny, deny},
		{"cd LIB && cat secrets/key", deny, deny},
	} {
		for mode, want := range map[string]agent.Decision{"auto": tc.auto, "acceptEdits": tc.acceptEdits} {
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
				Shell: "zsh", WorktreeRoot: filepath.Join(base, "repo"), AddedDirs: []string{filepath.Join(base, "lib")},
				HomeKodeDir: filepath.Join(base, "home", ".kode"), SandboxAvailable: true,
				Config: config.PermissionsConfig{DefaultMode: mode, DenyPaths: []string{".env", "secrets/**"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			cmd := strings.ReplaceAll(tc.cmd, "LIB", filepath.Join(base, "lib"))
			if plan := auth.EvaluateShell(cmd); plan.Decision != want {
				t.Errorf("%s: %s\n got %v (%s), want %v", mode, tc.cmd, plan.Decision, plan.Reason, want)
			}
		}
	}
}
