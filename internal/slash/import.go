package slash

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Importer shows what can be taken over from another agent and asks about it
// (implemented by *ui.Prompter).
type Importer interface {
	PickMany(ctx context.Context, items []ui.CheckItem, texts ui.CheckTexts) (ok bool, err error)
	ApproveImport(ctx context.Context, req ui.ImportPrompt) (bool, error)
}

// foreignSkillsDir and foreignServersFile are where Claude Code has the skills and the MCP
// servers of its user, in the home directory. kode only reads there.
const (
	foreignSkillsDir   = ".claude/skills"
	foreignServersFile = ".claude.json"
)

// HasForeignHome reports whether the user has worked with that agent here.
func HasForeignHome(userHome string) bool {
	_, err := os.Stat(filepath.Join(userHome, filepath.Dir(foreignSkillsDir)))
	return userHome != "" && err == nil
}

// foreign is what /import has found. Each item of its list has the skill or the server of
// the same place, and the other is nil.
type foreign struct {
	items   []ui.CheckItem
	skills  []*skillEntry
	servers []*config.ForeignServer
	notes   []string
}

func (f *foreign) add(item ui.CheckItem, skill *skillEntry, server *config.ForeignServer) {
	f.items, f.skills, f.servers = append(f.items, item), append(f.skills, skill), append(f.servers, server)
}

// handleImport is /import: the user chooses among the skills and MCP servers that they have
// in Claude Code, and those work in kode too.
func (r *Router) handleImport(ctx context.Context, args string) (string, error) {
	ask, can := r.opts.Picker.(Importer)
	if !can || !r.canPick() || r.opts.Skills == nil {
		return "", errors.New("/import needs a terminal")
	}
	if strings.TrimSpace(args) != "" {
		return "", errors.New("usage: /import shows the skills and MCP servers of Claude Code to choose from")
	}
	found := &foreign{}
	r.findForeignSkills(found)
	r.findForeignServers(found)
	if len(found.items) == 0 {
		return strings.Join(append([]string{"nothing to import: no skills in ~/" + foreignSkillsDir + " and no MCP servers in ~/" + foreignServersFile}, found.notes...), "\n"), nil
	}
	ok, err := ask.PickMany(ctx, found.items, ui.CheckTexts{Title: importTitle, Mark: "tells the model of it", MarkedNote: "the model knows it"})
	if errors.Is(err, ui.ErrInputInterrupted) || err == nil && (!ok || !slices.ContainsFunc(found.items, func(it ui.CheckItem) bool { return it.Chosen })) {
		return strings.Join(append([]string{"nothing imported"}, found.notes...), "\n"), nil
	}
	if err != nil {
		return "", err
	}
	yes, err := ask.ApproveImport(ctx, r.importPrompt(found))
	if errors.Is(err, ui.ErrInputInterrupted) || err == nil && !yes {
		return "nothing imported", nil
	}
	if err != nil {
		return "", err
	}
	return r.takeOver(found)
}

// importTokens is about what the marked skills add to each request.
func importTokens(items []ui.CheckItem) (n int) {
	for _, it := range items {
		if it.Marked {
			n += len("- : \n") + len(it.Name) + min(len(it.About), maxSkillDescRunes)
		}
	}
	return (n + 3) / 4
}

func importTitle(items []ui.CheckItem) string {
	chosen := 0
	for _, it := range items {
		if it.Chosen {
			chosen++
		}
	}
	title := fmt.Sprintf("Import from Claude Code · %d chosen", chosen)
	if n := importTokens(items); n > 0 {
		title += fmt.Sprintf(" · +%d tokens in each request", n)
	}
	return title
}

// findForeignSkills lists the skills, through the eyes of the catalog: what it would not
// load is not offered.
func (r *Router) findForeignSkills(f *foreign) {
	c := r.opts.Skills
	dir := filepath.Join(c.opts.Workspace.UserHomeDir, filepath.FromSlash(foreignSkillsDir))
	scan := &skillScan{byName: map[string]skillEntry{}}
	scan.privateDirs(c.opts.Workspace)
	c.scanUserSkillDir(dir, false, maxSkillsByName, scan)
	for _, note := range scan.notices {
		f.notes = append(f.notes, ui.TermSafe(strings.ReplaceAll(note, dir+string(filepath.Separator), "")))
	}
	if len(scan.byName) == 0 {
		return
	}
	f.add(ui.CheckItem{Name: "Skills", About: "called with /name; the model is not told of them", Heading: true}, nil, nil)
	names := make([]string, 0, len(scan.byName))
	for name := range scan.byName {
		names = append(names, name)
	}
	slices.Sort(names)
	c.readLate()
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, name := range names {
		entry := scan.byName[name]
		item := ui.CheckItem{Name: name, About: entry.description, CanMark: !entry.disableModelInvocation}
		if without := c.foreignParts(entry); without != "" {
			item.About = withoutIts + without + afterWithout + item.About
		}
		if _, has := c.byName[name]; has {
			item.Closed, item.About = true, "kode has one of this name · "+item.About
		} else if entry.dir == "" {
			item.Closed, item.About = true, "private files lie in its folder"
		}
		f.add(item, &entry, nil)
	}
}

