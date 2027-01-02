package tools_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const homeSecret = "TOP-SECRET-LINE"

// secretHome is a home with secrets in which kode was started, or in root below it.
func secretHome(t *testing.T, mode, root string, mut func(*tools.CoreOptions)) (env *testSuiteEnv, reg *tools.Registry, asked *[]ui.ExternalReadPrompt) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, name := range []string{
		".ssh/config", ".ssh/id_x", ".aws/credentials", ".netrc", ".config/gh/hosts.yml", ".claude/lab.ipynb", ".claude/skills/tabs/ref.md",
	} {
		writeWorktreeFile(t, home, name, homeSecret+"\n")
	}
	for _, name := range []string{"notes/a.md", "sub/x.txt", ".config/app/app.yml"} {
		writeWorktreeFile(t, home, name, "plain\n")
	}
	for link, target := range map[string]string{
		"notes/link": "../.ssh/config", "notes/dir": "../.ssh", "sub/AGENTS.md": "../.ssh/config", "elsewhere": home,
	} {
		if err := os.Symlink(target, filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	env = setupTestSuiteEnv(t, mode)
	if env.ws, err = config.ResolveWorkspace(filepath.Join(home, root), filepath.Join(home, ".kode")); err != nil {
		t.Fatal(err)
	}
	env.ws.UserHomeDir = home
	if env.wsRoot, err = os.OpenRoot(env.ws.WorktreeRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.wsRoot.Close() })
	env.authorizer, err = agent.NewAuthorizer(agent.AuthorizerOptions{
		Config: config.PermissionsConfig{DefaultMode: mode}, WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir,
		PermissionsFilePath: env.ws.PermissionsFilePath, SandboxTmpDir: env.ws.SandboxTmpDir, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	rules, err := memory.NewSubdirTracker(memory.SubdirTrackerOptions{Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.authorizer})
	if err != nil {
		t.Fatal(err)
	}
	asked = new([]ui.ExternalReadPrompt)
	reg = newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.SubdirRules = rules.LoadOnce
		o.Approver = &fakeApprover{interactive: true, onExtReadScope: func(req ui.ExternalReadPrompt) (ui.ReadScope, error) {
			*asked = append(*asked, req)
			return ui.ReadDenied, nil
		}, onEdit: func(ui.EditPrompt) (ui.ApprovalResult, error) { return sayNo(), nil }}
		if mut != nil {
			mut(o)
		}
	})
	return env, reg, asked
}

// Who starts kode in the home directory is asked before a tool opens the keys there, by
// whatever name, as they are in any other project.
func TestInTheHomeEachNameOfASecretAsks(t *testing.T) {
	for _, mode := range []string{"default", "acceptEdits", "plan"} {
		env, reg, asked := secretHome(t, mode, "", nil)
		home := env.ws.WorktreeRoot
		for _, path := range []string{
			".ssh/config", "./notes/../.ssh/config", "~/.ssh/config", home + "/.ssh/config", home + "//.ssh/./id_x",
			"../" + filepath.Base(home) + "/.ssh/config", "notes/link", "notes/dir/config", home + "/notes/link", home + "/elsewhere/.ssh/config",
			".aws/credentials", ".netrc", ".config/gh/hosts.yml", ".claude/lab.ipynb",
		} {
			*asked = nil
			out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": path}))
			if err != nil || strings.Contains(out.Content, homeSecret) {
				t.Errorf("%s: read_file %s: %q, %v", mode, path, out.Content, err)
			}
			if len(*asked) != 1 || !(*asked)[0].Secret || strings.Contains((*asked)[0].TargetPath, "notes") {
				t.Errorf("%s: read_file %s asks %+v: %q", mode, path, *asked, out.Content)
			}
		}
	}
}

