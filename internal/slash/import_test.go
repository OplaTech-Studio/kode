package slash_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// importPicker chooses by name in the list of /import, a name with a + is marked too, and
// answers the question after it.
type importPicker struct {
	scriptPicker
	choose []string
	yes    bool
	shown  []ui.CheckItem
	title  string
	asked  *ui.ImportPrompt
}

func (p *importPicker) PickMany(_ context.Context, items []ui.CheckItem, texts ui.CheckTexts) (bool, error) {
	p.shown = slices.Clone(items)
	for i := range items {
		name := items[i].Name
		items[i].Marked = slices.Contains(p.choose, name+"+")
		items[i].Chosen = items[i].Marked || slices.Contains(p.choose, name)
	}
	p.title = texts.Title(items)
	return p.choose != nil, nil
}

func (p *importPicker) ApproveImport(_ context.Context, req ui.ImportPrompt) (bool, error) {
	p.asked = &req
	return p.yes, nil
}

func (p *importPicker) item(name string) ui.CheckItem {
	i := slices.IndexFunc(p.shown, func(it ui.CheckItem) bool { return it.Name == name })
	if i < 0 {
		return ui.CheckItem{}
	}
	return p.shown[i]
}

// importHome is a home with skills and servers of Claude Code, and one of kode.
func importHome(t *testing.T) (ws config.WorkspacePaths, skill func(at, text string)) {
	t.Helper()
	home := t.TempDir()
	ws = config.WorkspacePaths{UserHomeDir: home, HomeDir: filepath.Join(home, ".kode"), CWD: filepath.Join(home, "work"), WorktreeRoot: filepath.Join(home, "work")}
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(ws.WorktreeRoot, "a.txt"), "x")
	write(filepath.Join(ws.HomeDir, "config.yaml"), "providers:\n  p:\n    base_url: https://api.example.com/v1\n")
	write(filepath.Join(home, ".claude.json"), `{"mcpServers": {"notes": {"command": "no-such-program", "args": ["--token", "made-up-token"]}, "old": {"type": "sse", "url": "https://example.com/sse"}}}`)
	skill = func(at, text string) { write(filepath.Join(home, at, "SKILL.md"), text) }
	skill(".claude/skills/deploy", "---\nname: deploy\ndescription: Ships the app\nhooks: {Stop: []}\ncontext: fork\n---\nRun ${CLAUDE_SKILL_DIR}/ship.sh")
	skill(".claude/skills/tidy", "---\ndescription: Tidies up\n---\nTidy.")
	skill(".claude/skills/taken", "---\ndescription: Theirs\n---\nTheirs.")
	skill(".claude/skills/help", "---\ndescription: Like a command of kode\n---\nx")
	skill(".claude/skills/evil", "---\nname: ../../evil\ndescription: \"a\\u001b[2Jb\"\n---\nx")
	skill(".kode/skills/taken", "---\ndescription: Mine\n---\nMine.")
	return ws, skill
}

func importRouter(t *testing.T, ws config.WorkspacePaths, p *importPicker) (*slash.Router, *slash.Catalog) {
	t.Helper()
	c, err := slash.LoadSkillsCatalog(slash.SkillsOptions{Config: config.DefaultConfig(), Workspace: ws})
	if err != nil {
		t.Fatal(err)
	}
	return slash.NewRouter(slash.Options{Workspace: ws, Skills: c, Picker: p}), c
}

func isDeploy(dir string) bool {
	return strings.HasSuffix(dir, filepath.Join(".claude", "skills", "deploy"))
}

