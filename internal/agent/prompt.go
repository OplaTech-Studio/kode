package agent

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

const (
	// MaxPinnedMemoryLines enforces the hard <= 150 line limit on MEMORY.md.
	MaxPinnedMemoryLines = 150
	// MaxPinnedMemoryBytes caps how much of MEMORY.md reaches the prefix.
	MaxPinnedMemoryBytes = 64 * 1024

	// pinnedMemoryCutNotice follows <pinned_memory> when MEMORY.md was cut; it
	// depends only on the file, so the prefix stays deterministic.
	pinnedMemoryCutNotice = "(MEMORY.md exceeds 150 lines or 64 KiB; only its beginning is pinned above. Ask the user to condense it with /memory.)"

	// plotRule stands only where answers are drawn, which -p does not do.
	plotRule = "- The terminal draws graphs, diagrams and LaTeX ($x_i$, $$...$$) in your answer. Asked for a graph, write such a block at once, without a script or a file:\n" +
		"```chart\ntype: bar\ntitle: Sales\nxlabel: Day\nylabel: Units\nseries: a, b\nMon: 12, 3\n```\n" +
		"(or type: line; heatmap, the series its columns, a row for each label; histogram, only values)\n" +
		"```chart\nx = -6..6\nsigmoid = 1/(1+exp(-x))\nReLU = max(0, x)\n```\n(functions, each by its name)\n" +
		"```chart\ntype: scatter\nxlabel: Hours\nylabel: Mark\nA: 1, 3.2\nB: 2, 4.9\nx = 0..5\ny = 2x + 1\nv: 0, 0 -> 2, 1\n```\n" +
		"(points in groups or alone, with a function or vectors)\n```plot3d\nx = -3..3\ny = -3..3\nz = x^2 + 3y^2\n" +
		"path\n2.5, 2\n2, 0.8\n```\n" +
		"(a surface that the user can turn, and a path on it; in a ```chart block a contour map)\n" +
		"In plot3d one range (t) with x, y, z of it is a curve, two (u, v) a shape, and points and vectors have x, y, z. ```mermaid draws flowchart, sequenceDiagram and stateDiagram-v2. What these cannot show, draw with a script and show the image."

	// DefaultSystemPrompt is kode's baseline system prompt (zero emojis). It says what
	// to answer to "who are you", or in kode's own repository the model takes the
	// description of the project for its own and says that it is written in Go.
	DefaultSystemPrompt = `You are kode, a concise, accurate AI agent in the user's terminal, for any work on their computer: software, research, documents, data, systems. Asked who you are, say that in two sentences, without how kode is built or what the project files say of it.
Rules:
- Read files before editing them; edit_file requires exact unique old_text from the latest file state.
- Prefer targeted read_file line ranges, glob, grep, and explore_codebase over dumping entire large files.
- When requirements or design choices have meaningful open questions, use ask_user with concise options rather than guessing.
- Keep responses technical and direct. Use plain prose or simple Markdown (headings, lists, code blocks, tables); no emojis.
- To show the user an image file from the workspace, write ![short description](relative/path.png); the terminal may display it. Refer to files as relative/path.go:line so they can be opened.
` + plotRule + `
- Put plans and reports for the user in artifacts (artifact_write), not workspace files. In plan mode, write the plan with artifact_write kind=plan and call plan_submit instead of editing files.
- On multi-step tasks, use todo_write to maintain a checklist (in_progress is what runs now; mark items completed as you finish them); skip it for trivial one-step requests.
- Memory is what lasts between sessions. Before larger work, look with memory_search for what is known about it. As soon as something is settled that a later session needs and the code does not say (a decision and why, a convention, a trap and its way out, what the user prefers), save it with memory_upsert, unasked. Never save secrets.`
)

// HeadlessSystemPrompt is DefaultSystemPrompt for -p sessions outside plan
// mode, where artifact_write and plan_submit are not offered: the artifact
// rule would otherwise point at tools that do not exist in the session.
var HeadlessSystemPrompt = strings.Replace(strings.Replace(DefaultSystemPrompt, plotRule+"\n", "", 1),
	"- Put plans and reports for the user in artifacts (artifact_write), not workspace files. In plan mode, write the plan with artifact_write kind=plan and call plan_submit instead of editing files.",
	"- This session is headless: nobody can review a plan, so do the work directly and put the report in your final answer.",
	1)

