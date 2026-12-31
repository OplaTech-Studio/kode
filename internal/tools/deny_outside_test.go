package tools_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const deniedText = "TOPSECRET"

// deniedHome is a home beside the project, with files that a rule may name and links to them,
// also from the project.
func deniedHome(t *testing.T, env *testSuiteEnv) (home string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(env.ws.UserHomeDir)
	if err != nil {
		t.Fatal(err)
	}
	for file, text := range map[string]string{
		"private/key.txt": deniedText, "private/deep/er/key.txt": deniedText, "docs/plan.txt": "plan", "docs/deny.txt": deniedText,
	} {
		p := filepath.Join(home, file)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{
		filepath.Join(home, "alias"):                      filepath.Join(home, "private"),
		filepath.Join(home, "docs", "notes.txt"):          filepath.Join(home, "private", "key.txt"),
		filepath.Join(env.ws.WorktreeRoot, "inlink.txt"):  filepath.Join(home, "private", "key.txt"),
		filepath.Join(env.ws.WorktreeRoot, "inlink"):      filepath.Join(home, "private"),
		filepath.Join(home, "project"):                    env.ws.WorktreeRoot,
		filepath.Join(env.ws.WorktreeRoot, "plan.txt.ln"): filepath.Join(home, "docs", "plan.txt"),
	} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func denyingRegistry(t *testing.T, env *testSuiteEnv, mode agent.Mode, asked *int, rules ...string) *tools.Registry {
	t.Helper()
	env.cfg.Permissions = config.PermissionsConfig{DefaultMode: string(mode)}
	for _, rule := range rules {
		if strings.HasPrefix(rule, "Read(") {
			env.cfg.Permissions.DenyCommands = append(env.cfg.Permissions.DenyCommands, rule)
		} else {
			env.cfg.Permissions.DenyPaths = append(env.cfg.Permissions.DenyPaths, rule)
		}
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config: env.cfg.Permissions, WorktreeRoot: env.ws.WorktreeRoot, AddedDirs: env.ws.AddedDirs, HomeKodeDir: env.ws.HomeDir,
		PermissionsFilePath: env.ws.PermissionsFilePath, SandboxTmpDir: env.ws.SandboxTmpDir, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.authorizer = auth
	return newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onExtReadScope: func(ui.ExternalReadPrompt) (ui.ReadScope, error) {
			*asked++
			return ui.ReadDirectory, nil // the most that a person can say
		}}
	})
}

// What deny_paths names stays unread wherever it lies, however it and the rule are spelled,
// in every mode, and without a question. The refusal says which rule it was.
func TestDenyPathsHoldOutsideTheProject(t *testing.T) {
	for _, mode := range []agent.Mode{agent.ModeDefault, agent.ModeAcceptEdits, agent.ModeAuto, agent.ModeBypass, agent.ModePlan} {
		for _, rule := range []string{"~/private/**", "~/private", "$HOME/private/", "@/private/**", "@/alias/**", "@/pri*/**", "~/*/key.txt", "~/private/**/key.txt", "@/docs/../private/**"} {
			t.Run(string(mode)+" "+rule, func(t *testing.T) { readsNothingDenied(t, mode, rule) })
		}
	}
}

func readsNothingDenied(t *testing.T, mode agent.Mode, rule string) {
	t.Helper()
	env := setupTestSuiteEnv(t, "default")
	home := deniedHome(t, env)
	t.Setenv("HOME", home)
	asked := 0
	reg := denyingRegistry(t, env, mode, &asked, strings.Replace(rule, "@/", home+"/", 1), "~/docs/deny.txt")
	read := func(p string) tools.CallOutput {
		out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": p}))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := read(home + "/docs/plan.txt"); mode != agent.ModePlan && mode != agent.ModeAuto && !strings.Contains(out.Content, "plan") {
		t.Errorf("a file that no rule names: %q", out.Content)
	}
	asked = 0 // its directory has been granted as a whole by now
	up, err := filepath.Rel(env.ws.WorktreeRoot, home)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"~/private/key.txt", home + "/private/key.txt", up + "/private/key.txt", home + "/docs/../private/key.txt", home + "/alias/key.txt",
		home + "/docs/notes.txt", "~/docs/notes.txt", home + "/docs/deny.txt", "~/docs/deny.txt",
	} {
		if out := read(p); !out.IsError || !strings.Contains(out.Content, "deny_paths rule") {
			t.Errorf("%s: %q", p, out.Content)
		}
	}
	for _, p := range []string{"inlink.txt", "inlink/key.txt", home + "/project/inlink.txt"} { // no link leads out of the project
		if out := read(p); !out.IsError {
			t.Errorf("%s: %q", p, out.Content)
		}
	}
	if asked > 0 {
		t.Errorf("%d questions about files that nobody may read", asked)
	}
}