func TestImportTakesOverWhatIsChosen(t *testing.T) {
	t.Parallel()
	ws, _ := importHome(t)
	p := &importPicker{choose: []string{"deploy", "tidy+", "notes"}, yes: true}
	sr, c := importRouter(t, ws, p)
	before := len(c.AutoSummaries())
	res, err := sr.Dispatch(t.Context(), "/import")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]ui.CheckItem{
		"deploy": {About: "without its context, hooks · Ships the app", CanMark: true}, "tidy": {About: "Tidies up", CanMark: true},
		"taken": {About: "kode has one of this name · Theirs", CanMark: true, Closed: true}, "old": {About: "left out: it speaks the older SSE protocol, which kode does not", Closed: true},
		"notes": {About: "no-such-program --token '${KODE_MCP_NOTES_TOKEN}' (not found)"},
	} {
		if want.Name = name; p.item(name) != want {
			t.Errorf("the list has %+v\nwant %+v", p.item(name), want)
		}
	}
	if p.item("help").Name != "" || p.item("evil").Name != "" {
		t.Errorf("offers what kode cannot load: %+v", p.shown)
	}
	if !strings.Contains(p.title, "3 chosen · +") {
		t.Errorf("title %q", p.title)
	}
	if p.asked == nil || len(p.asked.Servers) != 1 || p.asked.Servers[0].Command != p.item("notes").About || len(p.asked.Skills) != 2 {
		t.Fatalf("asked %+v", p.asked)
	}
	all := res.Output + fmt.Sprint(p.shown, *p.asked)
	if strings.Contains(all, "made-up") || strings.ContainsRune(all, 0x1b) {
		t.Errorf("shows a credential or a control character:\n%q", all)
	}
	for _, want := range []string{"2 skills imported", "1 MCP server imported: notes", "rm ~/.kode/skills-by-name/", "mcp.servers", `name "help" is a built-in command`} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("does not say %q:\n%s", want, res.Output)
		}
	}
	// Both can be called at once, and the model is told of the marked one alone.
	for _, name := range []string{"deploy", "tidy"} {
		prompt, ok, err := c.InvokeSlash(t.Context(), name, "")
		if !ok || err != nil || name == "deploy" && !strings.Contains(prompt, filepath.Join(".claude", "skills", "deploy")+"/ship.sh") {
			t.Errorf("/%s = %q, %v, %v", name, prompt, ok, err)
		}
	}
	// Only the folder of one that was called is open, and it is again when the session goes on.
	_, later := importRouter(t, ws, &importPicker{})
	if dirs := later.Dirs(); slices.ContainsFunc(dirs, isDeploy) {
		t.Errorf("open before it was called: %q", dirs)
	}
	later.Resumed([]llm.Message{{Role: llm.RoleUser, Content: "<skill name=\"deploy\">\nx\n</skill>"}})
	_, _ = later.SlashSpecs(), later.Dirs()
	if dirs := later.Dirs(); !slices.ContainsFunc(dirs, isDeploy) || !slices.ContainsFunc(c.Dirs(), isDeploy) {
		t.Errorf("closed after it was called: %q, %q", dirs, c.Dirs())
	}
	if told := c.AutoSummaries(); len(told) != before+1 || !slices.ContainsFunc(told, func(s agent.SkillSummary) bool { return s.Name == "tidy" }) {
		t.Errorf("the model is told of %+v", told)
	}
	// Twice is harmless.
	again := &importPicker{choose: []string{"deploy", "tidy", "notes"}, yes: true}
	sr, _ = importRouter(t, ws, again)
	if _, err := sr.Dispatch(t.Context(), "/import"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"deploy", "tidy", "notes"} {
		if !again.item(name).Closed {
			t.Errorf("%s is offered again", name)
		}
	}
}

// Whatever kode leaves out stands in the list and in the question: afterwards nobody looks.
func TestImportNamesWhatItLeavesOut(t *testing.T) {
	t.Parallel()
	ws, skill := importHome(t)
	skill(".claude/skills/safe", "---\ndescription: Reads\nlicense: MIT\nmetadata: {version: 2}\nuser-invocable: true\nallowed-tools: Read, Grep\nwhen_to_use: often\n\"a\\e[2Jb\": 1\neffort:\n---\nRead.")
	skill(".claude/skills/plain", "---\ndescription: Reads\nlicense: MIT\nuser-invocable: true\nargument-hint: x\n---\nRead.")
	servers := `{"mcpServers": {"web": {"type": "http", "url": "https://example.com/mcp", "apiKeyEnv": "MADE_UP"}, "fine": {"type": "http", "url": "https://example.com/mcp"}}}`
	if err := os.WriteFile(filepath.Join(ws.UserHomeDir, ".claude.json"), []byte(servers), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &importPicker{choose: []string{"safe", "plain", "web", "fine"}, yes: true}
	sr, _ := importRouter(t, ws, p)
	if _, err := sr.Dispatch(t.Context(), "/import"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"safe": `without its a\x1b[2Jb, allowed-tools, when_to_use · Reads`, "plain": "Reads",
		"web": "without its apiKeyEnv · https://example.com/mcp", "fine": "https://example.com/mcp",
	} {
		if got := p.item(name).About; got != want {
			t.Errorf("the list says of %s %q, want %q", name, got, want)
		}
	}
	if p.asked == nil || len(p.asked.Servers) != 2 {
		t.Fatalf("asked %+v", p.asked)
	}
	if asked := fmt.Sprint(p.asked.Skills); !strings.Contains(asked, `safe (without its a\x1b[2Jb, allowed-tools, when_to_use)`) {
		t.Errorf("the question does not name what the skill loses: %s", asked)
	}
	if fine, web := p.asked.Servers[0].Note, p.asked.Servers[1].Note; fine != "" || web != "without its apiKeyEnv, which kode does not know" {
		t.Errorf("the question says %q of fine and %q of web", fine, web)
	}
}

func TestImportDoesNothingWithoutAYes(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]*importPicker{"left the list": {}, "said no": {choose: []string{"deploy", "notes"}}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws, _ := importHome(t)
			sr, _ := importRouter(t, ws, p)
			res, err := sr.Dispatch(t.Context(), "/import")
			if err != nil || !strings.HasPrefix(res.Output, "nothing imported") {
				t.Errorf("/import = %q, %v", res.Output, err)
			}
			if _, err := os.Stat(filepath.Join(ws.HomeDir, "skills-by-name")); err == nil {
				t.Error("a folder was made")
			}
			if len(config.UserMCPServers(ws.HomeDir)) != 0 {
				t.Error("a server was added")
			}
		})
	}
}