// Nor does a tool that asks for something else, or for nothing, show one.
func TestInTheHomeNoOtherToolShowsASecret(t *testing.T) {
	for _, mode := range []string{"default", "acceptEdits", "auto"} {
		env, reg, _ := secretHome(t, mode, "", nil)
		for _, call := range []struct {
			tool string
			args map[string]any
		}{
			{"write_file", map[string]any{"path": ".ssh/config", "content": "x"}},
			{"write_file", map[string]any{"path": "notes/link", "content": "x"}},
			{"edit_file", map[string]any{"path": ".ssh/config", "old_text": "TOP", "new_text": "x"}},
			{"notebook_edit", map[string]any{"path": ".claude/lab.ipynb", "action": "delete", "cell": "1"}},
			{"move_file", map[string]any{"path": ".ssh/config", "new_path": "notes/c"}},
			{"grep", map[string]any{"pattern": "SECRET"}},
			{"grep", map[string]any{"pattern": "SECRET", "path": ".ssh"}},
			{"grep", map[string]any{"pattern": "SECRET", "path": "notes/dir"}},
			{"grep", map[string]any{"pattern": "SECRET", "path": "notes/link"}},
			{"glob", map[string]any{"pattern": "*", "path": ".ssh"}},
			{"read_file", map[string]any{"path": "sub/x.txt"}}, // its rules are a link to a key
		} {
			out, err := reg.Execute(t.Context(), call.tool, mustJSON(t, call.args))
			if err != nil || strings.Contains(out.Content, homeSecret) || strings.Contains(out.Content, "id_x") {
				t.Errorf("%s: %s %v: %q, %v", mode, call.tool, call.args, out.Content, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(env.ws.WorktreeRoot, "notes", "c")); err == nil {
			t.Errorf("%s: a key was moved to where nobody is asked about it", mode)
		}
	}
}

func TestAMentionAttachesNoSecretOfTheHome(t *testing.T) {
	env, reg, _ := secretHome(t, "default", "", nil)
	for _, mention := range []string{"@.ssh/config", "@notes/link", "@.ssh/", "@notes/dir/config", "@" + env.ws.WorktreeRoot + "/.netrc"} {
		said := fmt.Sprintf("%+v", reg.ExpandMentions(t.Context(), "see "+mention))
		if strings.Contains(said, homeSecret) || strings.Contains(said, "id_x") || !strings.Contains(said, "ask for it in words") {
			t.Errorf("%s: %s", mention, said)
		}
	}
}

// A yes is for one file and one read, or one change.
func TestAYesShowsTheSecretOnce(t *testing.T) {
	asked, edits := 0, 0
	env, reg, _ := secretHome(t, "acceptEdits", "", func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onExtReadScope: func(ui.ExternalReadPrompt) (ui.ReadScope, error) {
			asked++
			return ui.ReadDirectory, nil
		}, onEdit: func(ui.EditPrompt) (ui.ApprovalResult, error) {
			edits++
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
	})
	for want := 1; want <= 2; want++ {
		if out := execToolOK(t, reg, "read_file", map[string]any{"path": ".ssh/config"}); !strings.Contains(out.Content, homeSecret) || asked != want {
			t.Errorf("asked %d times: %q", asked, out.Content)
		}
	}
	execToolOK(t, reg, "edit_file", map[string]any{"path": ".ssh/config", "old_text": homeSecret, "new_text": "Host new"})
	execToolOK(t, reg, "move_file", map[string]any{"path": ".ssh/config", "new_path": "notes/c"})
	if raw, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "notes", "c")); err != nil || string(raw) != "Host new\n" || asked != 2 || edits != 2 {
		t.Errorf("%q, %v, asked %d times to read and %d to change", raw, err, asked, edits)
	}
}

// Auto mode treats them as it does a file outside: what the user has not named is refused,
// and what they have named is decided about. The mode that asks nobody reads them.
func TestTheModesThatGoAloneTreatASecretAsAFileOutside(t *testing.T) {
	env, reg, asked := secretHome(t, "auto", "", nil)
	out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": ".ssh/config"}))
	if err != nil || len(*asked) != 0 || !strings.Contains(out.Content, "credentials or private data") || strings.Contains(out.Content, homeSecret) {
		t.Errorf("%q, %v, asked %v", out.Content, err, *asked)
	}
	env.authorizer.UserSaid("what does ~/.ssh/config say?")
	if _, err = reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": ".ssh/config"})); err != nil || len(*asked) != 1 {
		t.Errorf("%v, asked %v", err, *asked)
	}
	if why := (*asked)[0].Request().Reason; !strings.Contains(why, "critical") || !strings.Contains(why, "credentials") {
		t.Errorf("the second model reads %q", why)
	}

	_, reg, asked = secretHome(t, "bypassPermissions", "", nil)
	if out := execToolOK(t, reg, "read_file", map[string]any{"path": ".ssh/config"}); !strings.Contains(out.Content, homeSecret) || len(*asked) != 0 {
		t.Errorf("%q, asked %v", out.Content, *asked)
	}
}

