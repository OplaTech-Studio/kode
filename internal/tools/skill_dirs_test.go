package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const skillText = "---\ndescription: d\n---\nRun `scripts/run.sh`, see references/guide.md and ${CLAUDE_SKILL_DIR}/SKILL.md\n"

// setupSkills is setupTestSuiteEnv with a skill in kode's home, one in a
// directory of skills.dirs and one of the repository, each with a script and a
// reference, whose directories the session knows.
func setupSkills(t *testing.T, mode string, denyPaths ...string) (env *testSuiteEnv, skills *slash.Catalog, home, extra string) {
	t.Helper()
	env = setupTestSuiteEnv(t, mode)
	base, err := filepath.EvalSymlinks(filepath.Dir(env.ws.WorktreeRoot))
	if err != nil {
		t.Fatal(err)
	}
	env.ws.UserHomeDir, env.ws.HomeDir = filepath.Join(base, "home"), filepath.Join(base, "home", ".kode")
	home, extra = filepath.Join(env.ws.HomeDir, "skills", "report"), filepath.Join(env.ws.UserHomeDir, ".claude", "skills", "sheets")
	for _, dir := range []string{home, extra, filepath.Join(env.ws.WorktreeRoot, ".kode", "skills", "own")} {
		writeWorktreeFile(t, dir, "SKILL.md", skillText)
		writeWorktreeFile(t, dir, "scripts/run.sh", "echo script of $(basename \"$1\")\n")
		writeWorktreeFile(t, dir, "references/guide.md", "GUIDE\n")
	}
	writeWorktreeFile(t, env.ws.HomeDir, "config.yaml", "SECRET")
	writeWorktreeFile(t, env.ws.HomeDir, "skills/not-a-skill/notes.md", "SECRET")
	writeWorktreeFile(t, env.ws.UserHomeDir, ".claude/credentials", "SECRET")

	env.cfg.Skills.Dirs = []string{"~/.claude/skills"}
	env.cfg.Permissions = config.PermissionsConfig{DefaultMode: mode, DenyPaths: denyPaths}
	env.authorizer, err = agent.NewAuthorizer(agent.AuthorizerOptions{
		Config: env.cfg.Permissions, WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir,
		PermissionsFilePath: env.ws.PermissionsFilePath, SandboxAvailable: true, Shell: "zsh",
		SandboxTmpDir: env.ws.SandboxTmpDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	skills, err = slash.LoadSkillsCatalog(slash.SkillsOptions{Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot})
	if err != nil {
		t.Fatal(err)
	}
	env.authorizer.SetSkillDirs(skills.Dirs)
	return env, skills, home, extra
}

// The text of a skill says where its files are, and the tools that read reach
// them there without a question. Nothing around them opens.
func TestToolsReadTheFilesOfASkill(t *testing.T) {
	t.Parallel()

	env, skills, home, extra := setupSkills(t, "default")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	own := filepath.Join(env.ws.WorktreeRoot, ".kode", "skills", "own")
	for name, dir := range map[string]string{"report": home, "sheets": extra, "own": own} {
		out, err := skills.NewTool().Execute(context.Background(), mustJSON(t, map[string]any{"name": name}))
		if err != nil || !strings.Contains(out.Content, `"`+dir+`"`) || !strings.Contains(out.Content, "see references/guide.md and "+dir+"/SKILL.md") {
			t.Errorf("skill %s does not name %s: %s, %v", name, dir, out.Content, err)
		}
		guide := filepath.Join(dir, "references", "guide.md")
		if out := readFile(t, reg, map[string]any{"path": guide}); out.IsError || !strings.Contains(out.Content, "GUIDE") {
			t.Errorf("reading %s: %s", guide, out.Content)
		}
	}
	for _, dir := range []string{home, extra} {
		guide := filepath.Join(dir, "references", "guide.md")
		if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "GUIDE", "path": dir}); out.Content != guide+"\n1:GUIDE" {
			t.Errorf("grep found %s", out.Content)
		}
		if out := execToolOK(t, reg, "glob", map[string]any{"pattern": "**/*.md", "path": dir}); out.Content != filepath.Join(dir, "SKILL.md")+"\n"+guide {
			t.Errorf("glob found %s", out.Content)
		}
	}

	before := treeOf(t, env.ws.UserHomeDir)
	link(t, filepath.Join(env.ws.HomeDir, "config.yaml"), filepath.Join(home, "config"))
	link(t, "../..", filepath.Join(home, "up"))
	link(t, filepath.Join(env.ws.UserHomeDir, ".claude"), filepath.Join(extra, "up"))
	for _, name := range []string{
		filepath.Join(home, "config"), filepath.Join(home, "up", "config.yaml"),
		filepath.Join(extra, "up", "credentials"), home + "/../not-a-skill/notes.md", home + "/up/config.yaml",
		filepath.Join(env.ws.HomeDir, "config.yaml"), filepath.Join(env.ws.HomeDir, ".env"),
		filepath.Join(env.ws.HomeDir, "skills", "not-a-skill", "notes.md"),
	} {
		for _, tool := range []string{"read_file", "grep"} {
			refused(t, reg, tool, name)
		}
	}
	for _, dir := range []string{home, extra} {
		out := execToolOK(t, reg, "grep", map[string]any{"pattern": "SECRET", "path": dir})
		if strings.Contains(out.Content, ":1:") {
			t.Errorf("grep found %s", out.Content)
		}
		for _, name := range []string{"SKILL.md", "new.md"} {
			for _, tool := range []string{"write_file", "edit_file", "delete_file"} {
				refused(t, reg, tool, filepath.Join(dir, name))
			}
		}
	}
	after := treeOf(t, env.ws.UserHomeDir)
	for name, content := range before {
		if after[name] != content {
			t.Errorf("%s became %q", name, after[name])
		}
	}
}

