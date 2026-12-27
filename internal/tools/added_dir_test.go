package tools_test

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// setupAddedDir is setupTestSuiteEnv with the directory lib, next to the
// worktree, added to the session and with rules that hide some files.
func setupAddedDir(t *testing.T, mode string) (env *testSuiteEnv, lib string) {
	t.Helper()
	env = setupTestSuiteEnv(t, mode)
	lib = filepath.Join(filepath.Dir(env.ws.WorktreeRoot), "lib")
	if err := os.Mkdir(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	env.ws.AddedDirs = []string{lib}
	env.cfg.Permissions.DenyPaths = []string{".env", "secrets/**"}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              env.cfg.Permissions,
		WorktreeRoot:        env.ws.WorktreeRoot,
		AddedDirs:           env.ws.AddedDirs,
		HomeKodeDir:         env.ws.HomeDir,
		PermissionsFilePath: env.ws.PermissionsFilePath,
		SandboxAvailable:    true,
		Shell:               "zsh",
	})
	if err != nil {
		t.Fatal(err)
	}
	env.authorizer = auth
	return env, lib
}

func link(t *testing.T, target, at string) {
	t.Helper()
	if err := os.Symlink(target, at); err != nil {
		t.Fatal(err)
	}
}

// Files of an added directory are read, changed and rewound like those of the
// worktree, without a question.
func TestFilesOfAnAddedDirectory(t *testing.T) {
	t.Parallel()

	env, lib := setupAddedDir(t, "acceptEdits")
	root := env.ws.WorktreeRoot
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Checkpoints = tools.NewCheckpointStore(tools.CheckpointOptions{Dir: filepath.Join(env.ws.ProjectStateDir, "checkpoints")})
		o.PostEditDiagnostics = func(_ context.Context, name, _ string) (string, int, error) {
			if filepath.IsAbs(name) {
				t.Errorf("the language server was asked about %s", name)
			}
			return "", 0, nil
		}
		o.SubdirRules = func(_ context.Context, dir string) string {
			if filepath.IsAbs(dir) {
				t.Errorf("rules of %s were asked for", dir)
			}
			return ""
		}
	})
	writeWorktreeFile(t, root, "main.go", "package main\n")
	writeWorktreeFile(t, lib, "util/a.go", "package util // here\n")
	writeWorktreeFile(t, lib, "old.txt", "old\n")
	alias := filepath.Join(filepath.Dir(lib), "alias")
	link(t, lib, alias)
	link(t, lib, filepath.Join(root, "vendored"))
	trees := func() map[string]string {
		all := treeOf(t, root)
		for name, file := range treeOf(t, lib) {
			all["lib/"+name] = file
		}
		return all
	}
	before := trees()

	for _, name := range []string{
		filepath.Join(lib, "util", "a.go"), filepath.Join("..", "lib", "util", "a.go"),
		filepath.Join(alias, "util", "a.go"), "vendored/util/a.go",
	} {
		if out := readFile(t, reg, map[string]any{"path": name}); out.IsError || !strings.Contains(out.Content, "// here") {
			t.Errorf("reading %s: %s", name, out.Content)
		}
	}

	reg.BeginTurn("s", 1)
	execToolOK(t, reg, "edit_file", map[string]any{"path": filepath.Join(lib, "util", "a.go"), "old_text": "here", "new_text": "there"})
	execToolOK(t, reg, "write_file", map[string]any{"path": filepath.Join("..", "lib", "new", "deep", "b.go"), "content": "package deep\n"})
	execToolOK(t, reg, "move_file", map[string]any{"path": "main.go", "new_path": filepath.Join(lib, "main.go")})
	execToolOK(t, reg, "delete_file", map[string]any{"path": filepath.Join(alias, "old.txt")})
	reg.EndTurn()
	want := map[string]string{
		"vendored":          before["vendored"],
		"lib/util/a.go":     "600 package util // there\n",
		"lib/new/deep/b.go": "644 package deep\n",
		"lib/main.go":       "600 package main\n",
	}
	if got := trees(); !maps.Equal(got, want) {
		t.Errorf("after the changes\n%q\nwant\n%q", got, want)
	}

	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"glob", map[string]any{"pattern": "**/*.go", "path": lib}, filepath.Join(lib, "main.go") + "\n" + filepath.Join(lib, "new", "deep", "b.go") + "\n" + filepath.Join(lib, "util", "a.go")},
		{"glob", map[string]any{"pattern": "*.go", "path": filepath.Join(lib, "util")}, filepath.Join(lib, "util", "a.go")},
		{"grep", map[string]any{"pattern": "there", "path": lib, "include": "*.go"}, filepath.Join(lib, "util", "a.go") + "\n1:package util // there"},
		{"grep", map[string]any{"pattern": "deep", "path": filepath.Join("..", "lib", "new", "deep", "b.go")}, filepath.Join(lib, "new", "deep", "b.go") + "\n1:package deep"},
	} {
		if out := execToolOK(t, reg, tc.tool, tc.args); out.Content != tc.want {
			t.Errorf("%s %v gave\n%s\nwant\n%s", tc.tool, tc.args, out.Content, tc.want)
		}
	}
	mention := reg.ExpandMentions(context.Background(), "compare @"+filepath.Join(lib, "util", "a.go")+" and @"+lib)
	for _, part := range []string{"package util // there", "main.go", "new/"} {
		if !strings.Contains(mention.Prompt, part) {
			t.Errorf("no %q attached: %s", part, mention.Prompt)
		}
	}

	checkPlanWithoutTheDirectory(t, env, lib)
	plan, err := reg.PlanRestore("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := reg.ExecuteRestore(context.Background(), plan, true); err != nil || len(out.Skipped) > 0 {
		t.Fatalf("rewind: %+v, %v", out, err)
	}
	if got := trees(); !maps.Equal(got, before) {
		t.Errorf("after the rewind\n%q\nwant\n%q", got, before)
	}
}

