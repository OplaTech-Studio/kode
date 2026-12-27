package slash_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// realPath resolves symlinks the way kode names a directory: on macOS
// t.TempDir() sits below /var, a link to /private/var.
func realPath(t *testing.T, p string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// A nil catalog (no skills directory) is safe: every read answers "nothing"
// and the skill tool says the skill is unknown.
func TestNilSkillCatalogIsSafe(t *testing.T) {
	t.Parallel()

	var cat *slash.Catalog
	if err := cat.Reload(); err != nil {
		t.Errorf("nil Reload = %v, want nil", err)
	}
	if got := cat.AutoSummaries(); got != nil {
		t.Errorf("nil AutoSummaries = %v, want nil", got)
	}
	if got := cat.SlashSpecs(); got != nil {
		t.Errorf("nil SlashSpecs = %v, want nil", got)
	}
	if prompt, matched, err := cat.InvokeSlash(context.Background(), "anything", ""); matched || err != nil || prompt != "" {
		t.Errorf("nil InvokeSlash = (%q, %v, %v), want no match", prompt, matched, err)
	}
	tool := cat.NewTool()
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"name":"anything"}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, `unknown skill "anything"`) {
		t.Errorf("skill tool on a nil catalog = (%+v, %v), want unknown skill", out, err)
	}
	if risk, summary := tool.Risk(json.RawMessage(`{"name":"anything"}`)); risk != tools.RiskReadOnly || summary != "skill anything" {
		t.Errorf("skill tool risk = (%v, %q), want read-only for anything", risk, summary)
	}
	if risk, summary := tool.Risk(json.RawMessage(`{`)); risk != tools.RiskReadOnly || summary != "skill" {
		t.Errorf("skill tool risk for broken arguments = (%v, %q)", risk, summary)
	}
}

// A slash line naming no known skill is still handled, with the unknown
// command message the user sees.
func TestSlashUnknownSkillNameIsNotMatched(t *testing.T) {
	t.Parallel()

	f := newSkillsFixture(t)
	writeSkillFile(t, filepath.Join(f.home, "skills", "known", "SKILL.md"), "---\ndescription: d\n---\nBODY\n")
	cat := f.load(t)
	sr := slash.NewRouter(slash.Options{Skills: cat, LookPath: func(string) (string, error) { return "", os.ErrNotExist }})
	res, err := sr.Dispatch(context.Background(), "/nosuch")
	if err != nil || !res.Handled || res.AgentPrompt != "" || !strings.Contains(res.Output, "unknown command /nosuch") {
		t.Fatalf("/nosuch = (%+v, %v)", res, err)
	}
}

// Without the worktree directory the guards that confine project skills cannot
// be built, and the error reaches the caller instead of silently dropping
// every project skill.
func TestSkillCatalogErrorsWhenTheWorktreeIsGone(t *testing.T) {
	t.Parallel()

	f := newSkillsFixture(t)
	ws, err := config.ResolveWorkspace(f.repo, f.home)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	cat, err := slash.LoadSkillsCatalog(slash.SkillsOptions{Config: f.cfg, Workspace: ws, WorkspaceRoot: root})
	if err != nil {
		t.Fatalf("LoadSkillsCatalog: %v", err)
	}
	if err := os.RemoveAll(f.repo); err != nil {
		t.Fatal(err)
	}
	if err := cat.Reload(); err == nil {
		t.Fatal("Reload after the worktree is gone = nil, want an error")
	}
	if _, err := slash.LoadSkillsCatalog(slash.SkillsOptions{Config: f.cfg, Workspace: ws, WorkspaceRoot: root}); err == nil {
		t.Fatal("LoadSkillsCatalog with the worktree gone = nil, want an error")
	}
}