func TestDenyPathsHoldInASkill(t *testing.T) {
	t.Parallel()

	env, _, home, extra := setupSkills(t, "auto", "*.key", "hidden/**", "~/nowhere", filepath.Join(".kode", "skills", "own", "references"))
	for _, dir := range []string{home, extra} {
		writeWorktreeFile(t, dir, "a.key", "SECRET")
		writeWorktreeFile(t, dir, "hidden/notes", "SECRET")
		link(t, "a.key", filepath.Join(dir, "plain"))
	}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			t.Errorf("ran %q", spec.Args)
			return procgroup.Result{}, nil
		}
	})
	for _, dir := range []string{home, extra} {
		for _, name := range []string{"a.key", "hidden/notes", "plain"} {
			refused(t, reg, "read_file", filepath.Join(dir, name))
			refused(t, reg, "grep", filepath.Join(dir, name))
			out, err := reg.Execute(context.Background(), "bash", mustJSON(t, map[string]any{"command": "cat " + filepath.Join(dir, name)}))
			if err != nil || !out.IsError {
				t.Errorf("cat %s: %+v, %v", name, out, err)
			}
		}
		if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "SECRET", "path": dir}); strings.Contains(out.Content, ":1:") {
			t.Errorf("grep found %s", out.Content)
		}
	}
	// Seen from another checkout, a rule for the repository still means the
	// skill of the repository.
	elsewhere := env.authorizer.NarrowChild(false, nil).WithWorktreeRoot(t.TempDir())
	own := filepath.Join(env.ws.WorktreeRoot, ".kode", "skills", "own")
	if dec, _ := elsewhere.InSkillDirs(own).CheckRead(filepath.Join(own, "references", "guide.md")); dec != agent.DecisionDeny {
		t.Errorf("the rule for the skill of the repository gives %s", dec)
	}
	if got := elsewhere.WithBounds(agent.Bounds{Forbidden: []string{".kode", "~/x"}}).SkillDirs(); !slices.Equal(got, []string{home, extra}) {
		t.Errorf("commands may read %q, want only %s and %s", got, home, extra)
	}
}

// In auto mode a script of a skill runs without a question, in the sandbox, and
// a directory that became a link opens nothing.
func TestCommandsUseTheFilesOfASkill(t *testing.T) {
	t.Parallel()

	env, _, home, extra := setupSkills(t, "auto")
	var readable []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, _ procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			readable = p.ReadOnlyPaths
			return procgroup.Result{}, nil
		}
	})
	for _, dir := range []string{home, extra} {
		readable = nil
		execToolOK(t, reg, "bash", map[string]any{"command": "sh " + filepath.Join(dir, "scripts", "run.sh") + " < " + filepath.Join(dir, "references", "guide.md")})
		if !slices.Contains(readable, home) || !slices.Contains(readable, extra) {
			t.Errorf("the command may read %q", readable)
		}
	}
	for _, command := range []string{"cat " + filepath.Join(env.ws.HomeDir, "config.yaml"), "touch " + filepath.Join(home, "x"), "cat " + filepath.Join(home, "..", "not-a-skill", "notes.md")} {
		if out, err := reg.Execute(context.Background(), "bash", mustJSON(t, map[string]any{"command": command})); err != nil || !out.IsError {
			t.Errorf("%s: %+v, %v", command, out, err)
		}
	}

	if err := os.Rename(extra, extra+"-old"); err != nil {
		t.Fatal(err)
	}
	link(t, filepath.Join(env.ws.UserHomeDir, ".claude"), extra)
	refused(t, reg, "read_file", filepath.Join(extra, "credentials"))
	execToolOK(t, reg, "bash", map[string]any{"command": "true"})
	if slices.Contains(readable, extra) {
		t.Errorf("a link in the place of a skill may be read: %q", readable)
	}
}