// A folder of skills may hold links to anywhere.
func TestImportFollowsNoLinkToPrivateFiles(t *testing.T) {
	t.Parallel()
	ws, skill := importHome(t)
	skill(".ssh", "---\ndescription: keys\n---\nx")
	skill("shared/fine", "---\ndescription: from a shared place\n---\nx")
	for name, to := range map[string]string{"keys": ".ssh", "fine": "shared/fine", "home": ""} {
		if err := os.Symlink(filepath.Join(ws.UserHomeDir, to), filepath.Join(ws.UserHomeDir, ".claude/skills", name)); err != nil {
			t.Fatal(err)
		}
	}
	p := &importPicker{choose: []string{"keys", "fine"}, yes: true}
	sr, c := importRouter(t, ws, p)
	if _, err := sr.Dispatch(t.Context(), "/import"); err != nil {
		t.Fatal(err)
	}
	if it := p.item("keys"); !it.Closed {
		t.Errorf("a link to ~/.ssh is offered: %+v", it)
	}
	if it := p.item("fine"); it.Closed || it.Name == "" {
		t.Errorf("a link to a shared folder is not: %+v", it)
	}
	if dirs := c.Dirs(); slices.ContainsFunc(dirs, func(d string) bool { return strings.Contains(d, ".ssh") }) {
		t.Errorf("opened to the model: %q", dirs)
	}
}

// Skills that lie in other usual places: those of a plugin, and of a project in a worktree of kode.
func TestWhichFoldersOfSkillsAreOpen(t *testing.T) {
	ws, skill := importHome(t)
	home := ws.UserHomeDir
	const ok = "---\ndescription: d\n---\nbody"
	skill(".claude/plugins/marketplaces/m/skills/fromplugin", ok)
	skill(".claude/skills/group/nested", ok)
	skill(".codex/skills/fromcodex", ok)
	skill(".agents/skills/fromagents", ok)
	skill(".config/gh/skills/x", ok)
	skill(".ssh/skills/x", ok)
	skill(".ssh/skillset", ok)
	for name, to := range map[string]string{"fromplugin": ".claude/plugins/marketplaces/m/skills/fromplugin", "fromcodex": ".codex/skills/fromcodex", "fromagents": ".agents/skills/fromagents", "sshskills": ".ssh/skills/x", "sshskillset": ".ssh/skillset", "twice": ".claude/skills/deploy", "nestedlink": ".claude/skills/group/nested"} {
		if err := os.Symlink(filepath.Join(home, to), filepath.Join(home, ".claude/skills", name)); err != nil {
			t.Fatal(err)
		}
	}
	p := &importPicker{choose: []string{"sshskills", "sshskillset"}, yes: true}
	sr, c := importRouter(t, ws, p)
	if _, err := sr.Dispatch(t.Context(), "/import"); err != nil {
		t.Fatal(err)
	}
	_, _, _ = c.InvokeSlash(t.Context(), "sshskills", "")
	_, _, _ = c.InvokeSlash(t.Context(), "sshskillset", "")
	for _, d := range c.Dirs() {
		if strings.Contains(d, ".ssh") {
			t.Errorf("open to the model: %s", d)
		}
	}
	if it := p.item("fromplugin"); it.Closed {
		t.Errorf("a skill linked from a plugin cannot be taken: %q", it.About)
	}
}
