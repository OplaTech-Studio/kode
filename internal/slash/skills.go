package slash

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	maxSkillFileBytes     = 256 * 1024 // 256 KiB cap per SKILL.md
	maxSkillDirsScanned   = 32
	maxSkillEntriesPerDir = 256
	maxSkillDescRunes     = 240
	maxSkillArgHintRunes  = 64
	skillBinarySniffBytes = 8192
	// skillHeadBytes is how much of a SKILL.md a scan reads; the frontmatter must
	// close within it. The whole file is read only when the skill is invoked.
	skillHeadBytes = 8192
	skillFileName  = "SKILL.md"

	// The <available_skills> block is part of every request, so its size is
	// capped as a whole. Project skills come from an untrusted repository and
	// get a smaller share, so a cloned repository cannot crowd out user skills.
	maxAutoSkills            = 100
	maxAutoSkillBytes        = 16 << 10
	maxProjectAutoSkillBytes = 8 << 10
	maxNoticeNames           = 10

	// skillsDirSkippedNote is the note for a directory of skills that was not
	// scanned, with the reason it failed.
	skillsDirSkippedNote = "skills dir %s skipped: %v"
)

// skillArgumentsPattern matches $ARGUMENTS as a whole token, so $ARGUMENTS_DIR stays literal.
var skillArgumentsPattern = regexp.MustCompile(`\$ARGUMENTS\b`)

var (
	errTooManyEntries  = fmt.Errorf("more than %d entries", maxSkillEntriesPerDir)
	errManualOnlySkill = errors.New("manual-only skill")
)

type skillTier uint8

const (
	tierProject skillTier = iota
	tierUser
	tierBuiltin
)

type skillEntry struct {
	name                   string
	description            string
	argHint                string
	disableModelInvocation bool
	tier                   skillTier
	// For tierUser: userRootDir is the canonical directory opened via os.OpenRoot,
	// and relOSPath is relative to userRootDir.
	// For tierProject: relOSPath is relative to WorkspaceRoot (*os.Root).
	// For tierBuiltin: relOSPath is a path in builtinSkillFiles.
	userRootDir string
	relOSPath   string
	dir         string // canonical, with the files of the skill; "" when they stay closed
}

// displayPath is the SKILL.md location shown in notices: absolute for user
// skills, worktree-relative for project skills.
func (e skillEntry) displayPath() string {
	if e.tier == tierUser {
		return filepath.Join(e.userRootDir, e.relOSPath)
	}
	return e.relOSPath
}

type skillFrontmatter struct {
	Name                   string `yaml:"name"`
	Description            string `yaml:"description"`
	ArgumentHint           string `yaml:"argument-hint"`
	ArgumentHintSnake      string `yaml:"argument_hint"`
	DisableModelInvocation bool   `yaml:"disable-model-invocation"`
	DisableModelInvSnake   bool   `yaml:"disable_model_invocation"`
	DisableModelInvCamel   bool   `yaml:"disableModelInvocation"`
}

func (fm skillFrontmatter) manualOnly() bool {
	return fm.DisableModelInvocation || fm.DisableModelInvSnake || fm.DisableModelInvCamel
}

// SkillsOptions configures standalone SKILL.md discovery across user and workspace directories.
type SkillsOptions struct {
	Config        config.Config
	Workspace     config.WorkspacePaths
	WorkspaceRoot *os.Root
	// RunAsUser runs a command as the user's own shell would, outside the
	// sandbox; nil when the session has no such shell.
	RunAsUser func(ctx context.Context, command string) (tools.UserCommand, error)
}

// Catalog holds discovered standalone SKILL.md definitions for /<name> slash dispatch,
// Frozen Session Prefix Snapshot summaries, and on-demand skill(name) tool loading.
type Catalog struct {
	opts              SkillsOptions
	guards            []*pathguard.Guard
	allowedKodeSkills []string

	mu      sync.RWMutex
	byName  map[string]skillEntry
	sorted  []skillEntry
	auto    []agent.SkillSummary
	dirs    []string // replaced as a whole, never written in place
	notices []string
}

