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
	if err := os.Mkdir(filepath.Join(root, "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join(out, "private", "key.txt"), filepath.Join(root, "private", "own.txt")} {
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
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
				"env -C OUT cat private/key.txt", "f() { cat private/key.txt; }; cd OUT; f", "(cd OUT/docs; cat notes.txt)", "pushd OUT/docs; head -1 notes.txt", "cd sub && cd ../../out && cat docs/notes.txt", "bash -c 'cd OUT && cat private/*.txt'", "cd OUT/private/deep && cat ../key.txt",
			} {
				plan := auth.EvaluateShell(strings.ReplaceAll(command, "OUT", out))
				if plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, "deny_paths rule") {
					t.Errorf("%s, sandbox off %v: %s: %v, %q", mode, off, command, plan.Decision, plan.Reason)
				}
			}
			// What is there by the same name in the project is another file.
			for _, command := range []string{"cd OUT/docs && cat other.txt", "(cd OUT && ls); cat private/own.txt", "cat private/own.txt; cd OUT && ls", "cd OUT && ls; cd ROOT && cat private/own.txt", "cd OUT && ls; cd ROOT/sub && cat ../private/own.txt"} {
				if plan := auth.EvaluateShell(strings.NewReplacer("OUT", out, "ROOT", root).Replace(command)); strings.Contains(plan.Reason, "deny_paths rule") {
					t.Errorf("%s: %s names a file that no rule names: %q", mode, command, plan.Reason)
				}
			}
		}
	}
}

// "cd" alone goes home, and a variable may lead there. A move of the directory above gives a
// closed file another name. In bypass mode nothing else is in the way of that.
func TestDenyRulesInTheHomeOfTheUser(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, home := filepath.Join(base, "repo"), filepath.Join(base, "home")
	t.Setenv("HOME", home)
	for _, dir := range []string{filepath.Join(home, "private"), filepath.Join(root, "conf", "prod")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: string(agent.ModeBypass), DenyPaths: []string{"~/private/**", "conf/prod/**", "secrets/**"}},
		WorktreeRoot: root, HomeKodeDir: filepath.Join(home, "kode"), SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for command, want := range map[string]agent.Decision{
		"cd; cat private/key.txt": agent.DecisionDeny, "cd $HOME && cat private/key.txt": agent.DecisionDeny, `cd "$HOME"; cat private/key.txt`: agent.DecisionDeny, "D=~; cd $D && cat private/key.txt": agent.DecisionDeny,
		"cat /proc/self/cwd/secrets/api.txt": agent.DecisionDeny, "H=~; cat $H/private/key.txt": agent.DecisionAsk, "tar -C ~ -cf - private": agent.DecisionAsk,
		"mv conf open": agent.DecisionAsk, "git mv conf open": agent.DecisionAsk, "cd conf && mv ../conf ../open": agent.DecisionAsk, "mv conf/dev.txt conf/test.txt": agent.DecisionAllow, "mv other open": agent.DecisionAllow, "cd && ls": agent.DecisionAllow,
	} {
		if plan := auth.EvaluateShell(command); plan.Decision != want {
			t.Errorf("%s: %v, %q, want %v", command, plan.Decision, plan.Reason, want)
		}
	}
}