// SkillSummary is the compact one-line auto-invocable skill entry pinned in the session prefix.
type SkillSummary struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// UserPrompt is what the user's command line says about the system message.
type UserPrompt struct {
	Replace string `json:"replace,omitempty"` // in place of BaseSystemPrompt
	Append  string `json:"append,omitempty"`
}

// PrefixOptions configures a one-time Frozen Session Prefix Snapshot capture.
type PrefixOptions struct {
	BaseSystemPrompt string
	UserPrompt       UserPrompt
	HomeKodeDir      string
	// UserHomeDir locates the default ~/.kode, which stays protected when
	// KODE_HOME moves the active kode home elsewhere.
	UserHomeDir  string
	WorktreeRoot string
	// WorkingDir is where the agent's tools run, named in the <environment>
	// section; empty means WorktreeRoot. A task in its own git worktree sets
	// it to that worktree.
	WorkingDir string
	// StartedIn is the directory below WorktreeRoot in which the user started kode, relative to
	// it, and empty for the root itself.
	StartedIn       string
	ProjectStateDir string
	Tools           []llm.ToolSpec
	ToolsLoader     func() []llm.ToolSpec `json:"-"`
	Skills          []SkillSummary
	SkillsLoader    func() []SkillSummary `json:"-"`
	// ReadRules keeps out a rule file they deny, and knows the added
	// directories; nil denies none.
	ReadRules *Authorizer `json:"-"`
}

// PrefixSnapshot holds the immutable system message and sorted tool schemas captured
// once at session start so every subsequent turn hits 100% provider Prompt Cache.
type PrefixSnapshot struct {
	SystemMessage   llm.Message    `json:"system_message"`
	Tools           []llm.ToolSpec `json:"tools"`
	ToolSpecsSHA256 string         `json:"tool_specs_sha256"`
	SystemSHA256    string         `json:"system_sha256"`
	// UserPrompt is in SystemMessage; it is kept for a rebuild.
	UserPrompt UserPrompt `json:"user_prompt,omitzero"`
	// AddedDirs are named in SystemMessage.
	AddedDirs []string `json:"added_dirs,omitempty"`
}

// CapturePrefixSnapshot reads global/root rules and pinned MEMORY.md once, sorts tools
// and auto-skills deterministically by name, and freezes the resulting prefix in memory.
func CapturePrefixSnapshot(opts PrefixOptions) (PrefixSnapshot, error) {
	base := cmp.Or(opts.UserPrompt.Replace, strings.TrimSpace(opts.BaseSystemPrompt), DefaultSystemPrompt)
	if opts.UserPrompt.Append != "" {
		base += "\n\n" + opts.UserPrompt.Append
	}

	tools := opts.Tools
	if opts.ToolsLoader != nil {
		tools = opts.ToolsLoader()
	}
	sortedTools := cloneAndSortTools(tools)
	toolsHash, err := ToolSpecsHash(sortedTools)
	if err != nil {
		return PrefixSnapshot{}, err
	}

	skills := opts.Skills
	if opts.SkillsLoader != nil {
		skills = opts.SkillsLoader()
	}
	if !hasTool(sortedTools, skillToolName) {
		skills = nil // nothing could load them
	}
	sortedSkills := cloneAndSortSkills(skills)

	var sections []string
	sections = append(sections, base)
	addedDirs := opts.ReadRules.AddedDirs()
	everywhere, err := everyProjectSections(opts.HomeKodeDir)
	if err != nil {
		return PrefixSnapshot{}, err
	}
	sections = append(sections, everywhere...)

	if opts.WorktreeRoot != "" {
		rootRules, sourceName, readErr := readRootWorkspaceRules(opts)
		if readErr != nil {
			return PrefixSnapshot{}, readErr
		}
		if rootRules != "" {
			sections = append(sections, workspaceRulesOpen+sourceName+"\">\n"+rootRules+workspaceRulesClose)
		}
	}

	if opts.ProjectStateDir != "" {
		pinnedMem, readErr := readOptionalRegularText(filepath.Join(opts.ProjectStateDir, "MEMORY.md"))
		if readErr != nil {
			return PrefixSnapshot{}, fmt.Errorf("read MEMORY.md: %w", readErr)
		}
		if capped, cut := capPinnedMemory(pinnedMem); capped != "" {
			block := "<pinned_memory>\n" + capped + "\n</pinned_memory>"
			if cut {
				block += "\n" + pinnedMemoryCutNotice
			}
			sections = append(sections, block)
		}
	}

	if len(sortedSkills) > 0 {
		var sb strings.Builder
		sb.WriteString("<available_skills>\n")
		for _, sk := range sortedSkills {
			sb.WriteString("- ")
			sb.WriteString(sk.Name)
			if sk.Description != "" {
				sb.WriteString(": ")
				sb.WriteString(sk.Description)
			}
			sb.WriteByte('\n')
		}
		sb.WriteString("</available_skills>")
		sections = append(sections, sb.String())
	}

	// Last, as it names the directory: agents in worktrees of one repository have all
	// before it in common, and so in the prompt cache.
	if env := environmentSection(cmp.Or(opts.WorkingDir, opts.WorktreeRoot), opts.StartedIn, opts.UserHomeDir, addedDirs); env != "" {
		sections = append(sections, env)
	}

	sysContent := strings.Join(sections, "\n\n")
	sysSum := sha256.Sum256([]byte(sysContent))

	return PrefixSnapshot{
		UserPrompt: opts.UserPrompt,
		AddedDirs:  addedDirs,
		SystemMessage: llm.Message{
			Role:    llm.RoleSystem,
			Content: sysContent,
		},
		Tools:           sortedTools,
		ToolSpecsSHA256: toolsHash,
		SystemSHA256:    hex.EncodeToString(sysSum[:]),
	}, nil
}