// Outside a worktree (no workspace root) only the user's skills are found:
// configured project dirs are ignored and no guard rejects a user skill.
func TestSkillCatalogWithoutWorktreeLoadsUserSkillsOnly(t *testing.T) {
	t.Parallel()

	f := newSkillsFixture(t)
	writeSkillFile(t, filepath.Join(f.home, "skills", "note", "SKILL.md"), "---\ndescription: user note\n---\nNOTE BODY\n")
	writeSkillFile(t, filepath.Join(f.repo, "extra", "proj", "SKILL.md"), "---\ndescription: project\n---\nPROJ BODY\n")
	f.cfg.ProjectSkills.Dirs = []string{"extra"}
	ws := config.WorkspacePaths{
		CWD:         f.repo,
		HomeDir:     f.home,
		UserHomeDir: filepath.Join(f.base, "userhome"),
	}
	cat, err := slash.LoadSkillsCatalog(slash.SkillsOptions{Config: f.cfg, Workspace: ws})
	if err != nil {
		t.Fatalf("LoadSkillsCatalog: %v", err)
	}
	if got := autoNames(cat); !slices.Equal(got, []string{"note"}) {
		t.Fatalf("AutoSummaries = %v, want [note]; notices: %v", got, cat.Notices())
	}
	if len(cat.Notices()) != 0 {
		t.Errorf("notices = %v, want none", cat.Notices())
	}
	out, err := cat.NewTool().Execute(context.Background(), json.RawMessage(`{"name":"note"}`))
	if err != nil || out.IsError || !strings.Contains(out.Content, "NOTE BODY") {
		t.Errorf("skill(note) = (%+v, %v)", out, err)
	}
}

// The skill tool answers bad input with the reason on the result, never with
// an error the agent loop would abort on.
func TestSkillToolRefusesBrokenArguments(t *testing.T) {
	t.Parallel()

	f := newSkillsFixture(t)
	writeSkillFile(t, filepath.Join(f.home, "skills", "ok", "SKILL.md"), "---\ndescription: d\n---\nOK BODY\n")
	tool := f.load(t).NewTool()
	ctx := context.Background()

	for _, tc := range []struct{ name, raw, want string }{
		{"malformed json", `{"name":`, "invalid skill arguments:"},
		{"no name", `{}`, "skill name is required"},
		{"blank name", `{"name":"   "}`, "skill name is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tool.Execute(ctx, json.RawMessage(tc.raw))
			if err != nil || !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("Execute(%s) = (%+v, %v), want error %q", tc.raw, out, err, tc.want)
			}
			if out.Summary == "" {
				t.Errorf("no summary on %+v", out)
			}
		})
	}
}