// skillScan collects one Reload's results.
type skillScan struct {
	byName  map[string]skillEntry
	private []os.FileInfo // see privateDirs
	notices []string
}

func (s *skillScan) notef(format string, args ...any) {
	s.notices = append(s.notices, fmt.Sprintf(format, args...))
}

// add registers entry unless a skill of the same name is already known. User
// dirs are scanned before project dirs, so the first one wins: an earlier dir
// over a later one, and a user skill over a project skill.
func (s *skillScan) add(entry skillEntry) {
	if existing, ok := s.byName[entry.name]; ok {
		if existing.displayPath() == entry.displayPath() { // one file, named by a link or in two dirs
			return
		}
		s.notef("skill %q: %s ignored, already defined by %s", entry.name, entry.displayPath(), existing.displayPath())
		return
	}
	s.byName[entry.name] = entry
}

// LoadSkillsCatalog discovers standalone SKILL.md files from ~/.kode/skills/,
// user config skills.dirs, ~/.agents/skills/, ./.kode/skills/, and confined project
// skills.dirs.
func LoadSkillsCatalog(opts SkillsOptions) (*Catalog, error) {
	c := &Catalog{
		opts:   opts,
		byName: make(map[string]skillEntry),
	}
	if err := c.Reload(); err != nil {
		return nil, err
	}
	return c, nil
}

// Reload refreshes discovered skills from disk (called at startup and on /clear;
// never mutates an active session's already-captured Frozen Prefix Snapshot).
func (c *Catalog) Reload() error {
	if c == nil {
		return nil
	}
	guards, allowedKodeSkills, err := buildSkillGuards(c.opts.Workspace)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.guards = guards
	c.allowedKodeSkills = allowedKodeSkills
	c.mu.Unlock()

	scan := &skillScan{byName: make(map[string]skillEntry), private: privateDirs(c.opts.Workspace)}

	// User directories (kode home and absolute global skills.dirs) are user tier
	// wherever they are, even inside the worktree (kode started in ~ or in a
	// dotfiles repository): the user named them, the repository did not.
	var userDirs []string
	var projectRelDirs []string

	if c.opts.Workspace.HomeDir != "" {
		userDirs = append(userDirs, filepath.Join(c.opts.Workspace.HomeDir, "skills"))
	}
	for _, raw := range c.opts.Config.Skills.Dirs {
		expanded := expandTilde(strings.TrimSpace(raw), c.opts.Workspace.UserHomeDir)
		if expanded == "" {
			continue
		}
		if filepath.IsAbs(expanded) {
			userDirs = append(userDirs, expanded)
		} else {
			projectRelDirs = append(projectRelDirs, expanded)
		}
	}

	if home := c.opts.Workspace.UserHomeDir; home != "" {
		dir := filepath.Join(home, sharedSkillsDir)
		shared, err := os.Stat(dir)
		named := func(d string) bool {
			info, err := os.Stat(d)
			return err == nil && os.SameFile(info, shared)
		}
		if err == nil && !slices.ContainsFunc(userDirs, named) {
			userDirs = append(userDirs, dir) // last: the user's dirs for kode win
		}
	}

	projectRelDirs = append([]string{defaultProjectSkillsDir}, projectRelDirs...)
	projectRelDirs = append(projectRelDirs, c.opts.Config.ProjectSkills.Dirs...)

	scanned := 0
	for _, dir := range userDirs {
		if scanned >= maxSkillDirsScanned {
			scan.notef("skills dir %s skipped: more than %d skill directories configured", dir, maxSkillDirsScanned)
			continue
		}
		scanned++
		c.scanUserSkillDir(dir, scan)
	}
	for _, relDir := range projectRelDirs {
		if scanned >= maxSkillDirsScanned {
			scan.notef("skills dir %s skipped: more than %d skill directories configured", relDir, maxSkillDirsScanned)
			continue
		}
		scanned++
		c.scanWorkspaceSkillDir(relDir, scan)
	}

	if err := addBuiltinSkills(scan); err != nil {
		return err
	}

	sorted := make([]skillEntry, 0, len(scan.byName))
	for _, entry := range scan.byName {
		sorted = append(sorted, entry)
	}
	slices.SortFunc(sorted, func(a, b skillEntry) int {
		return cmp.Compare(a.name, b.name)
	})
	auto := selectAutoSummaries(sorted, scan)

	c.mu.Lock()
	c.byName = scan.byName
	c.sorted = sorted
	c.auto = auto
	c.dirs = skillDirsOf(sorted)
	c.notices = scan.notices
	c.mu.Unlock()
	return nil
}