// checkPlanWithoutTheDirectory plans the rewind in a session that did not add
// lib: it leaves the files there alone and says why, and what was moved there
// is not undone by half.
func checkPlanWithoutTheDirectory(t *testing.T, env *testSuiteEnv, lib string) {
	t.Helper()
	without := *env
	without.ws.AddedDirs = nil
	plan, err := newCoreTestRegistry(t, &without, func(o *tools.CoreOptions) {
		o.Checkpoints = tools.NewCheckpointStore(tools.CheckpointOptions{Dir: filepath.Join(env.ws.ProjectStateDir, "checkpoints")})
	}).PlanRestore("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Files {
		want := "not added to this session"
		if f.RelPath == "main.go" {
			want = "moved from or to " + filepath.Join(lib, "main.go")
		}
		if (filepath.IsAbs(f.RelPath) || f.RelPath == "main.go") && (f.Restorable || !strings.Contains(f.Reason, want)) {
			t.Errorf("without the directory, %s: restorable %v, %q", f.RelPath, f.Restorable, f.Reason)
		}
	}
}

// An added directory moves the border of the workspace; it opens no way
// around the border, and the rules inside stay the same.
func TestAnAddedDirectoryHasTheLimitsOfTheWorktree(t *testing.T) {
	t.Parallel()

	env, lib := setupAddedDir(t, "acceptEdits")
	root, base := env.ws.WorktreeRoot, filepath.Dir(lib)
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	for _, dir := range []string{"outside", "lib-other"} { // the second only starts like lib
		writeWorktreeFile(t, base, dir+"/f", "SECRET")
	}
	for _, name := range []string{".env", "secrets/key", ".git/config", ".git/hooks/f", "sub/.git/config", "ok"} {
		writeWorktreeFile(t, lib, name, "SECRET")
	}
	link(t, filepath.Join(base, "outside"), filepath.Join(lib, "out"))
	link(t, env.ws.HomeDir, filepath.Join(lib, "home"))
	link(t, ".env", filepath.Join(lib, "plain"))
	link(t, ".git", filepath.Join(lib, "g"))
	link(t, filepath.Join(lib, ".env"), filepath.Join(root, "from-here"))
	link(t, lib, filepath.Join(root, "into"))
	before := treeOf(t, base)

	at := func(name string) string { return filepath.Join(lib, name) }
	for _, name := range []string{
		at("../outside/f"), at("out/f"), "../lib-other/f", at("home/.env"), at("nowhere/../../outside/f"), "../outside/f",
	} {
		for _, tool := range []string{"read_file", "write_file", "edit_file", "delete_file", "grep", "glob"} {
			refused(t, reg, tool, name)
		}
	}
	for _, name := range []string{at(".env"), at("secrets/key"), at("plain"), "../lib/.env", "from-here"} {
		for _, tool := range []string{"read_file", "delete_file", "grep"} {
			refused(t, reg, tool, name)
		}
	}
	for _, name := range []string{at(".git/config"), at(".GIT/hooks/f"), at("g/hooks/f"), at("sub/.git/config"), at("sub/.git/new"), at("new/.git/hooks/f"), "into/ok", lib} {
		for _, tool := range []string{"write_file", "edit_file", "delete_file"} {
			refused(t, reg, tool, name)
		}
	}
	refused(t, reg, "glob", "."+string(filepath.Separator)+filepath.Join("..", "outside"))
	if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "SECRET", "path": lib}); !strings.HasPrefix(out.Content, at("ok")+"\n1:SECRET\n(") {
		t.Errorf("grep found %s", out.Content)
	}
	for _, name := range []string{at(".env"), at("out/f"), at(".git/config"), filepath.Join(base, "lib-other", "f")} {
		if got := reg.ExpandMentions(context.Background(), "see @"+name); strings.Contains(got.Prompt, "SECRET") {
			t.Errorf("@%s was attached: %s", name, got.Prompt)
		}
	}
	if after := treeOf(t, base); !maps.Equal(before, after) {
		t.Errorf("files changed:\n%q\nbefore\n%q", after, before)
	}
}