// withoutIts stands before what kode leaves out of a skill or a server, and afterWithout
// between that and what it is.
const (
	withoutIts   = "without its "
	afterWithout = " · "
)

// quietKeys are parts of a SKILL.md that say something about it and change nothing in how
// Claude Code runs it.
var quietKeys = []string{"author", "compatibility", "license", "metadata", "tags", "version"}

// foreignParts names what the head of entry says and kode does not do, whatever it is: a
// list of what is known to be lost would be silent about what comes next.
func (c *Catalog) foreignParts(entry skillEntry) string {
	head, err := c.readSkillFile(entry)
	if err != nil {
		return ""
	}
	front, _, err := textutil.CutFrontmatter(head)
	var keys map[string]any
	if err != nil || yaml.Unmarshal([]byte(front), &keys) != nil {
		return ""
	}
	known := reflect.VisibleFields(reflect.TypeFor[skillFrontmatter]())
	maps.DeleteFunc(keys, func(key string, value any) bool {
		return value == nil || key == "user-invocable" && value == true || slices.Contains(quietKeys, key) ||
			slices.ContainsFunc(known, func(f reflect.StructField) bool { return f.Tag.Get("yaml") == key })
	})
	return ui.TermSafe(strings.Join(slices.Sorted(maps.Keys(keys)), ", "))
}

func looksLikeKey(text string) bool { return memory.ScrubSecretTokens(text) != text }

func (r *Router) findForeignServers(f *foreign) {
	ws := r.opts.Workspace
	path := filepath.Join(ws.UserHomeDir, foreignServersFile)
	servers, err := config.ReadForeignServers(path, slices.Compact([]string{ws.CWD, ws.WorktreeRoot}), ws.HomeDir, looksLikeKey)
	if err != nil {
		f.notes = append(f.notes, "its MCP servers cannot be read: "+ui.TermSafe(err.Error()))
		return
	}
	if len(servers) == 0 {
		return
	}
	has := config.UserMCPServers(ws.HomeDir)
	f.add(ui.CheckItem{Name: "MCP servers", About: "keys go to ~/.kode/.env and are never shown", Heading: true}, nil, nil)
	for i := range servers {
		s := &servers[i]
		item := ui.CheckItem{Name: ui.TermSafe(s.Name), Closed: s.Why != ""}
		switch {
		case s.Why != "":
			item.About = "left out: " + s.Why
		case slices.ContainsFunc(has, func(name string) bool { return strings.EqualFold(name, s.Name) }):
			item.Closed, item.About = true, "kode has one of this name"
		default:
			shown := mcp.Describe(ws, s.Name, s.Entry)
			item.About = shown.Command + shown.URL
			if s.Here {
				item.About = "of this folder · " + item.About
			}
			if len(s.Without) > 0 {
				item.About = withoutIts + ui.TermSafe(strings.Join(s.Without, ", ")) + afterWithout + item.About
			}
		}
		f.add(item, nil, s)
	}
}

// chosenSkills are the names of the chosen skills that are marked, or are not, with what
// kode leaves out of them.
func (f *foreign) chosenSkills(marked bool) (names []string) {
	for i, it := range f.items {
		if it.Chosen && f.skills[i] != nil && it.Marked == marked {
			name := it.Name
			if without, _, _ := strings.Cut(it.About, afterWithout); strings.HasPrefix(without, withoutIts) {
				name += " (" + without + ")"
			}
			names = append(names, name)
		}
	}
	return names
}