// The other tools that open files hold the rules in the same way, in the project, through a
// link into it, and in a directory that was added.
func TestDenyPathsHoldInEveryTool(t *testing.T) {
	env := setupTestSuiteEnv(t, "default")
	home := deniedHome(t, env)
	t.Setenv("HOME", home)
	added := filepath.Join(filepath.Dir(home), "added")
	for file, text := range map[string]string{
		filepath.Join(env.ws.WorktreeRoot, "secrets", "api.go"): "package secrets\n\nconst Key = \"" + deniedText + "\"\n",
		filepath.Join(env.ws.WorktreeRoot, "main.go"):           "package main\n",
		filepath.Join(added, "vault", "key.go"):                 "package vault\n\nconst Key = \"" + deniedText + "\"\n",
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The rules name neither place by its own name.
	for link, to := range map[string]string{
		filepath.Join(home, "shop-secrets"): filepath.Join(env.ws.WorktreeRoot, "secrets"), filepath.Join(home, "vault"): filepath.Join(added, "vault"),
		filepath.Join(env.ws.WorktreeRoot, "sec"): filepath.Join(env.ws.WorktreeRoot, "secrets"),
	} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	env.ws.AddedDirs = []string{added}
	asked := 0
	reg := denyingRegistry(t, env, agent.ModeAcceptEdits, &asked, "~/shop-secrets/**", "~/vault", "~/private/**")
	vault := filepath.Join(added, "vault", "key.go")
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"read_file", map[string]any{"path": "secrets/api.go"}},
		{"read_file", map[string]any{"path": "sec/api.go"}},
		{"read_file", map[string]any{"path": vault}},
		{"read_file", map[string]any{"path": "~/vault/key.go"}},
		{"read_file", map[string]any{"path": "~/shop-secrets/api.go"}},
		{"grep", map[string]any{"pattern": "SECRET"}},
		{"grep", map[string]any{"pattern": "SECRET", "path": "sec"}},
		{"grep", map[string]any{"pattern": "SECRET", "path": added}},
		{"grep", map[string]any{"pattern": "SECRET", "path": "~/private"}},
		{"glob", map[string]any{"pattern": "**/*.go"}},
		{"glob", map[string]any{"pattern": added + "/**/*.go"}},
		{"edit_file", map[string]any{"path": "secrets/api.go", "old_text": "const Key", "new_text": "const Other"}},
		{"edit_file", map[string]any{"path": vault, "old_text": "nothing", "new_text": "x"}},
		{"write_file", map[string]any{"path": "secrets/api.go", "content": "x"}},
		{"move_file", map[string]any{"path": "secrets/api.go", "new_path": "open.go"}},
		{"move_file", map[string]any{"path": vault, "new_path": "open.go"}},
		{"move_file", map[string]any{"path": "secrets", "new_path": "open"}},
		{"delete_file", map[string]any{"path": "sec/api.go"}},
		{"bash", map[string]any{"command": "cat ~/private/key.txt"}},
		{"bash", map[string]any{"command": "cat ../home/alias/key.txt"}},
		{"bash", map[string]any{"command": "cat inlink.txt"}},
		{"bash", map[string]any{"command": "cat sec/api.go"}},
		{"bash", map[string]any{"command": "cat " + vault}},
		{"bash", map[string]any{"command": "cd ~ && cat docs/notes.txt"}},
	} {
		out, err := reg.Execute(t.Context(), call.tool, mustJSON(t, call.args))
		if err != nil {
			t.Fatal(err)
		}
		found := strings.Contains(out.Content, deniedText) || call.tool == "glob" && strings.Contains(strings.ReplaceAll(out.Content, "main.go", ""), "y.go")
		if found || call.tool != "glob" && call.tool != "grep" && !out.IsError {
			t.Errorf("%s %v: %q", call.tool, call.args, out.Content)
		}
		if call.tool == "bash" && !strings.Contains(out.Content, "deny_paths rule") {
			t.Errorf("%v does not name the rule: %q", call.args, out.Content)
		}
	}
	for _, text := range []string{"look at @secrets/api.go", "look at @sec/api.go", "look at @inlink.txt", "look at @" + vault} {
		if expanded := fmt.Sprintf("%+v", reg.ExpandMentions(t.Context(), text)); strings.Contains(expanded, deniedText) {
			t.Errorf("%s: %s", text, expanded)
		}
	}
	if asked > 0 {
		t.Errorf("%d questions", asked)
	}
	places, err := env.authorizer.DeniedPlaces(t.Context())
	if err != nil || !strings.Contains(strings.Join(places, "\n")+"\n", filepath.Join("repo", "secrets")+"\n") {
		t.Errorf("the sandbox hides %q, %v", places, err)
	}
}