// refused runs tool on name, to which nobody is there to agree.
func refused(t *testing.T, reg *tools.Registry, tool, name string) {
	t.Helper()
	args := map[string]any{"path": name}
	switch tool {
	case "write_file":
		args["content"] = "changed"
	case "edit_file":
		args["old_text"], args["new_text"] = "SECRET", "changed"
	case "grep":
		args["pattern"] = "S"
	case "glob":
		args["pattern"] = "*"
	}
	out, err := reg.Execute(context.Background(), tool, mustJSON(t, args))
	if err != nil || !out.IsError || strings.Contains(out.Content, "SECRET") {
		t.Errorf("%s %s: %+v, %v; want it refused", tool, name, out, err)
	}
}

func TestChangesInAnAddedDirectoryAskInDefaultMode(t *testing.T) {
	t.Parallel()

	env, lib := setupAddedDir(t, "default")
	base := filepath.Dir(lib)
	writeWorktreeFile(t, lib, "d/f", "a")
	writeWorktreeFile(t, base, "outside/f", "a")
	var asked []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onEdit: func(p ui.EditPrompt) (ui.ApprovalResult, error) {
			asked = append(asked, p.Path)
			if err := os.Rename(filepath.Join(lib, "d"), filepath.Join(lib, "moved")); err != nil {
				t.Error(err)
			}
			link(t, filepath.Join(base, "outside"), filepath.Join(lib, "d"))
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
	})
	name := filepath.Join(lib, "d", "f")
	execToolOK(t, reg, "read_file", map[string]any{"path": name})
	out, err := reg.Execute(context.Background(), "edit_file", mustJSON(t, map[string]any{"path": name, "old_text": "a", "new_text": "b"}))
	if err != nil || !out.IsError {
		t.Errorf("an edit whose directory became a link: %+v, %v", out, err)
	}
	if len(asked) != 1 || asked[0] != name {
		t.Errorf("asked about %q, want %s", asked, name)
	}
	if got, _ := os.ReadFile(filepath.Join(base, "outside", "f")); string(got) != "a" {
		t.Errorf("the file outside became %q", got)
	}
}

// Commands and the hooks on an edited file may write there; other hooks of the
// repository may not.
func TestSandboxPolicyOfAnAddedDirectory(t *testing.T) {
	t.Parallel()

	env, lib := setupAddedDir(t, "auto")
	env.cfg.ProjectHooks = config.HooksConfig{
		PostEdit:   []config.PostEditHook{{Name: "format", Glob: "*.go", Command: []string{"format", "{file}"}}},
		PreToolUse: []config.LifecycleHook{{Name: "guard", Command: []string{"guard"}}},
	}
	writable := map[string][]string{}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			argv := strings.Join(append([]string{filepath.Base(spec.Path)}, spec.Args...), " ")
			writable[argv] = nil
			if p == nil {
				t.Errorf("%s ran outside the sandbox", argv)
			} else {
				writable[argv] = p.AddedDirs
			}
			return procgroup.Result{}, nil
		}
		o.Approver = &fakeApprover{interactive: true, onHooks: func(ui.ProjectHooksPrompt) (bool, error) { return true, nil }}
	})
	name := filepath.Join(lib, "a.go")
	execToolOK(t, reg, "write_file", map[string]any{"path": name, "content": "package a\n"})
	execToolOK(t, reg, "bash", map[string]any{"command": "touch " + filepath.Join(lib, "x")})
	for argv, dirs := range writable {
		want := []string{lib}
		if argv == "guard" {
			want = nil
		}
		if !slices.Equal(dirs, want) {
			t.Errorf("%s may write in %q, want %q", argv, dirs, want)
		}
	}
	if _, ran := writable["format "+name]; !ran || len(writable) != 3 {
		t.Errorf("ran %q, want the two hooks and the command", writable)
	}
}