func (r *Router) importPrompt(f *foreign) ui.ImportPrompt {
	var req ui.ImportPrompt
	if names := f.chosenSkills(false); len(names) > 0 {
		req.Skills = append(req.Skills, fmt.Sprintf("%d %s for you to call with /name: %s", len(names), textutil.Plural(len(names), "skill", "skills"), strings.Join(names, ", ")))
	}
	if names := f.chosenSkills(true); len(names) > 0 {
		req.Skills = append(req.Skills, fmt.Sprintf("%d that the model knows too, for about %d tokens in each request: %s", len(names), importTokens(f.items), strings.Join(names, ", ")))
	}
	for i, it := range f.items {
		if s := f.servers[i]; it.Chosen && s != nil {
			shown := ui.ImportServer{MCPServerPrompt: mcp.Describe(r.opts.Workspace, s.Name, s.Entry)}
			shown.Env, shown.Headers = s.Shown()
			var notes []string
			if len(s.Without) > 0 {
				notes = append(notes, withoutIts+ui.TermSafe(strings.Join(s.Without, ", "))+", which kode does not know")
			}
			if s.Here {
				notes = append(notes, "it is set for this folder there; kode starts it in every folder")
			}
			shown.Note = strings.Join(notes, "; ")
			req.Servers = append(req.Servers, shown)
		}
	}
	if len(req.Skills) > 0 {
		req.Notes = append(req.Notes, "The skills stay where they are: kode gets a link to each folder, so a change there counts here, too.")
	}
	if len(req.Servers) > 0 {
		req.Notes = append(req.Notes, "kode starts these servers from its next session on. Each call of their tools goes through its permission checks.")
	}
	return req
}

// takeOver does what was agreed to, and says what it did and how to undo it.
func (r *Router) takeOver(f *foreign) (string, error) {
	home := r.opts.Workspace.HomeDir
	var said []string
	linked, failed := 0, []string(nil)
	room, left := map[string]int{skillsByNameDir: maxSkillsByName, skillsDir: maxSkillEntriesPerDir}, map[string]int{}
	for dir := range room {
		there, _ := os.ReadDir(filepath.Join(home, dir)) // none when it does not exist yet
		left[dir] = room[dir] - len(there)
	}
	for i, it := range f.items {
		if !it.Chosen || f.skills[i] == nil {
			continue
		}
		dir := skillsByNameDir
		if it.Marked {
			dir = skillsDir
		}
		if left[dir] <= 0 { // with one more, none of them would load
			failed = append(failed, fmt.Sprintf("%s: ~/.kode/%s holds no more than %d", it.Name, dir, room[dir]))
			continue
		}
		left[dir]--
		if err := linkSkill(filepath.Join(home, dir), it.Name, f.skills[i].dir); err != nil {
			failed = append(failed, it.Name+": "+err.Error())
			continue
		}
		linked++
	}
	if linked > 0 {
		said = append(said, fmt.Sprintf("%d %s imported; / lists them", linked, textutil.Plural(linked, "skill", "skills")))
		if len(f.chosenSkills(true)) > 0 {
			said = append(said, "the model knows the marked ones from /clear or the next session on")
		}
		said = append(said, "to take one away: rm ~/.kode/"+skillsByNameDir+"/<name>, or ~/.kode/"+skillsDir+"/<name> for a marked one; its folder stays")
		if err := r.opts.Skills.Reload(); err != nil {
			failed = append(failed, err.Error())
		}
	}
	var servers []config.ForeignServer
	for i, it := range f.items {
		if it.Chosen && f.servers[i] != nil {
			servers = append(servers, *f.servers[i])
		}
	}
	if len(servers) > 0 {
		added, err := config.SaveForeignServers(home, servers)
		if err != nil {
			failed = append(failed, "the MCP servers are not imported: "+err.Error())
		}
		if len(added) > 0 {
			said = append(said, fmt.Sprintf("%d MCP %s imported: %s", len(added), textutil.Plural(len(added), "server", "servers"), strings.Join(added, ", ")),
				"kode starts them from its next session on: /quit, then kode -c goes on here; /mcp shows them",
				"to take one away: delete it under mcp.servers in ~/.kode/config.yaml, and its KODE_MCP_ lines in ~/.kode/.env")
		}
	}
	for _, why := range failed {
		said = append(said, "not done · "+why)
	}
	return ui.TermSafe(strings.Join(append(said, f.notes...), "\n")), nil
}

// linkSkill makes the folder a skill of kode under name. One that is there stays as it is.
func linkSkill(dir, name, folder string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	err := os.Symlink(folder, filepath.Join(dir, name))
	if errors.Is(err, fs.ErrExist) {
		return errors.New("kode has one of this name already")
	}
	return err
}