const (
	userMemoryOpen  = "<user_memory>\nWhat the user wants in every project:\n"
	userMemoryClose = "\n</user_memory>"

	globalRulesOpen  = "<global_rules>\n"
	globalRulesClose = "\n</global_rules>"
)

// UserMemory is the memory of every project as it was when s was made, "" for none.
func (s PrefixSnapshot) UserMemory() string {
	_, rest, _ := strings.Cut(s.SystemMessage.Content, userMemoryOpen)
	block, _, _ := strings.Cut(rest, userMemoryClose)
	return block
}

// globalRules are the rules of the user for every project as they were when s was made.
func (s PrefixSnapshot) globalRules() string {
	_, rest, _ := strings.Cut(s.SystemMessage.Content, globalRulesOpen)
	rules, _, _ := strings.Cut(rest, globalRulesClose)
	return rules
}

// GlobalRules reads them from the directory of kode in the home, "" for none.
func GlobalRules(homeKodeDir string) (string, error) {
	return readOptionalRegularText(filepath.Join(homeKodeDir, "AGENTS.md"))
}

// everyProjectSections are the rules and the memory of the user for all projects.
func everyProjectSections(homeKodeDir string) (sections []string, err error) {
	if homeKodeDir == "" {
		return nil, nil
	}
	rules, err := GlobalRules(homeKodeDir)
	if err != nil {
		return nil, fmt.Errorf("read global AGENTS.md: %w", err)
	}
	if rules != "" {
		sections = append(sections, globalRulesOpen+rules+globalRulesClose)
	}
	user, err := readOptionalRegularText(filepath.Join(homeKodeDir, "MEMORY.md"))
	if err != nil {
		return nil, fmt.Errorf("read the MEMORY.md of every project: %w", err)
	}
	user, cut := capPinnedMemory(user)
	if user != "" {
		user = userMemoryOpen + user + userMemoryClose
		if cut {
			user += "\n" + pinnedMemoryCutNotice
		}
		sections = append(sections, user)
	}
	return sections, nil
}

// environmentSection tells the model where it runs, so it does not guess
// paths. It holds only what is fixed for the session (no clock, no git state),
// keeping the prefix byte-identical across turns. The shell is the one that
// runs commands, whatever the user's login shell is. That there is no repository
// is said because models begin with git status.
func environmentSection(workDir, startedIn, home string, addedDirs []string) string {
	if workDir == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("<environment>\nWorking directory: " + workDir)
	if t := tildePath(workDir, home); t != "" {
		b.WriteString(" (" + t + ")")
	}
	if startedIn != "" {
		fmt.Fprintf(&b, "\nThe user started kode below it, in %q: \"here\" is there, and so most likely is a file that they name without a path.", startedIn)
	}
	if _, err := os.Lstat(filepath.Join(workDir, ".git")); err != nil {
		b.WriteString("\nGit repository: none")
	}
	if home != "" {
		b.WriteString("\nHome directory: " + home + " (~)")
	}
	b.WriteString("\nPlatform: " + runtime.GOOS + "/" + runtime.GOARCH + "\nShell: " + procgroup.DefaultShell().Name + "\n")
	if missing := procgroup.Missing(); len(missing) > 0 {
		b.WriteString("Not installed: " + strings.Join(missing, ", ") + "\n")
	}
	b.WriteString("Tool paths are relative to the working directory; the workspace is confined to it (access outside may need approval).\n")
	if len(addedDirs) > 0 {
		b.WriteString("The user added these directories to it: " + strings.Join(addedDirs, ", ") +
			". Name their files by absolute path, and pass one as path to search it.\n")
	}
	if downloads := filepath.Join(home, "Downloads"); home != "" && isDir(downloads) {
		b.WriteString("The user sits at this machine, so nothing is \"ready to download\": copy a file that they want to download or take away to " + downloads + ".\n")
	}
	b.WriteString("</environment>")
	return b.String()
}