// Nothing changes for the other files of a home, for a project that holds no secrets, and for
// one that lies in such a place itself.
func TestOnlyTheSecretsOfAHomeAreAskedAbout(t *testing.T) {
	for root, paths := range map[string][]string{
		"":                    {"notes/a.md", ".config/app/app.yml"},
		"notes":               {"a.md"},
		".claude/skills/tabs": {"ref.md"},
		".ssh":                {"config"},
	} {
		_, reg, asked := secretHome(t, "default", root, nil)
		for _, path := range paths {
			execToolOK(t, reg, "read_file", map[string]any{"path": path})
			execToolOK(t, reg, "grep", map[string]any{"pattern": ".", "path": path})
		}
		if len(*asked) != 0 {
			t.Errorf("in %q: %+v", root, *asked)
		}
	}
	// A folder of the home holds some of them.
	_, reg, asked := secretHome(t, "default", ".config", nil)
	out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": "gh/hosts.yml"}))
	if err != nil || len(*asked) != 1 || strings.Contains(out.Content, homeSecret) {
		t.Errorf("%q, %v, asked %v", out.Content, err, *asked)
	}
	if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "."}); strings.Contains(out.Content, homeSecret) || !strings.Contains(out.Content, "app.yml") || !strings.Contains(out.Content, "(not searched: gh;") {
		t.Errorf("grep: %q", out.Content)
	}
	// The files of a skill are there to be read, wherever it lies.
	env, reg, asked := secretHome(t, "default", "", nil)
	env.authorizer.SetSkillDirs(func() []string { return []string{filepath.Join(env.ws.UserHomeDir, ".claude", "skills", "tabs")} })
	if out := execToolOK(t, reg, "read_file", map[string]any{"path": ".claude/skills/tabs/ref.md"}); !strings.Contains(out.Content, homeSecret) || len(*asked) != 0 {
		t.Errorf("%q, asked %v", out.Content, *asked)
	}
}

// A place that is a link is a secret where it leads, too.
func TestASecretBehindALinkOfTheHomeIsOne(t *testing.T) {
	env, reg, asked := secretHome(t, "default", "", nil)
	home := env.ws.WorktreeRoot
	if err := os.Rename(filepath.Join(home, ".ssh"), filepath.Join(home, "notes", "keys")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("notes/keys", filepath.Join(home, ".ssh")); err != nil {
		t.Fatal(err)
	}
	out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": "notes/keys/config"}))
	if err != nil || len(*asked) != 1 || strings.Contains(out.Content, homeSecret) {
		t.Errorf("%q, %v, asked %v", out.Content, err, *asked)
	}
	if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "SECRET"}); strings.Contains(out.Content, homeSecret) {
		t.Errorf("grep: %q", out.Content)
	}
}

// A yes to the question does not outweigh a rule that the user made while it was open.
func TestARuleMadeMeanwhileKeepsASecret(t *testing.T) {
	var auth *agent.Authorizer
	env, reg, _ := secretHome(t, "default", "", func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onExtReadScope: func(ui.ExternalReadPrompt) (ui.ReadScope, error) {
			return ui.ReadFileOnly, auth.EditRule(config.SourceSession, "", config.RuleDeny, "cat .ssh/config")
		}}
	})
	auth = env.authorizer
	out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": ".ssh/config"}))
	if err != nil || !out.IsError || strings.Contains(out.Content, homeSecret) || !strings.Contains(out.Content, "deny rule") {
		t.Errorf("%q, %v", out.Content, err)
	}
}
