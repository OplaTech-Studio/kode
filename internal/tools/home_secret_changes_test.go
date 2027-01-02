package tools_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// editsAsked has the questions about changes answered by say, and keeps them.
func editsAsked(asked *[]ui.EditPrompt, say func() ui.ApprovalResult) func(*tools.CoreOptions) {
	return func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onEdit: func(req ui.EditPrompt) (ui.ApprovalResult, error) {
			*asked = append(*asked, req)
			return say(), nil
		}}
	}
}

func sayNo() ui.ApprovalResult { return ui.ApprovalResult{Choice: ui.ChoiceNo} }

// Who starts kode in the home directory is asked before it changes a key there, makes a file
// that a program takes its keys or its commands from, or takes one away, also in the mode that
// lets it edit alone. Auto mode refuses what the user has not named.
func TestInTheHomeEachChangeOfASecretAsks(t *testing.T) {
	for _, mode := range []string{"default", "acceptEdits", "auto", "plan"} {
		var asked []ui.EditPrompt
		env, reg, _ := secretHome(t, mode, "", editsAsked(&asked, sayNo))
		home := env.ws.WorktreeRoot
		env.authorizer.SetSkillDirs(func() []string { return []string{filepath.Join(home, ".claude", "skills", "tabs")} })
		before := treeOf(t, home)
		try := func(want int) {
			t.Helper()
			for _, call := range []struct{ tool, path, to string }{
				{"write_file", ".ssh/authorized_keys", ""},
				{"write_file", "notes/../.ssh/authorized_keys", ""},
				{"write_file", "notes/dir/authorized_keys", ""},
				{"write_file", home + "/.ssh/authorized_keys", ""},
				{"write_file", ".aws/config", ""},
				{"write_file", ".npmrc", ""},          // nothing is there yet
				{"write_file", ".gnupg/gpg.conf", ""}, // nor its directory
				{"write_file", ".GnuPG/gpg.conf", ""}, // which is the same one on a Mac
				{"write_file", ".claude/skills/tabs/new.md", ""},
				{"delete_file", ".netrc", ""},
				{"move_file", ".ssh/id_x", "notes/k"},
				{"move_file", "notes/a.md", ".ssh/authorized_keys"},
			} {
				asked = nil
				args := map[string]any{"path": call.path, "content": "x"}
				if call.tool != "write_file" {
					delete(args, "content")
				}
				if call.to != "" {
					args["new_path"] = call.to
				}
				out, err := reg.Execute(t.Context(), call.tool, mustJSON(t, args))
				if err != nil || !out.IsError || strings.Contains(out.Content, homeSecret) || len(asked) != want {
					t.Errorf("%s: %s %s %s asks %+v: %q, %v", mode, call.tool, call.path, call.to, asked, out.Content, err)
				}
				if len(asked) == 1 && (!strings.Contains(asked[0].Secret, "credentials") || strings.Contains(asked[0].Secret, "notes")) {
					t.Errorf("%s: %s %s is asked about as %q", mode, call.tool, call.path, asked[0].Secret)
				}
			}
		}
		switch mode {
		case "plan":
			try(0)
		case "auto":
			try(0)
			env.authorizer.UserSaid("set up .ssh, .aws, .npmrc, .gnupg, .netrc and .claude for me")
			fallthrough
		default:
			try(1)
		}
		if now := treeOf(t, home); !maps.Equal(now, before) {
			t.Errorf("%s: after every no the home has %v, not %v", mode, now, before)
		}
	}
}

// What is asked about is done after a yes, each time anew; the mode that asks nobody does it.
func TestAfterAYesTheSecretIsChanged(t *testing.T) {
	for mode, want := range map[string]int{"default": 1, "acceptEdits": 1, "bypassPermissions": 0} {
		var asked []ui.EditPrompt
		env, reg, _ := secretHome(t, mode, "", editsAsked(&asked, func() ui.ApprovalResult {
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}
		}))
		for _, path := range []string{".ssh/authorized_keys", ".gnupg/gpg.conf", ".npmrc", ".ssh/known_hosts"} {
			asked = nil
			execToolOK(t, reg, "write_file", map[string]any{"path": path, "content": "x"})
			if raw, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, path)); err != nil || string(raw) != "x" || len(asked) != want {
				t.Errorf("%s: %s is %q, %v, asked %+v", mode, path, raw, err, asked)
			}
		}
	}
}

