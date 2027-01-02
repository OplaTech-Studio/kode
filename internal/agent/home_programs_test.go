package agent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

// programPolicy is homePolicy with files that run by themselves.
func programPolicy(t *testing.T, mode string, sandboxOff bool) *agent.Authorizer {
	t.Helper()
	auth, home := homePolicy(t, mode, sandboxOff)
	for _, name := range []string{".zshrc", "notes/.zshrc", ".config/fish/config.fish", ".agents/skills/x/SKILL.md"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return auth
}

// What a shell, a login or git runs by itself is outside of the sandbox with its next start, so
// in the home a command that changes it is asked about, or refused in auto mode, as for a key.
// To read it needs no question.
func TestCommandsInTheHomeAskToChangeWhatRunsByItself(t *testing.T) {
	changes := []string{
		"echo x >> .zshrc", "echo x > ~/.bashrc", "touch .profile", "sed -i s/a/b/ .zshrc", "tee -a .zshrc < notes/a.md",
		"mv .zshrc notes/", "rm .zshrc", "cp notes/a.md .zprofile", "cp notes/.zshrc .", "mv notes/.zs* .", "ln -sf notes/a.md .zlogin",
		"mkdir -p .config/systemd/user", "mkdir .config/autostart", "cd .config/fish && echo x > config.fish", "timeout 5 cp notes/a.md .gitconfig",
		"mv .config c", "rm -r .agents", "cp notes/a.md .agents/skills/x/SKILL.md", "cp -t .config/fish notes/a.md", "tar xf notes/a.tar .zshrc",
		"tar cf .zshrc notes/a.md", "tar czf .gitconfig notes/a.md",
	}
	reads := []string{"cat .zshrc", "head -1 .zshrc", "grep x .zshrc", "ls .agents/skills", "cd .config/fish && cat config.fish"}
	for _, mode := range []string{"default", "acceptEdits", "auto"} {
		for _, off := range []bool{false, true} {
			auth := programPolicy(t, mode, off)
			for _, cmd := range changes {
				if plan := auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
					t.Errorf("%s, sandbox off %v: %q runs unasked", mode, off, cmd)
				}
			}
			free := reads
			switch {
			case mode == "acceptEdits":
				free = append(free[:len(free):len(free)], "cp .zshrc notes/b", "cp .zshrc notes/a.md notes/home", "touch .zshrc.bak")
			case mode == "auto" && !off:
				free = append(free[:len(free):len(free)], "head -1 ~/.zshrc", "cp ~/.zshrc notes/b", "cp -r .config/fish notes/", "tar czf notes/b.tgz .zshrc .config/fish", "wc -l .zshrc")
			}
			for _, cmd := range free {
				if plan := auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow {
					t.Errorf("%s, sandbox off %v: %q = %v (%s)", mode, off, cmd, plan.Decision, plan.Reason)
				}
			}
		}
	}
}

// What the user has named goes to the second model in auto mode, and nothing beside it.
func TestAutoModeChangesWhatRunsByItselfOnlyWhenNamed(t *testing.T) {
	auth := programPolicy(t, "auto", false)
	auth.UserSaid("put the alias into .zshrc please")
	if plan := auth.EvaluateShell("echo x >> .zshrc"); plan.Decision != agent.DecisionAsk || !strings.Contains(plan.Reason, "runs by itself") {
		t.Errorf("%+v", plan)
	}
	if plan := auth.EvaluateShell("echo x >> .bashrc"); plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, "runs by itself") {
		t.Errorf("%+v", plan)
	}
}