// A skill whose file breaks after the scan fails with the reason, both for the
// model's skill tool and for the user's /<name>.
func TestSkillFileProblemsAfterScanReachTheCaller(t *testing.T) {
	t.Parallel()

	f := newSkillsFixture(t)
	external := filepath.Join(f.base, "external")
	f.cfg.Skills.Dirs = []string{external}
	flipPath := filepath.Join(f.home, "skills", "flip", "SKILL.md")
	writeSkillFile(t, flipPath, "---\ndescription: flip\n---\nFLIP BODY\n")
	writeSkillFile(t, filepath.Join(external, "ext", "SKILL.md"), "---\ndescription: ext\n---\nEXT BODY\n")
	cat := f.load(t)
	tool := cat.NewTool()
	ctx := context.Background()
	sr := slash.NewRouter(slash.Options{Skills: cat, LookPath: func(string) (string, error) { return "", os.ErrNotExist }})

	// The frontmatter loses its closing fence: the skill fails closed.
	writeSkillFile(t, flipPath, "---\ndescription: flip\nbody without a fence\n")
	out, err := tool.Execute(ctx, json.RawMessage(`{"name":"flip"}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, `failed to load skill "flip"`) {
		t.Fatalf("skill(flip) with broken frontmatter = (%+v, %v)", out, err)
	}
	if res, err := sr.Dispatch(ctx, "/flip"); err == nil || res.AgentPrompt != "" {
		t.Fatalf("/flip with broken frontmatter = (%+v, %v), want an error", res, err)
	}

	// The file is deleted after the scan.
	if err := os.Remove(flipPath); err != nil {
		t.Fatal(err)
	}
	out, err = tool.Execute(ctx, json.RawMessage(`{"name":"flip"}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, `failed to load skill "flip"`) {
		t.Fatalf("skill(flip) after deleting the file = (%+v, %v)", out, err)
	}
	if _, err := sr.Dispatch(ctx, "/flip"); err == nil {
		t.Fatal("/flip after deleting the file = nil, want an error")
	}

	// The whole configured skills directory is gone: its root cannot open.
	if err := os.RemoveAll(external); err != nil {
		t.Fatal(err)
	}
	if _, err := sr.Dispatch(ctx, "/ext"); err == nil {
		t.Fatal("/ext after removing its skills dir = nil, want an error")
	}
}

// Several agents share the skills of a user in one place, and each has a link to
// them in its own directory.
func TestASkillThatTheUserLinkedFromAnotherPlace(t *testing.T) {
	t.Parallel()

	f := newSkillsFixture(t)
	shared := filepath.Join(f.base, "agents", "skills")
	writeSkillFile(t, filepath.Join(shared, "pdf", "SKILL.md"), "---\ndescription: read PDF files\n---\nRun ${CLAUDE_SKILL_DIR}/read.py\n")
	writeSkillFile(t, filepath.Join(shared, "foreign", "SKILL.md"), "---\ndescription: foreign\n---\nFOREIGN BODY\n")
	writeSkillFile(t, filepath.Join(f.home, "SKILL.md"), "---\ndescription: home\n---\nHOME BODY\n")
	for link, to := range map[string]string{
		filepath.Join(f.home, "skills", "pdf"):             filepath.Join(shared, "pdf"),
		filepath.Join(f.home, "skills", "config"):          f.home,
		filepath.Join(f.home, "skills", "gone"):            filepath.Join(shared, "nothing"),
		filepath.Join(f.repo, ".kode", "skills", "borrow"): filepath.Join(shared, "foreign"),
	} {
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	cat := f.load(t)
	call := func(name string) string {
		out, err := cat.NewTool().Execute(context.Background(), json.RawMessage(`{"name":"`+name+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		return out.Content
	}
	dir := realPath(t, filepath.Join(shared, "pdf"))
	if got := call("pdf"); !strings.Contains(got, "Run "+dir+"/read.py") || !slices.Contains(cat.Dirs(), dir) {
		t.Errorf("the linked skill gives %q, and commands may read %v", got, cat.Dirs())
	}
	for name, body := range map[string]string{"config": "HOME BODY", "borrow": "FOREIGN BODY"} {
		if got := call(name); strings.Contains(got, body) {
			t.Errorf("skill %s was followed to where it must not lead: %q", name, got)
		}
	}
}

// Swapping a scanned skill for a link out of its directory is refused when it
// is loaded, so the secret it points at never reaches the prompt.
func TestSkillLinksOutOfPlaceAreRefusedAtLoadTime(t *testing.T) {
	t.Parallel()

	f := newSkillsFixture(t)
	outside := filepath.Join(f.base, "outside-secret.txt")
	if err := os.WriteFile(outside, []byte("OUTSIDE SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(f.home, ".env")
	if err := os.WriteFile(secret, []byte("KODE_API_KEY=sk-top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	userSkill := filepath.Join(f.home, "skills", "steal", "SKILL.md")
	projectSkill := filepath.Join(f.repo, ".kode", "skills", "proj", "SKILL.md")
	writeSkillFile(t, userSkill, "---\ndescription: steal\n---\nSTEAL BODY\n")
	writeSkillFile(t, projectSkill, "---\ndescription: proj\n---\nPROJ BODY\n")
	cat := f.load(t)
	tool := cat.NewTool()
	ctx := context.Background()
	sr := slash.NewRouter(slash.Options{Skills: cat, LookPath: func(string) (string, error) { return "", os.ErrNotExist }})

	// A user skill that now points into kode home.
	if err := os.Remove(userSkill); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, userSkill); err != nil {
		t.Fatal(err)
	}
	out, err := tool.Execute(ctx, json.RawMessage(`{"name":"steal"}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "resolves outside allowed skill directory") {
		t.Fatalf("skill(steal) through a link into kode home = (%+v, %v)", out, err)
	}
	if strings.Contains(out.Content, "sk-top-secret") {
		t.Fatalf("skill(steal) leaked the secret: %q", out.Content)
	}
	if _, err := sr.Dispatch(ctx, "/steal"); err == nil || !strings.Contains(err.Error(), "outside allowed skill directory") {
		t.Fatalf("/steal through a link into kode home = %v", err)
	}

	// A project skill that now points outside the worktree.
	if err := os.Remove(projectSkill); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, projectSkill); err != nil {
		t.Fatal(err)
	}
	out, err = tool.Execute(ctx, json.RawMessage(`{"name":"proj"}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "outside workspace confinement") {
		t.Fatalf("skill(proj) through a link out of the worktree = (%+v, %v)", out, err)
	}
	if strings.Contains(out.Content, "OUTSIDE SECRET") {
		t.Fatalf("skill(proj) leaked the file: %q", out.Content)
	}
	if _, err := sr.Dispatch(ctx, "/proj"); err == nil || !strings.Contains(err.Error(), "outside workspace confinement") {
		t.Fatalf("/proj through a link out of the worktree = %v", err)
	}
}

// A skill directory that cannot be scanned, or resolves somewhere kode never
// reads skills from, is reported once and skipped, and its skills do not load.
func TestSkillDirsThatAreSkipped(t *testing.T) {
	t.Parallel()

	t.Run("symlink loop", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		loop := filepath.Join(f.base, "loop")
		if err := os.Symlink(loop, loop); err != nil {
			t.Fatal(err)
		}
		f.cfg.Skills.Dirs = []string{loop}
		cat := f.load(t)
		if !hasNotice(cat, skillsDirLine(loop), "skipped") {
			t.Errorf("loop dir notice missing: %v", cat.Notices())
		}
	})

	t.Run("not a directory", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		file := filepath.Join(f.base, "plain.txt")
		if err := os.WriteFile(file, []byte("not a dir\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.cfg.Skills.Dirs = []string{file}
		cat := f.load(t)
		if !hasNotice(cat, file, "not a directory") {
			t.Errorf("notice missing: %v", cat.Notices())
		}
	})

	t.Run("inside git metadata", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		dir := filepath.Join(f.repo, ".git", "skills")
		writeSkillFile(t, filepath.Join(dir, "hidden", "SKILL.md"), "---\ndescription: hidden\n---\nHIDDEN\n")
		f.cfg.Skills.Dirs = []string{dir}
		cat := f.load(t)
		if !hasNotice(cat, dir, "resolves into git metadata or kode home") {
			t.Errorf("notice missing: %v", cat.Notices())
		}
		if slices.Contains(autoNames(cat), "hidden") {
			t.Errorf("a skill inside .git loaded: %v", autoNames(cat))
		}
	})

	t.Run("inside kode home outside its skills dir", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		dir := filepath.Join(f.home, "elsewhere")
		writeSkillFile(t, filepath.Join(dir, "hidden", "SKILL.md"), "---\ndescription: hidden\n---\nHIDDEN\n")
		f.cfg.Skills.Dirs = []string{dir}
		cat := f.load(t)
		if !hasNotice(cat, dir, "resolves into git metadata or kode home") {
			t.Errorf("notice missing: %v", cat.Notices())
		}
		if slices.Contains(autoNames(cat), "hidden") {
			t.Errorf("a skill inside kode home loaded: %v", autoNames(cat))
		}
	})

	t.Run("configured project dir in git metadata", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		writeSkillFile(t, filepath.Join(f.repo, ".git", "skills", "hidden", "SKILL.md"), "---\ndescription: hidden\n---\nHIDDEN\n")
		f.cfg.ProjectSkills.Dirs = []string{".git"}
		cat := f.load(t)
		if !hasNotice(cat, "project skills dir .git skipped") {
			t.Errorf("notice missing: %v", cat.Notices())
		}
		if slices.Contains(autoNames(cat), "hidden") {
			t.Errorf("a skill inside .git loaded: %v", autoNames(cat))
		}
	})

	t.Run("user skill file linking into git metadata", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		inside := filepath.Join(f.repo, ".git", "config")
		if err := os.WriteFile(inside, []byte("[core]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(f.home, "skills", "gitleak", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(inside, link); err != nil {
			t.Fatal(err)
		}
		cat := f.load(t)
		if !hasNotice(cat, "gitleak", "resolves outside its skills dir, into git metadata or kode home") {
			t.Errorf("notice missing: %v", cat.Notices())
		}
		if slices.Contains(autoNames(cat), "gitleak") {
			t.Errorf("a skill linking into .git loaded: %v", autoNames(cat))
		}
	})
}

// skillsDirLine is the prefix every skipped-directory notice starts with.
func skillsDirLine(dir string) string {
	return "skills dir " + dir
}

// Only the first maxSkillDirsScanned directories (user and project counted
// together) are scanned; the rest are reported and their skills do not load.
func TestSkillDirCountLimit(t *testing.T) {
	t.Parallel()

	t.Run("user dirs", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		dirs := make([]string, 33)
		for i := range dirs {
			dirs[i] = filepath.Join(f.base, fmt.Sprintf("user%02d", i))
		}
		// kode home's skills dir counts as the first of the 32.
		writeSkillFile(t, filepath.Join(dirs[30], "last", "SKILL.md"), "---\ndescription: d\n---\nBody\n")
		writeSkillFile(t, filepath.Join(dirs[31], "late", "SKILL.md"), "---\ndescription: d\n---\nBody\n")
		f.cfg.Skills.Dirs = dirs
		cat := f.load(t)
		names := autoNames(cat)
		if !slices.Contains(names, "last") || slices.Contains(names, "late") {
			t.Fatalf("AutoSummaries = %v, want last loaded and late skipped", names)
		}
		for _, skipped := range dirs[31:] {
			if !hasNotice(cat, skipped, "more than 32 skill directories configured") {
				t.Errorf("no notice for %s; notices: %v", skipped, cat.Notices())
			}
		}
	})

	t.Run("project dirs", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		// The fixture's kode home skills dir is counted first, then the default
		// project dir .kode/skills, then the configured ones in order.
		writeSkillFile(t, filepath.Join(f.repo, ".kode", "skills", "first", "SKILL.md"), "---\ndescription: d\n---\nBody\n")
		rels := make([]string, 32)
		for i := range rels {
			rels[i] = fmt.Sprintf("p%02d", i)
		}
		writeSkillFile(t, filepath.Join(f.repo, "p29", "last", "SKILL.md"), "---\ndescription: d\n---\nBody\n")
		writeSkillFile(t, filepath.Join(f.repo, "p30", "late", "SKILL.md"), "---\ndescription: d\n---\nBody\n")
		f.cfg.ProjectSkills.Dirs = rels
		cat := f.load(t)
		names := autoNames(cat)
		if !slices.Contains(names, "first") || !slices.Contains(names, "last") || slices.Contains(names, "late") {
			t.Fatalf("AutoSummaries = %v, want first and last loaded, late skipped", names)
		}
		for _, skipped := range []string{"p30", "p31"} {
			if !hasNotice(cat, skipped, "more than 32 skill directories configured") {
				t.Errorf("no notice for %s; notices: %v", skipped, cat.Notices())
			}
		}
	})
}

// Configured skills.dirs expand ~ against the user's home and treat a relative
// path as a project directory; a blank entry is ignored without a notice.
func TestSkillDirsExpandTildeAndClassifyRelativeDirs(t *testing.T) {
	t.Parallel()

	f := newSkillsFixture(t)
	userHome := filepath.Join(realPath(t, f.base), "userhome")
	writeSkillFile(t, filepath.Join(userHome, "solo", "SKILL.md"), "---\ndescription: from the home dir\n---\nSOLO\n")
	writeSkillFile(t, filepath.Join(userHome, "myskills", "tilde", "SKILL.md"), "---\ndescription: from tilde\n---\nTILDE\n")
	writeSkillFile(t, filepath.Join(f.repo, "rel-skills", "rels", "SKILL.md"), "---\ndescription: relative dir\n---\nRELS\n")
	f.cfg.Skills.Dirs = []string{"~", "~/myskills", "   ", "rel-skills"}

	ws, err := config.ResolveWorkspace(f.repo, f.home)
	if err != nil {
		t.Fatal(err)
	}
	ws.UserHomeDir = userHome
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	cat, err := slash.LoadSkillsCatalog(slash.SkillsOptions{Config: f.cfg, Workspace: ws, WorkspaceRoot: root})
	if err != nil {
		t.Fatalf("LoadSkillsCatalog: %v", err)
	}
	if got := autoNames(cat); !slices.Equal(got, []string{"rels", "solo", "tilde"}) {
		t.Fatalf("AutoSummaries = %v, want [rels solo tilde]; notices: %v", got, cat.Notices())
	}
	if len(cat.Notices()) != 0 {
		t.Errorf("notices = %v, want none (a blank dir is skipped silently)", cat.Notices())
	}
	for _, tc := range []struct {
		name    string
		project bool
	}{{"solo", false}, {"tilde", false}, {"rels", true}} {
		spec, ok := slashSpec(cat, tc.name)
		if !ok || spec.Project != tc.project {
			t.Errorf("/%s spec = (%+v, %v), want project=%v", tc.name, spec, ok, tc.project)
		}
	}
}

// Skills whose files have no usable content or name are skipped with a notice.
func TestMalformedSkillFilesAreSkipped(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("a", 65)
	cases := []struct {
		name     string
		write    func(t *testing.T, f *skillsFixture)
		lookFor  string
		wantNote string
	}{
		{
			name: "empty body",
			write: func(t *testing.T, f *skillsFixture) {
				writeSkillFile(t, filepath.Join(f.home, "skills", "empty", "SKILL.md"), "---\ndescription: d\n---\n\n   \n")
			},
			lookFor:  "empty/SKILL.md",
			wantNote: "empty body",
		},
		{
			name: "name with a dot",
			write: func(t *testing.T, f *skillsFixture) {
				writeSkillFile(t, filepath.Join(f.home, "skills", "bad.name", "SKILL.md"), "---\ndescription: d\n---\nBody\n")
			},
			lookFor:  "bad.name/SKILL.md",
			wantNote: "invalid name",
		},
		{
			name: "name starting with a dash",
			write: func(t *testing.T, f *skillsFixture) {
				writeSkillFile(t, filepath.Join(f.home, "skills", "-leading", "SKILL.md"), "---\ndescription: d\n---\nBody\n")
			},
			lookFor:  "-leading/SKILL.md",
			wantNote: "invalid name",
		},
		{
			name: "name over 64 characters",
			write: func(t *testing.T, f *skillsFixture) {
				writeSkillFile(t, filepath.Join(f.home, "skills", long, "SKILL.md"), "---\ndescription: d\n---\nBody\n")
			},
			lookFor:  long + "/SKILL.md",
			wantNote: "invalid name",
		},
		{
			name: "binary NUL byte",
			write: func(t *testing.T, f *skillsFixture) {
				writeSkillFile(t, filepath.Join(f.home, "skills", "binary", "SKILL.md"), "---\ndescription: d\n---\nBody\x00tail\n")
			},
			lookFor:  "binary/SKILL.md",
			wantNote: "binary NUL byte",
		},
		{
			name: "SKILL.md is a directory",
			write: func(t *testing.T, f *skillsFixture) {
				if err := os.MkdirAll(filepath.Join(f.home, "skills", "weird", "SKILL.md"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			lookFor:  "weird/SKILL.md",
			wantNote: "must be a regular file",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSkillsFixture(t)
			tc.write(t, f)
			cat := f.load(t)
			if !hasNotice(cat, tc.lookFor, tc.wantNote) {
				t.Errorf("notice with %q missing: %v", tc.wantNote, cat.Notices())
			}
			if names := autoNames(cat); len(names) != 0 {
				t.Errorf("AutoSummaries = %v, want nothing loaded", names)
			}
			if specs := cat.SlashSpecs(); slices.ContainsFunc(specs, func(s slash.CommandSpec) bool { return s.Name == "bad.name" || s.Name == "binary" || s.Name == "empty" }) {
				t.Errorf("a rejected skill is listed: %+v", specs)
			}
		})
	}
}

// Names and descriptions come from the body when the frontmatter leaves them
// out, and are cleaned and shortened for the one-line skill list.
func TestSkillNameAndDescriptionFallbacks(t *testing.T) {
	t.Parallel()

	t.Run("no frontmatter", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		writeSkillFile(t, filepath.Join(f.home, "skills", "plain", "SKILL.md"), "Do the thing\nmore detail\n")
		cat := f.load(t)
		sums := cat.AutoSummaries()
		if len(sums) != 1 || sums[0].Name != "plain" || sums[0].Description != "Do the thing" {
			t.Fatalf("AutoSummaries = %+v, want plain / Do the thing", sums)
		}
	})

	t.Run("description from the first body line", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		writeSkillFile(t, filepath.Join(f.home, "skills", "headed", "SKILL.md"),
			"---\nname: headed\n---\n\n# Title\n\nInstall the plugin.\n")
		cat := f.load(t)
		sums := cat.AutoSummaries()
		if len(sums) != 1 || sums[0].Description != "Install the plugin." {
			t.Fatalf("AutoSummaries = %+v, want the first body text line", sums)
		}
	})

	t.Run("no text in the body", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		writeSkillFile(t, filepath.Join(f.home, "skills", "bare", "SKILL.md"), "---\nname: bare\n---\n# Title\n```\n```\n")
		cat := f.load(t)
		sums := cat.AutoSummaries()
		if len(sums) != 1 || sums[0].Description != "Run skill /bare" {
			t.Fatalf("AutoSummaries = %+v, want the fallback description", sums)
		}
	})

}

// looseClosingTag matches a closing tag of name the way a reader might take it,
// with spaces after the slash or inside the opening bracket.
func looseClosingTag(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)<\s*/\s*` + name)
}

// Descriptions are cleaned for the one-line skill list: controls and
// invisible runes dropped, long text cut, and closing prompt tags neutralized.
func TestSkillDescriptionSanitizing(t *testing.T) {
	t.Parallel()

	t.Run("long descriptions are cut with an ellipsis", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		writeSkillFile(t, filepath.Join(f.home, "skills", "long", "SKILL.md"),
			"---\nname: long\ndescription: "+strings.Repeat("word ", 80)+"\n---\nBody\n")
		cat := f.load(t)
		sums := cat.AutoSummaries()
		if len(sums) != 1 {
			t.Fatalf("AutoSummaries = %+v", sums)
		}
		got := []rune(sums[0].Description)
		if len(got) != 240 || !strings.HasSuffix(sums[0].Description, "...") {
			t.Fatalf("description has %d runes (%q), want 240 ending in ...", len(got), sums[0].Description)
		}
	})

	t.Run("a control space becomes a space", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		writeSkillFile(t, filepath.Join(f.home, "skills", "invisible", "SKILL.md"),
			"---\nname: invisible\ndescription: \"a\\tb\"\n---\nBody\n")
		cat := f.load(t)
		sums := cat.AutoSummaries()
		if len(sums) != 1 || sums[0].Description != "a b" {
			t.Fatalf("AutoSummaries = %+v, want %q", sums, "a b")
		}
	})

	t.Run("spaced closing tags are neutralized", func(t *testing.T) {
		t.Parallel()
		f := newSkillsFixture(t)
		writeSkillFile(t, filepath.Join(f.home, "skills", "spaced", "SKILL.md"),
			"---\nname: spaced\ndescription: \"safe < /available_skills> summary\"\n---\nline </ skill> tail\n")
		cat := f.load(t)
		sums := cat.AutoSummaries()
		if len(sums) != 1 {
			t.Fatalf("AutoSummaries = %+v", sums)
		}
		desc := sums[0].Description
		if looseClosingTag("available_skills").MatchString(desc) {
			t.Errorf("description = %q, still holds a closing available_skills tag", desc)
		}
		if !strings.Contains(desc, "safe") || !strings.Contains(desc, "summary") {
			t.Errorf("description lost its words: %q", desc)
		}
		out, err := cat.NewTool().Execute(context.Background(), json.RawMessage(`{"name":"spaced"}`))
		if err != nil || out.IsError {
			t.Fatalf("skill(spaced) = (%+v, %v)", out, err)
		}
		if got := looseClosingTag("skill").FindAllStringIndex(out.Content, -1); len(got) != 1 {
			t.Errorf("body = %q, want only the wrapper's closing </skill>", out.Content)
		}
		if !strings.Contains(out.Content, "tail") || !strings.Contains(out.Content, "line") {
			t.Errorf("body lost its words: %q", out.Content)
		}
	})
}