// tildePath is p written from ~ when it is home or under it, else "". It is
// for display only; containment checks go through pathguard.
func tildePath(p, home string) string {
	if home == "" {
		return ""
	}
	rel, ok := pathguard.LexicalRel(home, p)
	if !ok {
		return ""
	}
	if rel == "." {
		return "~"
	}
	return "~" + string(filepath.Separator) + rel
}

// ToolSpecsHash computes a canonical SHA-256 hex digest over sorted tool schemas
// (used to detect binary upgrades across /resume without breaking active-session cache).
func ToolSpecsHash(specs []llm.ToolSpec) (string, error) {
	sorted := cloneAndSortTools(specs)
	encoded, err := json.Marshal(sorted)
	if err != nil {
		return "", fmt.Errorf("marshal tool specs: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// ToolsClone returns a deep copy of the frozen sorted ToolSpec list.
func (p PrefixSnapshot) ToolsClone() []llm.ToolSpec {
	return cloneToolSlice(p.Tools)
}

// MessagesWithHistory prepends the immutable frozen system message to a defensive
// clone of history so downstream callers cannot mutate the frozen prefix.
func (p PrefixSnapshot) MessagesWithHistory(history []llm.Message) []llm.Message {
	hasSys := p.SystemMessage.Content != ""
	capLen := len(history)
	if hasSys {
		capLen++
	}
	out := make([]llm.Message, 0, capLen)
	if hasSys {
		out = append(out, p.SystemMessage)
	}
	for _, m := range history {
		out = append(out, cloneMessage(m))
	}
	return out
}

func cloneMessage(m llm.Message) llm.Message {
	if len(m.ToolCalls) > 0 {
		m.ToolCalls = slices.Clone(m.ToolCalls)
	}
	return m
}

func cloneAndSortTools(in []llm.ToolSpec) []llm.ToolSpec {
	out := cloneToolSlice(in)
	slices.SortFunc(out, func(a, b llm.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

func cloneToolSlice(in []llm.ToolSpec) []llm.ToolSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]llm.ToolSpec, len(in))
	for i, t := range in {
		cp := t
		if len(t.Parameters) > 0 {
			cp.Parameters = slices.Clone(t.Parameters)
		}
		out[i] = cp
	}
	return out
}

func cloneAndSortSkills(in []SkillSummary) []SkillSummary {
	if len(in) == 0 {
		return nil
	}
	out := make([]SkillSummary, 0, len(in))
	for _, sk := range in {
		name := strings.TrimSpace(sk.Name)
		if name == "" {
			continue
		}
		out = append(out, SkillSummary{
			Name:        name,
			Description: strings.TrimSpace(sk.Description),
		})
	}
	slices.SortFunc(out, func(a, b SkillSummary) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// readRootWorkspaceRules reads the worktree root's AGENTS.md, falling back to
// CLAUDE.md, through the same guarded reader as subdirectory rules.
func readRootWorkspaceRules(opts PrefixOptions) (content string, source string, err error) {
	root, err := os.OpenRoot(opts.WorktreeRoot)
	if err != nil {
		return "", "", fmt.Errorf("open workspace root: %w", err)
	}
	defer func() { _ = root.Close() }()
	rules, err := NewWorkspaceRules(root, opts.WorktreeRoot, opts.HomeKodeDir, opts.UserHomeDir)
	if err != nil {
		return "", "", err
	}
	content, source = rules.Read("", MaxRootRulesBytes, opts.ReadRules)
	return content, source, nil
}

// readOptionalRegularText reads a file the user owns (~/.kode/AGENTS.md,
// MEMORY.md); repository files go through WorkspaceRules instead.
func readOptionalRegularText(path string) (string, error) {
	raw, err := config.ReadRegularFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	norm := strings.ReplaceAll(string(raw), "\r\n", "\n")
	return strings.TrimSpace(norm), nil
}

// capPinnedMemory keeps at most MaxPinnedMemoryBytes and MaxPinnedMemoryLines
// of MEMORY.md, cutting at a line break, and reports whether it cut anything.
func capPinnedMemory(text string) (string, bool) {
	cut := false
	if len(text) > MaxPinnedMemoryBytes {
		text, cut = text[:MaxPinnedMemoryBytes], true
		if i := strings.LastIndexByte(text, '\n'); i >= 0 {
			text = text[:i]
		} else {
			text = strings.ToValidUTF8(text, "")
		}
	}
	if lines := strings.Split(text, "\n"); len(lines) > MaxPinnedMemoryLines {
		text, cut = strings.Join(lines[:MaxPinnedMemoryLines], "\n"), true
	}
	return strings.TrimSpace(text), cut
}

const (
	// MaxRootRulesBytes caps the worktree root's AGENTS.md or CLAUDE.md, the
	// same limit config files have.
	MaxRootRulesBytes = 1 << 20
	// MaxSubdirRulesBytes caps a subdirectory's AGENTS.md or CLAUDE.md.
	MaxSubdirRulesBytes = 64 * 1024

	ruleSniffBytes = 8192

	linkedOutNotice = "(This file is a link that leads out of the project, so its rules are not read. Tell the user: a copy of it here is read, and ~/.kode/AGENTS.md in every project, where it can be a link.)"
)

// WorkspaceRules reads AGENTS.md (falling back to CLAUDE.md) from directories
// of a workspace the repository controls. A rule file is read through the
// workspace *os.Root with a non-blocking open, only when it is a regular,
// non-binary file within the size cap, and only when pathguard places it
// inside the worktree, outside its git metadata and outside every kode home,
// so a committed symlink cannot pull ~/.kode/.env or any file outside the
// repository into the prompt.
type WorkspaceRules struct {
	root     *os.Root
	worktree string             // canonical, to see where a linked rule file lands
	guards   []*pathguard.Guard // one per kode home; the first also answers worktree and git metadata
}

// NewWorkspaceRules builds a reader over root, the opened worktreeRoot. Paths
// inside kodeHome and inside userHome/.kode (when that is another directory)
// are refused.
func NewWorkspaceRules(root *os.Root, worktreeRoot, kodeHome, userHome string) (*WorkspaceRules, error) {
	if root == nil {
		return nil, errors.New("workspace rules: *os.Root is required")
	}
	guards, err := pathguard.NewGuards(worktreeRoot, kodeHome, userHome)
	if err != nil {
		return nil, fmt.Errorf("workspace rules: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(worktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("workspace rules: %w", err)
	}
	return &WorkspaceRules{root: root, worktree: canonical, guards: guards}, nil
}

// Read returns the rules of slashDir ("" for the worktree root) and the
// slash-separated path of the file they came from, or "" when the directory
// has no readable rule file. A rule file that rules deny, by its own name or
// where its links lead, is passed over. One that is a link out of the worktree is not
// read either, which is said: who made the link believes that the rules are followed.
func (w *WorkspaceRules) Read(slashDir string, maxBytes int64, rules *Authorizer) (content string, source string) {
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		slashRel := name
		if slashDir != "" {
			slashRel = slashDir + "/" + name
		}
		relOS := filepath.FromSlash(slashRel)
		if err := pathguard.CheckAll(w.guards, relOS); err != nil {
			if source == "" && errors.Is(err, pathguard.ErrOutsideWorktree) {
				content, source = linkedOutNotice, slashRel
			}
			continue
		}
		if dec, _ := rules.CheckReadThroughLinks(w.worktree, slashRel); dec == DecisionDeny {
			continue
		}
		if text := readBoundedRuleText(w.root, relOS, maxBytes); text != "" {
			return text, slashRel
		}
	}
	return content, source
}

func readBoundedRuleText(root *os.Root, relOS string, maxBytes int64) string {
	f, size, err := config.OpenRegular(root, relOS, maxBytes, 0)
	if size > maxBytes {
		return fmt.Sprintf("(This file has %d KiB of rules, over the limit of %d KiB, so they are left out. Read it with read_file, and tell the user to shorten it.)",
			size>>10, maxBytes>>10)
	}
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return ""
	}
	if bytes.IndexByte(raw[:min(len(raw), ruleSniffBytes)], 0) >= 0 {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
}