const (
	defaultProjectSkillsDir = ".kode/skills"
	// sharedSkillsDir is where agents of several makers look for the skills of the
	// user, in the home directory.
	sharedSkillsDir = ".agents/skills"
)

// selectAutoSummaries picks the skills listed in <available_skills> within the
// count and byte budgets: user skills first, then project skills, each in name
// order, so the same files always give the same, byte-identical list.
func selectAutoSummaries(sorted []skillEntry, scan *skillScan) []agent.SkillSummary {
	var out []agent.SkillSummary
	var left []string
	total, project := 0, 0
	for _, tier := range []skillTier{tierUser, tierProject} {
		for _, sk := range sorted {
			if sk.tier != tier || sk.disableModelInvocation {
				continue
			}
			// Matches the rendered "- name: description\n" line.
			n := len("- : \n") + len(sk.name) + len(sk.description)
			if len(out) >= maxAutoSkills || total+n > maxAutoSkillBytes ||
				(tier == tierProject && project+n > maxProjectAutoSkillBytes) {
				left = append(left, sk.name)
				continue
			}
			out = append(out, agent.SkillSummary{Name: sk.name, Description: sk.description})
			total += n
			if tier == tierProject {
				project += n
			}
		}
	}
	if len(left) > 0 {
		names := strings.Join(left[:min(len(left), maxNoticeNames)], ", ")
		if len(left) > maxNoticeNames {
			names += ", ..."
		}
		scan.notef("%d skills left out of the model's skill list (limit %d skills, %d KiB, project skills %d KiB); still runnable as /<name>: %s",
			len(left), maxAutoSkills, maxAutoSkillBytes>>10, maxProjectAutoSkillBytes>>10, names)
	}
	slices.SortFunc(out, func(a, b agent.SkillSummary) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// AutoSummaries returns sorted one-line summaries for skills that allow model
// invocation, capped as a whole (see selectAutoSummaries). Skills with
// disable-model-invocation: true are excluded.
func (c *Catalog) AutoSummaries() []agent.SkillSummary {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.auto)
}

// Notices returns why skills were skipped, shadowed or left out of the model's
// list during the last Reload, one line each, in discovery order. Paths in
// them come from the filesystem and must pass ui.TermSafe before printing.
func (c *Catalog) Notices() []string {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.notices)
}

// SlashSpecs returns sorted CommandSpecs for all discovered skills (including manual-only ones)
// so /help and the inline editor "/" autocomplete menu list them automatically.
// Project skills are marked so the user sees which came from the repository.
func (c *Catalog) SlashSpecs() []CommandSpec {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()

	out := make([]CommandSpec, 0, len(c.sorted))
	for _, sk := range c.sorted {
		out = append(out, CommandSpec{
			Name:        sk.name,
			ArgHint:     sk.argHint,
			Description: sk.description,
			Project:     sk.tier == tierProject,
		})
	}
	return out
}

// InvokeSlash loads and expands /<name> [args] when invoked explicitly by the user.
func (c *Catalog) InvokeSlash(ctx context.Context, name, args string) (string, bool, error) {
	if c == nil {
		return "", false, nil
	}
	key := strings.ToLower(strings.TrimSpace(name))
	c.mu.RLock()
	entry, ok := c.byName[key]
	c.mu.RUnlock()
	if !ok {
		return "", false, nil
	}
	rendered, err := c.loadAndRender(entry, args, false)
	if err != nil || entry.tier != tierBuiltin || entry.name != reviewSkill {
		return rendered, true, err
	}
	attached, err := c.pullRequest(ctx, args)
	if err != nil {
		return "", true, err
	}
	return rendered + attached, true, nil
}

