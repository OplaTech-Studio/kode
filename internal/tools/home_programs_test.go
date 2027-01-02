package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// programHome is secretHome with files that run by themselves.
func programHome(t *testing.T, mode, root string, mut func(*tools.CoreOptions)) (*testSuiteEnv, *tools.Registry) {
	t.Helper()
	env, reg, _ := secretHome(t, mode, root, mut)
	for _, name := range []string{".zshrc", ".gitconfig", ".config/fish/config.fish", ".agents/skills/x/SKILL.md", "notes/.zshrc"} {
		writeWorktreeFile(t, env.ws.UserHomeDir, name, "alias a=b\n")
	}
	return env, reg
}

// Who starts kode in the home directory is asked before it changes a file that their shell or
// git runs by itself, outside of the sandbox, and not before it reads one.
func TestInTheHomeEachChangeOfWhatRunsByItselfAsks(t *testing.T) {
	for _, mode := range []string{"default", "acceptEdits", "auto"} {
		var asked []ui.EditPrompt
		env, reg := programHome(t, mode, "", editsAsked(&asked, sayNo))
		if out := execToolOK(t, reg, "read_file", map[string]any{"path": ".zshrc"}); !strings.Contains(out.Content, "alias a=b") {
			t.Errorf("%s: %q", mode, out.Content)
		}
		if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "alias", "path": ".config"}); !strings.Contains(out.Content, "config.fish") {
			t.Errorf("%s: %q", mode, out.Content)
		}
		before := treeOf(t, env.ws.WorktreeRoot)
		try := func(want int) {
			t.Helper()
			for _, call := range []struct {
				tool string
				args map[string]any
			}{
				{"write_file", map[string]any{"path": ".bashrc", "content": "x"}},
				{"write_file", map[string]any{"path": "~/.config/systemd/user/x.service", "content": "x"}},
				{"write_file", map[string]any{"path": "Library/LaunchAgents/x.plist", "content": "x"}},
				{"write_file", map[string]any{"path": ".agents/skills/y/SKILL.md", "content": "x"}},
				{"edit_file", map[string]any{"path": ".zshrc", "old_text": "a=b", "new_text": "a=c"}},
				{"delete_file", map[string]any{"path": ".gitconfig"}},
				{"move_file", map[string]any{"path": "notes/a.md", "new_path": ".profile"}},
				{"move_file", map[string]any{"path": ".config/fish/config.fish", "new_path": "notes/f"}},
			} {
				asked = nil
				out, err := reg.Execute(t.Context(), call.tool, mustJSON(t, call.args))
				if err != nil || !out.IsError || len(asked) != want || want == 1 && !strings.Contains(asked[0].Secret, "by itself") {
					t.Errorf("%s: %s %v asks %+v: %q, %v", mode, call.tool, call.args, asked, out.Content, err)
				}
			}
		}
		if mode == "auto" {
			try(0)
			env.authorizer.UserSaid("change .bashrc, .zshrc, .profile, .gitconfig, .config, .agents and library")
		}
		try(1)
		for name, was := range before {
			if now := treeOf(t, env.ws.WorktreeRoot)[name]; now != was {
				t.Errorf("%s: after every no %s has %q", mode, name, now)
			}
		}
	}
}

// A project that is not the home has such files of its own, which run nowhere by themselves.
func TestAProjectChangesItsOwnDotfilesAsBefore(t *testing.T) {
	var asked []ui.EditPrompt
	_, reg := programHome(t, "acceptEdits", "notes", editsAsked(&asked, sayNo))
	for _, path := range []string{".bashrc", ".config/fish/a", "Library/LaunchAgents/x"} {
		execToolOK(t, reg, "write_file", map[string]any{"path": path, "content": "x"})
	}
	if len(asked) != 0 {
		t.Errorf("%+v", asked)
	}
}

// The sandbox keeps a command from them that nobody has agreed to, whatever it runs. After a yes
// it changes what the yes was about.
func TestACommandChangesWhatRunsByItselfOnlyAfterAYes(t *testing.T) {
	var policy *sandbox.Policy
	env, reg := programHome(t, "default", "", func(o *tools.CoreOptions) {
		o.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
		o.Runner = func(_ context.Context, _ procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			policy = p
			return procgroup.Result{ExitCode: 1, Stderr: []byte("zsh: permission denied: .zshrc")}, nil
		}
		o.Approver = &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
	})
	kept := func(command string) (names []string, said string) {
		t.Helper()
		out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command}))
		if err != nil || policy == nil {
			t.Fatalf("%q: %v, %q", command, err, out.Content)
		}
		for _, p := range policy.NoWritePaths {
			names = append(names, filepath.Base(p))
		}
		return names, out.Content
	}
	if names, said := kept("ls notes"); !slices.Contains(names, ".zshrc") || !slices.Contains(names, "fish") || !strings.Contains(said, "find it read-only") {
		t.Errorf("unasked: kept %q, %q", names, said)
	}
	if names, _ := kept("echo x >> .zshrc"); slices.Contains(names, ".zshrc") || !slices.Contains(names, ".bashrc") {
		t.Errorf("after the yes of a person: kept %q", names)
	}
	if names, _ := kept("cp .bashrc notes/b && echo https://app.login.example >> .zshrc"); slices.Contains(names, ".zshrc") || !slices.Contains(names, ".bashrc") || !slices.Contains(names, ".login") {
		t.Errorf("a command that has the names of others in it: kept %q", names)
	}
	if names, _ := kept("cd .config && echo x >> fish/config.fish"); slices.Contains(names, "fish") || !slices.Contains(names, ".zshrc") {
		t.Errorf("after a yes to a file by its way from elsewhere: kept %q", names)
	}
	if names, _ := kept("python3 notes/x.py"); !slices.Contains(names, ".zshrc") {
		t.Errorf("after a yes to a script that says nothing of it: kept %q", names)
	}
	if err := env.authorizer.SetMode("auto"); err != nil {
		t.Fatal(err)
	}
	env.authorizer.UserSaid("put it into .zshrc")
	if names, _ := kept("python3 x.py"); !slices.Contains(names, ".zshrc") {
		t.Errorf("a script that says nothing of it: kept %q", names)
	}
	if names, _ := kept("echo x >> .zshrc"); slices.Contains(names, ".zshrc") || !slices.Contains(names, ".bashrc") {
		t.Errorf("after the yes of the second model: kept %q", names)
	}
}

// On Linux no command creates a file directly in the home, whatever the system allows elsewhere. What
// a command names is made for it, as in any closed root, but no start file, and it is told why.
func TestTheRootOfAHomeIsClosedOnLinux(t *testing.T) {
	made := map[string]bool{}
	_, reg := programHome(t, "default", "", func(o *tools.CoreOptions) {
		o.SandboxStatus = sandbox.Status{Available: true, Backend: "landlock"}
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			for _, name := range []string{"work", ".zprofile"} {
				_, err := os.Lstat(filepath.Join(spec.Dir, name))
				made[name] = err == nil
			}
			return procgroup.Result{ExitCode: 1, Stderr: []byte("touch: cannot touch 'new.txt': Permission denied")}, nil
		}
		o.Approver = &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
	})
	out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "mkdir -p work && touch new.txt"}))
	if err != nil || !made["work"] || !strings.Contains(out.Content, "directly in the root of the project") {
		t.Errorf("made %v, %q, %v", made, out.Content, err)
	}
	if out, err = reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "echo x > .zprofile"})); err != nil || made[".zprofile"] {
		t.Errorf("made %v, %q, %v", made, out.Content, err)
	}
}
