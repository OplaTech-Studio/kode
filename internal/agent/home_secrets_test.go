package agent_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// homePolicy is the policy of a session in a home, which the test has as HOME, with keys.
func homePolicy(t *testing.T, mode string, sandboxOff bool) (auth *agent.Authorizer, home string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, name := range []string{".ssh/config", ".config/gh/hosts.yml", ".config/app.yml", "notes/a.md"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../.ssh/config", filepath.Join(home, "notes", "link")); err != nil {
		t.Fatal(err)
	}
	auth, err = agent.NewAuthorizer(agent.AuthorizerOptions{
		Config: config.PermissionsConfig{DefaultMode: mode}, WorktreeRoot: home, HomeKodeDir: filepath.Join(home, ".kode"),
		SandboxAvailable: true, SandboxOff: sandboxOff, Shell: "zsh",
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth, home
}

// A command in the home directory that reads a key is asked about as in any other project,
// where the key is outside. It matters most to who has turned the sandbox off.
func TestCommandsInTheHomeAskForItsSecrets(t *testing.T) {
	for _, mode := range []string{"default", "acceptEdits", "auto"} {
		for _, off := range []bool{false, true} {
			auth, home := homePolicy(t, mode, off)
			asks := []string{
				"cat .ssh/config", "cat ~/.ssh/config", "cat " + home + "/.ssh/config", "cat notes/../.ssh/config", "cat notes/link", "cat .s*/config",
				"cd .ssh && cat config", "ls .ssh", "head -1 .config/gh/hosts.yml", "cat < .ssh/config", "cp .ssh/config notes/c", "mv .ssh/config notes/c",
				"rm .ssh/config", "echo x > .ssh/config",
			}
			if off { // else the sandbox hides them
				asks = append(asks, "grep -r x .", "grep -r x", "grep -rl x ~", "mv .config c", "mv .conf* c", "cp -r .config c")
			}
			for _, cmd := range asks {
				if plan := auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
					t.Errorf("%s, sandbox off %v: %q runs unasked", mode, off, cmd)
				}
			}
			runs := []string{"cat notes/a.md", "cat .config/app.yml", "ls", "ls .config", "grep x notes/a.md", "grep -r a.md notes"}
			if mode == "acceptEdits" {
				runs = append(runs, "mkdir notes/new", "mv notes/a.md notes/b.md", "touch x")
			}
			for _, cmd := range runs {
				if plan := auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow {
					t.Errorf("%s, sandbox off %v: %q = %v (%s)", mode, off, cmd, plan.Decision, plan.Reason)
				}
			}
		}
	}
}

// What opens a file without asking anybody, such as an upload by the browser, is refused.
func TestNobodyIsAskedSoASecretIsRefused(t *testing.T) {
	auth, home := homePolicy(t, "auto", false)
	for name, want := range map[string]agent.Decision{
		".ssh/config": agent.DecisionDeny, "notes/link": agent.DecisionDeny, "notes/../.ssh/new": agent.DecisionDeny,
		"notes/a.md": agent.DecisionAllow, ".config/app.yml": agent.DecisionAllow,
	} {
		if got, why := auth.CheckReadThroughLinks(home, name); got != want {
			t.Errorf("%s = %v (%s), want %v", name, got, why, want)
		}
	}
}