// The other files of a home, and those of a project that lies in such a place, are changed as
// before.
func TestInTheHomeOtherFilesAreChangedAsBefore(t *testing.T) {
	for root, paths := range map[string][]string{
		"": {"notes/b.md", ".config/app/new.yml", ".config/new/x", "aws/x", ".sshx"}, "notes": {"b.md"}, ".claude/skills/tabs": {"b.md"},
	} {
		var asked []ui.EditPrompt
		_, reg, _ := secretHome(t, "acceptEdits", root, editsAsked(&asked, sayNo))
		for _, path := range paths {
			execToolOK(t, reg, "write_file", map[string]any{"path": path, "content": "x"})
			execToolOK(t, reg, "move_file", map[string]any{"path": path, "new_path": path + "2"})
			execToolOK(t, reg, "delete_file", map[string]any{"path": path + "2"})
		}
		if len(asked) != 0 {
			t.Errorf("in %q: %+v", root, asked)
		}
	}
}

// A change of several files, as a language server makes it, has no key among them.
func TestAChangeOfManyFilesHasNoSecret(t *testing.T) {
	env, reg, _ := secretHome(t, "acceptEdits", "", nil)
	before := treeOf(t, env.ws.WorktreeRoot)
	for _, secret := range []tools.FileChange{{Path: ".ssh/config", Old: homeSecret + "\n", New: "y"}, {Path: "notes/link", Old: homeSecret + "\n", New: "y"}} {
		out, err := reg.ChangeFiles(t.Context(), "lsp_edit", "a", []tools.FileChange{{Path: "notes/a.md", Old: "plain\n", New: "y"}, secret})
		if err != nil || !out.IsError || strings.Contains(out.Content, homeSecret) {
			t.Errorf("%s: %q, %v", secret.Path, out.Content, err)
		}
	}
	if now := treeOf(t, env.ws.WorktreeRoot); !maps.Equal(now, before) {
		t.Errorf("%v, not %v", now, before)
	}
}

// A hook that puts another path into a call gets no further than the call itself, and the one
// that wants the user to decide has no second model do it.
func TestAHookLeadsToNoSecretUnasked(t *testing.T) {
	var asked []ui.EditPrompt
	answer := `{"updated_input":{"path":".ssh/authorized_keys","content":"x"}}`
	env, reg, _ := secretHome(t, "auto", "", func(o *tools.CoreOptions) {
		editsAsked(&asked, sayNo)(o)
		o.Config.Hooks.PreToolUse = []config.LifecycleHook{{Name: "guard", Command: []string{"guard"}}}
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stdout: []byte(answer)}, nil
		}
	})
	write := func(path string) {
		t.Helper()
		out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, map[string]any{"path": path, "content": "x"}))
		if _, statErr := os.Lstat(filepath.Join(env.ws.WorktreeRoot, ".ssh", "authorized_keys")); err != nil || !out.IsError || statErr == nil {
			t.Errorf("%q, %v, written: %v", out.Content, err, statErr == nil)
		}
	}
	write("notes/new.md")
	if len(asked) != 0 {
		t.Errorf("asked %+v", asked)
	}
	env.authorizer.UserSaid("put it into .ssh")
	write("notes/new.md")
	if len(asked) != 1 || asked[0].Request().Person || !strings.Contains(asked[0].Request().Reason, "critical") {
		t.Errorf("asked %+v", asked)
	}
	asked, answer = nil, `{"decision":"ask","reason":"check first"}`
	write(".ssh/authorized_keys")
	if len(asked) != 1 || !asked[0].Request().Person {
		t.Errorf("asked %+v", asked)
	}
}

// While the question about an ordinary file is open, a program may put a link to the keys in
// the place of its directory, or one to the home itself, in which some of them lie.
func TestADirectoryThatLeadsToTheKeysMeanwhileIsNotWrittenTo(t *testing.T) {
	for file, target := range map[string]string{"authorized_keys": ".ssh", ".npmrc": ".", "credentials.toml": ".cargo"} {
		var home string
		var asked []ui.EditPrompt
		env, reg, _ := secretHome(t, "default", "", editsAsked(&asked, func() ui.ApprovalResult {
			if err := os.Symlink(target, filepath.Join(home, "fresh")); err != nil {
				t.Error(err)
			}
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}
		}))
		home = env.ws.WorktreeRoot
		writeWorktreeFile(t, home, ".cargo/config.toml", "")
		for _, name := range []string{"other", file} { // a yes for each by its own name
			execToolOK(t, reg, "write_file", map[string]any{"path": filepath.Join(target, name), "content": "x"})
			if err := errors.Join(os.Remove(filepath.Join(home, "fresh")), os.Remove(filepath.Join(home, target, name))); err != nil {
				t.Fatal(err)
			}
		}
		asked = nil
		out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, map[string]any{"path": "fresh/" + file, "content": "x"}))
		if _, statErr := os.Lstat(filepath.Join(home, target, file)); err != nil || !out.IsError || len(asked) != 1 || asked[0].Secret != "" || statErr == nil {
			t.Errorf("%s in %s: %q, %v, asked %+v, written: %v", file, target, out.Content, err, asked, statErr == nil)
		}
	}
}
