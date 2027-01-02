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
	for _, name := range []string{".ssh/config", ".config/gh/hosts.yml", ".config/app.yml", "notes/a.md", "notes/.netrc", "notes/home/.config/gh/x", ".git/HEAD"} {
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
				"rm .ssh/config", "echo x > .ssh/config", "echo x >> .ssh/authorized_keys", "touch .ssh/authorized_keys", "cp notes/a.md .ssh", "mv notes/a.md .ssh/",
				// Nothing is there yet.
				"touch .npmrc", "touch ~/.NetRC", "mkdir .gnupg", "mkdir -p .config/op/x", "cp notes/a.md .netrc", "mv notes/a.md " + home + "/.netrc", "echo x > .npmrc",
				"cd notes && mv a.md ../.netrc",
				// They name no key.
				"mv notes/.netrc .", "cp notes/.netrc ~", "mv notes/.net* .", "cd notes && mv .netrc ..", "mv notes/home/.config .", "mv .config c", "mv .conf* c", "rm -r .config", "timeout 5 mv .config c",
			}
			if off { // else the sandbox hides them
				asks = append(asks, "grep -r x .", "grep -r x", "grep -rl x ~", "cp -r .config c", "git grep --untracked x", "git grep --untr -e x -- .",
					// These patterns are names of files, and the whole home is searched.
					"grep -r notes", "grep -r -e notes -e x", "rg -uuu notes", "rg -uuu -e notes -e x", "git grep --untracked notes", "git grep --untracked -e notes -e x", "git grep --untracked x :/",
					// kode does not try to know what such options do to the words behind them.
					"grep -r -v --exclude -e .bashrc", "grep -r -v --exclude-dir -e notes", "rg -uuu -v -g!e notes x", "rg -uuu -v -re notes", "rg -uuu -v -Tperl notes",
					"rg --replace -e notes", "grep -R x notes", "grep -r -- x notes", "rg x")
			}
			for _, cmd := range asks {
				if plan := auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
					t.Errorf("%s, sandbox off %v: %q runs unasked", mode, off, cmd)
				}
			}
			runs := []string{"cat notes/a.md", "cat .config/app.yml", "ls", "ls .config", "grep x notes/a.md", "grep -r a.md notes", "git grep x", "git grep --untracked x notes", "git diff --unified=1"}
			if mode == "acceptEdits" {
				runs = append(runs, "mkdir notes/new", "mv notes/a.md notes/b.md", "touch x", "cp notes/a.md .", "mv notes/a.md .config", "rm -r notes", "mkdir .config/new")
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

// A change is judged by where it lies, in the modes that let kode edit alone too.
func TestAChangeOfASecretIsJudgedByItsPlace(t *testing.T) {
	type verdict struct{ ask, refused bool }
	for mode, want := range map[string]verdict{
		"default": {ask: true}, "acceptEdits": {ask: true}, "auto": {refused: true}, "bypassPermissions": {},
	} {
		auth, home := homePolicy(t, mode, false)
		auth.SetSkillDirs(func() []string { return []string{filepath.Join(home, ".claude", "skills", "x")} })
		for name, want := range map[string]verdict{
			".ssh/config": want, home + "/.ssh/new": want, "notes/link": want, ".npmrc": want, ".gnupg/a/b": want, ".claude/skills/x/a.md": want,
			"notes/a.md": {}, ".config/app.yml": {}, ".config/new": {}, ".bashrc": want, ".config/fish/a": want, ".npmrc2": {},
		} {
			why, refusal := auth.CheckHomeEdit(name)
			if got := (verdict{why != "", refusal != ""}); got != want {
				t.Errorf("%s: %s = %+v (%s), want %+v", mode, name, got, refusal, want)
			}
		}
		auth.UserSaid("add my key to ~/.ssh")
		if why, refusal := auth.CheckHomeEdit(".ssh/new"); (why != "") != (mode != "bypassPermissions") || refusal != "" {
			t.Errorf("%s, named: %q, %q", mode, why, refusal)
		}
	}
	var none *agent.Authorizer
	if why, refusal := none.CheckHomeEdit(".ssh/config"); why != "" || refusal != "" {
		t.Errorf("%q, %q", why, refusal)
	}
}