// NewTool constructs the read-only skill(name, arguments?) tool that returns full
// SKILL.md instructions inside tool_result without touching read_file or mutating the prefix.
func (c *Catalog) NewTool() tools.Tool {
	return &skillTool{catalog: c}
}

type skillTool struct {
	catalog *Catalog
}

type skillToolArgs struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

func (*skillTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "skill",
		Description: "Load the full Markdown instructions of a skill listed in <available_skills> into tool_result.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {
      "type": "string",
      "description": "Skill name from <available_skills>."
    },
    "arguments": {
      "type": "string",
      "description": "Optional arguments substituted for $ARGUMENTS."
    }
  },
  "required": ["name"]
}`),
	}
}

func (*skillTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var in skillToolArgs
	_ = json.Unmarshal(raw, &in)
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return tools.RiskReadOnly, "skill"
	}
	return tools.RiskReadOnly, "skill " + name
}

func (t *skillTool) Execute(_ context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	var in skillToolArgs
	if err := json.Unmarshal(raw, &in); err != nil {
		return tools.CallOutput{
			Content: fmt.Sprintf("invalid skill arguments: %v", err),
			Summary: "invalid arguments",
			IsError: true,
		}, nil
	}
	name := strings.ToLower(strings.TrimSpace(in.Name))
	if name == "" {
		return tools.CallOutput{
			Content: "skill name is required",
			Summary: "missing name",
			IsError: true,
		}, nil
	}
	if t.catalog == nil {
		return tools.CallOutput{
			Content: fmt.Sprintf("unknown skill %q", name),
			Summary: "unknown skill",
			IsError: true,
		}, nil
	}

	t.catalog.mu.RLock()
	entry, ok := t.catalog.byName[name]
	t.catalog.mu.RUnlock()
	if !ok {
		return tools.CallOutput{
			Content: fmt.Sprintf("unknown skill %q", name),
			Summary: "unknown skill",
			IsError: true,
		}, nil
	}
	manualOnly := tools.CallOutput{
		Content: fmt.Sprintf("skill %q has disable-model-invocation enabled and may only be run manually via /%s", name, name),
		Summary: "manual-only skill",
		IsError: true,
	}
	if entry.disableModelInvocation {
		return manualOnly, nil
	}

	rendered, err := t.catalog.loadAndRender(entry, in.Arguments, true)
	if errors.Is(err, errManualOnlySkill) {
		return manualOnly, nil
	}
	if err != nil {
		return tools.CallOutput{
			Content: fmt.Sprintf("failed to load skill %q: %v", name, err),
			Summary: "skill error",
			IsError: true,
		}, nil
	}
	return tools.CallOutput{
		Content: rendered,
		Summary: "loaded " + name,
	}, nil
}

// loadAndRender reads the whole SKILL.md again, so an edit since the last scan
// applies. byModel refuses a skill whose current frontmatter is manual-only.
func (c *Catalog) loadAndRender(entry skillEntry, args string, byModel bool) (string, error) {
	rawText, _, err := c.readSkillFile(entry)
	if err != nil {
		return "", err
	}
	fm, body, err := parseSkillMarkdown(rawText)
	if err != nil {
		return "", err
	}
	if byModel && fm.manualOnly() {
		return "", errManualOnlySkill
	}
	safeBody := escapeClosingXMLTag(entry.aboutFiles(expandSkillArguments(body, args)), "skill")
	return fmt.Sprintf("<skill name=%q>\n%s\n</skill>", entry.name, safeBody), nil
}

func (c *Catalog) readSkillFile(entry skillEntry) (string, bool, error) {
	if entry.tier == tierBuiltin {
		raw, err := builtinSkillFiles.ReadFile(entry.relOSPath)
		return string(raw), false, err
	}
	if entry.tier == tierUser {
		absTarget := filepath.Join(entry.userRootDir, entry.relOSPath)
		if !c.isAllowedUserSkillFile(absTarget) {
			return "", false, errors.New("skill path resolves outside allowed skill directory")
		}
		dirRoot, err := os.OpenRoot(entry.userRootDir)
		if err != nil {
			return "", false, err
		}
		defer func() { _ = dirRoot.Close() }()
		return readBoundedSkillText(dirRoot, entry.relOSPath, maxSkillFileBytes)
	}

	if c.opts.WorkspaceRoot == nil {
		return "", false, errors.New("workspace root is not available")
	}
	if c.isWorkspacePathBlocked(entry.relOSPath) {
		return "", false, errors.New("project skill path is outside workspace confinement")
	}
	return readBoundedSkillText(c.opts.WorkspaceRoot, entry.relOSPath, maxSkillFileBytes)
}

// skillDir is one directory being scanned: root opens files, rel is the
// directory relative to root ("." for a user directory opened as its own root).
type skillDir struct {
	tier        skillTier
	root        *os.Root
	rel         string
	userRootDir string // canonical directory of root; user tier only
	display     string // directory as shown in notices
}

func (c *Catalog) scanUserSkillDir(rawDir string, scan *skillScan) {
	cleanDir := filepath.Clean(rawDir)
	canonDir, err := filepath.EvalSymlinks(cleanDir)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		scan.notef(skillsDirSkippedNote, cleanDir, err)
		return
	}
	info, err := os.Stat(canonDir)
	if err != nil || !info.IsDir() {
		scan.notef("skills dir %s skipped: not a directory", cleanDir)
		return
	}
	if !c.isAllowedUserSkillRoot(canonDir) {
		scan.notef("skills dir %s skipped: resolves into git metadata or kode home", cleanDir)
		return
	}

	dirRoot, err := os.OpenRoot(canonDir)
	if err != nil {
		scan.notef(skillsDirSkippedNote, cleanDir, err)
		return
	}
	defer func() { _ = dirRoot.Close() }()

	c.scanSkillDir(skillDir{
		tier:        tierUser,
		root:        dirRoot,
		rel:         ".",
		userRootDir: canonDir,
		display:     canonDir,
	}, filepath.Base(canonDir), scan)
}

func (c *Catalog) scanWorkspaceSkillDir(rawRelDir string, scan *skillScan) {
	if c.opts.WorkspaceRoot == nil {
		return
	}
	// The default dir is nobody's configuration, so a blocked one (a worktree
	// that contains kode home) is not worth a notice.
	configured := rawRelDir != defaultProjectSkillsDir
	trimmed := strings.TrimSpace(rawRelDir)
	cleanSlash := path.Clean(filepath.ToSlash(trimmed))
	if trimmed == "" || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "~") ||
		cleanSlash == "." || cleanSlash == ".." || strings.HasPrefix(cleanSlash, "../") {
		scan.notef("project skills dir %q skipped: must be a relative path inside the worktree", rawRelDir)
		return
	}
	relDirOS := filepath.FromSlash(cleanSlash)
	if c.isWorkspacePathBlocked(relDirOS) {
		if configured {
			scan.notef("project skills dir %s skipped: resolves outside the worktree, into git metadata or kode home", relDirOS)
		}
		return
	}
	c.scanSkillDir(skillDir{
		tier:    tierProject,
		root:    c.opts.WorkspaceRoot,
		rel:     relDirOS,
		display: relDirOS,
	}, path.Base(cleanSlash), scan)
}

// scanSkillDir registers <dir>/SKILL.md and <dir>/<name>/SKILL.md. The listing
// is read and sorted before anything is registered, so the result does not
// depend on the filesystem's entry order.
func (c *Catalog) scanSkillDir(d skillDir, fallbackName string, scan *skillScan) {
	names, err := listSkillDir(d.root, d.rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case err != nil:
		scan.notef(skillsDirSkippedNote, d.display, err)
		return
	}
	c.tryRegisterSkill(d, filepath.Join(d.rel, skillFileName), fallbackName, scan)
	for _, name := range names {
		if d.tier != tierUser || !c.scanLinkedSkill(d, name, scan) {
			c.tryRegisterSkill(d, filepath.Join(d.rel, name, skillFileName), name, scan)
		}
	}
}

// scanLinkedSkill registers a skill whose directory the user has linked from
// another place, such as the one where several agents share theirs. A link in a
// repository is nobody's word for what it leads to, and d.root refuses it.
func (c *Catalog) scanLinkedSkill(d skillDir, name string, scan *skillScan) (linked bool) {
	at := filepath.Join(d.userRootDir, name)
	target, err := filepath.EvalSymlinks(at)
	if err != nil || target == at {
		return false
	}
	root, err := os.OpenRoot(target)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	c.tryRegisterSkill(skillDir{tier: tierUser, root: root, userRootDir: target}, skillFileName, name, scan)
	return true
}

// listSkillDir returns the sorted, non-hidden entry names of a skill directory.
// A directory with more than maxSkillEntriesPerDir entries is rejected whole:
// which subset a partial read returns depends on the filesystem, so it would
// differ between machines.
func listSkillDir(root *os.Root, rel string) ([]string, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(maxSkillEntriesPerDir + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxSkillEntriesPerDir {
		return nil, errTooManyEntries
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		// Skills are directories (or links to them); plain files such as
		// a README next to them are not skills and need no notice.
		if !strings.HasPrefix(e.Name(), ".") && !e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

func (c *Catalog) tryRegisterSkill(d skillDir, relOS, defaultName string, scan *skillScan) {
	entry := skillEntry{tier: d.tier, userRootDir: d.userRootDir, relOSPath: relOS}
	display := entry.displayPath()
	var allowed bool
	if d.tier == tierUser {
		allowed = c.isAllowedUserSkillFile(display)
	} else {
		allowed = !c.isWorkspacePathBlocked(relOS)
	}
	if !allowed {
		scan.notef("skill %s skipped: resolves outside its skills dir, into git metadata or kode home", display)
		return
	}
	head, truncated, err := readBoundedSkillText(d.root, relOS, skillHeadBytes)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return
	}
	if err != nil {
		scan.notef("skill %s skipped: %v", display, err)
		return
	}
	if err := fillSkillEntry(&entry, head, truncated, defaultName); err != nil {
		scan.notef("skill %s skipped: %v", display, err)
		return
	}
	if entry.dir, err = scan.openDir(filepath.Join(d.root.Name(), relOS)); err != nil {
		scan.notef("the other files of skill %s cannot be read: %v", display, err)
	}
	scan.add(entry)
}

// fillSkillEntry parses the scanned head of a SKILL.md into entry. truncated
// reports that head is only the start of a larger file.
func fillSkillEntry(entry *skillEntry, head string, truncated bool, fallbackName string) error {
	if truncated {
		// Drop a partial last line: a fence or rune cut in half must not count.
		head = head[:strings.LastIndexByte(head, '\n')+1]
	}
	fm, body, err := parseSkillMarkdown(head)
	if errors.Is(err, textutil.ErrFrontmatterNotEnded) && truncated {
		return fmt.Errorf("frontmatter does not close within the first %d KiB", skillHeadBytes>>10)
	}
	if err != nil {
		return err
	}
	if !truncated && strings.TrimSpace(body) == "" {
		return errors.New("empty body")
	}

	name := strings.ToLower(strings.TrimSpace(fm.Name))
	if name == "" {
		name = strings.ToLower(strings.TrimSpace(fallbackName))
	}
	if !isValidSkillName(name) {
		return fmt.Errorf("invalid name %q (use a-z, 0-9, - and _, at most 64 characters)", name)
	}
	if IsBuiltin(name) {
		return fmt.Errorf("name %q is a built-in command", name)
	}

	desc := sanitizeSingleLine(fm.Description, maxSkillDescRunes)
	if desc == "" {
		desc = extractFallbackDescription(body, maxSkillDescRunes)
	}
	if desc == "" {
		desc = "Run skill /" + name
	}
	desc = escapeClosingXMLTag(desc, "available_skills")

	argHintRaw := fm.ArgumentHint
	if strings.TrimSpace(argHintRaw) == "" {
		argHintRaw = fm.ArgumentHintSnake
	}

	entry.name = name
	entry.description = desc
	entry.argHint = sanitizeSingleLine(argHintRaw, maxSkillArgHintRunes)
	entry.disableModelInvocation = fm.manualOnly()
	return nil
}

// parseSkillMarkdown splits a SKILL.md into frontmatter and body. It fails
// closed: once the first non-blank line is a --- fence, a missing closing
// fence or invalid YAML rejects the skill instead of turning the frontmatter
// (and its disable-model-invocation flag) into body text. A leading UTF-8 BOM
// and trailing whitespace or CR on fence lines are ignored.
func parseSkillMarkdown(raw string) (skillFrontmatter, string, error) {
	block, body, err := textutil.CutFrontmatter(raw)
	switch {
	case errors.Is(err, textutil.ErrNoFrontmatter):
		return skillFrontmatter{}, strings.TrimSpace(body), nil
	case err != nil:
		return skillFrontmatter{}, "", err
	}
	var fm skillFrontmatter
	if err := yaml.Unmarshal([]byte(block), &fm); err != nil {
		return skillFrontmatter{}, "", fmt.Errorf("frontmatter: %w", err)
	}
	return fm, strings.TrimSpace(body), nil
}

// expandSkillArguments substitutes only $ARGUMENTS (never ${CLAUDE_PLUGIN_ROOT} or OS env vars).
func expandSkillArguments(body, args string) string {
	trimmedArgs := strings.TrimSpace(args)
	if skillArgumentsPattern.MatchString(body) {
		return strings.TrimSpace(skillArgumentsPattern.ReplaceAllLiteralString(body, trimmedArgs))
	}
	if trimmedArgs == "" {
		return strings.TrimSpace(body)
	}
	return strings.TrimSpace(body) + "\n\nArguments: " + trimmedArgs
}

// readBoundedSkillText reads at most limit bytes of a SKILL.md; truncated
// reports that the file is longer than that.
func readBoundedSkillText(root *os.Root, relOS string, limit int64) (string, bool, error) {
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, errors.New("SKILL.md must be a regular file")
	}
	if info.Size() == 0 || info.Size() > maxSkillFileBytes {
		return "", false, fmt.Errorf("SKILL.md size %d outside (0, %d]", info.Size(), maxSkillFileBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", false, err
	}
	truncated := int64(len(raw)) > limit
	if truncated && limit >= maxSkillFileBytes {
		return "", false, errors.New("SKILL.md exceeds 256 KiB cap")
	}
	if truncated {
		raw = raw[:limit]
	}
	if bytes.IndexByte(raw[:min(len(raw), skillBinarySniffBytes)], 0) >= 0 {
		return "", false, errors.New("SKILL.md contains binary NUL byte")
	}
	return string(raw), truncated, nil
}

func buildSkillGuards(ws config.WorkspacePaths) ([]*pathguard.Guard, []string, error) {
	if ws.WorktreeRoot == "" {
		return nil, nil, nil
	}
	guards, err := pathguard.NewGuards(ws.WorktreeRoot, ws.HomeDir, ws.UserHomeDir)
	if err != nil {
		return nil, nil, err
	}
	var allowed []string
	if ws.HomeDir != "" {
		allowed = append(allowed, canonicalOrClean(filepath.Join(ws.HomeDir, "skills")))
	}
	if ws.UserHomeDir != "" {
		allowed = append(allowed, canonicalOrClean(filepath.Join(ws.UserHomeDir, ".kode", "skills")))
	}
	return guards, allowed, nil
}

func (c *Catalog) isWorkspacePathBlocked(relOS string) bool {
	c.mu.RLock()
	guards := c.guards
	c.mu.RUnlock()
	return pathguard.CheckAll(guards, relOS) != nil
}

func (c *Catalog) isAllowedUserSkillRoot(canonDir string) bool {
	c.mu.RLock()
	guards := c.guards
	allowed := c.allowedKodeSkills
	c.mu.RUnlock()
	for _, g := range guards {
		loc, err := g.Locate(canonDir)
		if err != nil || loc.InGitMetadata {
			return false
		}
		if loc.InKodeHome && !isInsideAnyDir(allowed, loc.Abs) {
			return false
		}
	}
	return true
}

func (c *Catalog) isAllowedUserSkillFile(absPath string) bool {
	c.mu.RLock()
	guards := c.guards
	allowed := c.allowedKodeSkills
	c.mu.RUnlock()
	for _, g := range guards {
		loc, err := g.Locate(absPath)
		if err != nil || loc.InGitMetadata {
			return false
		}
		if loc.InKodeHome && !isInsideAnyDir(allowed, loc.Abs) {
			return false
		}
	}
	return true
}

func isInsideAnyDir(allowedDirs []string, absResolved string) bool {
	return slices.ContainsFunc(allowedDirs, func(dir string) bool { return pathguard.LexicallyWithin(dir, absResolved) })
}

func canonicalOrClean(p string) string {
	s := filepath.Clean(p)
	for rest := ""; ; {
		if resolved, err := filepath.EvalSymlinks(s); err == nil {
			if rest == "" {
				return resolved
			}
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(s)
		if parent == s {
			if rest == "" {
				return s
			}
			return filepath.Join(s, rest)
		}
		if rest == "" {
			rest = filepath.Base(s)
		} else {
			rest = filepath.Join(filepath.Base(s), rest)
		}
		s = parent
	}
}

func expandTilde(p, userHome string) string {
	if p == "~" && userHome != "" {
		return userHome
	}
	if strings.HasPrefix(p, "~/") && userHome != "" {
		return filepath.Join(userHome, p[2:])
	}
	return p
}

func isValidSkillName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if i == 0 && !isAlphaNum {
			return false
		}
		if !isAlphaNum && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

func extractFallbackDescription(body string, maxRunes int) string {
	for line := range strings.SplitSeq(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "```") {
			continue
		}
		return sanitizeSingleLine(trimmed, maxRunes)
	}
	return ""
}

func sanitizeSingleLine(s string, maxRunes int) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range s {
		if isBidiOrControlRune(r) {
			if unicode.IsSpace(r) && !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	runes := []rune(cleaned)
	if maxRunes > 3 && len(runes) > maxRunes {
		return string(runes[:maxRunes-3]) + "..."
	}
	return cleaned
}

// isBidiOrControlRune reports runes a user cannot see in /help but a model
// still reads: C0/C1 controls, format characters (bidi controls, zero-width
// characters, BOM, soft hyphen) and the Unicode tag block.
func isBidiOrControlRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || (r >= 0xE0000 && r <= 0xE007F)
}

// escapeClosingXMLTag neutralizes any case-insensitive closing "</tagName" sequence
// so untrusted skill metadata or body text cannot break out of prompt XML fences.
func escapeClosingXMLTag(text, tagName string) string {
	lowerTag := strings.ToLower(tagName)
	var b strings.Builder
	b.Grow(len(text))

	for i := 0; i < len(text); {
		if text[i] != '<' {
			b.WriteByte(text[i])
			i++
			continue
		}
		j := i + 1
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j < len(text) && text[j] == '/' {
			k := j + 1
			for k < len(text) && (text[k] == ' ' || text[k] == '\t') {
				k++
			}
			if k+len(lowerTag) <= len(text) && strings.EqualFold(text[k:k+len(lowerTag)], lowerTag) {
				b.WriteString(`<\/`)
				b.WriteString(text[j+1 : k+len(lowerTag)])
				i = k + len(lowerTag)
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	return b.String()
}
