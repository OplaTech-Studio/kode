package tools

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const mcpToolPrefix = "mcp__"

// optionalPacks are the packs tools.packs turns on, in the order shown.
var optionalPacks = []string{config.PackWeb, config.PackBrowser, config.PackTerminal, config.PackDebug, config.PackArtifacts, config.PackDesktop}

// packTools names every built-in tool and the pack it is offered with; a
// test holds it equal to what a session with every pack registers.
var packTools = map[string][]string{
	config.PackCore: {
		"ask_user", "bash", "bash_kill", "bash_output", "delete_file", "edit_file", "explore_codebase", "glob", "grep",
		"lsp_edit", "lsp_query", "memory_search", "memory_upsert", "move_file", notebookEditName, "read_file", "read_outline", "semantic_search",
		"skill", "start_mode", "kode_info", "task", "todo_write", "wake_me", "write_file",
	},
	config.PackWeb: {"web_fetch", "web_search"},
	config.PackBrowser: {
		"browser_act", "browser_click", "browser_close", "browser_console", "browser_open", "browser_screenshot",
		"browser_snapshot", "browser_type",
	},
	config.PackDebug: {
		"debug_attach", "debug_break", "debug_continue", "debug_eval", "debug_stack", "debug_start", "debug_step", "debug_stop",
	},
	config.PackTerminal:  {"terminal_start", "terminal_type"},
	config.PackArtifacts: {"artifact_read", "artifact_write", "plan_submit"},
	config.PackDesktop:   {"desktop_do", "desktop_look", "desktop_open"},
}

// desktopGroup says what it is for: with the word alone a small model took an app that the
// user named for a web page, and looked for the browser.
const desktopGroup = "desktop, for any app on the user's computer"

// seldom are tools of the core pack that few sessions need. Where the model looks tools up at
// all, it finds these too, by the group named here.
var seldom = map[string]string{notebookEditName: "notebook", "wake_me": "wake", "desktop_do": desktopGroup, "desktop_look": desktopGroup, "desktop_open": desktopGroup}

// PackOf returns the pack of a tool, or "" for a name kode does not know.
func PackOf(name string) string {
	if strings.HasPrefix(name, mcpToolPrefix) {
		return config.PackMCP
	}
	for pack, names := range packTools {
		if slices.Contains(names, name) {
			return pack
		}
	}
	return ""
}

// PromptFor returns a built-in system prompt without the rules that name a
// tool the session does not offer.
func PromptFor(prompt string, offered []llm.ToolSpec) string {
	missing := func(word string) bool {
		return PackOf(word) != "" && !slices.ContainsFunc(offered, func(t llm.ToolSpec) bool { return t.Name == word })
	}
	lines := slices.DeleteFunc(strings.Split(prompt, "\n"), func(line string) bool {
		words := strings.FieldsFunc(line, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) })
		return strings.HasPrefix(line, "- ") && slices.ContainsFunc(words, missing)
	})
	return strings.Join(lines, "\n")
}

// Selection decides which tools a session offers. A nil Selection offers all.
type Selection struct {
	packs, deferred, projectOff, allowed, disallowed []string
	chosen                                           bool // the configuration says what is deferred
}

// NewSelection returns the selection of a loaded config, narrowed by the names
// given to --tools (or deprecated --allowed-tools), which replace the packs,
// and --disallowed-tools.
func NewSelection(cfg config.ToolsConfig, allowed, disallowed []string) *Selection {
	if cfg.DeferredByDefault && len(allowed) > 0 {
		cfg.Deferred = nil // who names the tools of a session gets them outright
	}
	return &Selection{
		packs: slices.Concat(cfg.Packs, cfg.Deferred), deferred: cfg.Deferred, projectOff: cfg.ProjectOff,
		allowed: allowed, disallowed: disallowed, chosen: cfg.Deferred != nil && !cfg.DeferredByDefault,
	}
}

// ParseToolNames splits the value of --tools, --allowed-tools or
// --disallowed-tools at commas and spaces. An entry is a tool (including the
// Claude Code names kode translates, such as Bash, Read or Edit), a pack, mcp,
// mcp__<server>, or a name ending in * for every tool that starts like it. A
// name that matches no built-in tool is an error: a misspelled
// --disallowed-tools entry would otherwise leave the tool on.
func ParseToolNames(list string) ([]string, error) {
	entries := strings.FieldsFunc(list, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(entries) == 0 {
		return nil, errors.New("needs a tool or pack name")
	}
	for i, e := range entries {
		if canonical := toolByClaudeName(e); canonical != "" {
			entries[i] = canonical
			continue
		}
		known := strings.HasPrefix(e, mcpToolPrefix) || e == config.PackMCP
		for _, names := range packTools {
			known = known || slices.ContainsFunc(names, func(name string) bool { return entryMatches(e, name) })
		}
		if !known {
			return nil, fmt.Errorf("unknown tool or pack %q", e)
		}
	}
	return entries, nil
}

// toolByClaudeName maps a Claude Code tool name (such as Bash, Read or Edit)
// to kode's built-in tool name, or "" when no built-in tool translates to it.
func toolByClaudeName(entry string) string {
	for _, names := range packTools {
		for _, name := range names {
			if claudeName(name) == entry {
				return name
			}
		}
	}
	return ""
}

// entryMatches reports whether a ParseToolNames entry covers the tool.
func entryMatches(entry, name string) bool {
	if entry == name || entry == PackOf(name) {
		return true
	}
	if prefix, ok := strings.CutSuffix(entry, "*"); ok {
		return strings.HasPrefix(name, prefix)
	}
	return strings.HasPrefix(entry, mcpToolPrefix) && strings.HasPrefix(name, entry+"__")
}

// OwnNamer is a tool that the MCP server it comes from may call something else than kode
// does. Rules, flags and the matchers of hooks may give either name.
type OwnNamer interface{ OwnName() string }

// toolNames are the name of t and mcp__<server>__ with its own; the same twice for a tool
// that has only one.
func toolNames(t Tool) (name, own string) {
	name = strings.TrimSpace(t.Spec().Name)
	if o, ok := t.(OwnNamer); ok {
		return name, o.OwnName()
	}
	return name, name
}

// allowsTool is entryMatches for a tool with two names. Of its own only the whole counts:
// mcp__a__b is no server whose tool is c, as in mcp__a__b__c.
func allowsTool(entry, name, own string) bool {
	return entryMatches(entry, name) || strings.HasPrefix(entry, mcpToolPrefix) && config.MCPToolRuleCovers(entry, own)
}

// disallowsTool also takes away a tool that has in kode the name of the one that is meant.
func disallowsTool(entry, name, own string) bool {
	return entryMatches(entry, name) || strings.HasPrefix(entry, mcpToolPrefix) && config.MCPToolRuleMayMean(entry, name, own)
}

// Offers reports whether the session has the tool. MCP tools count as chosen
// unless a flag says otherwise: the user configured their server.
func (s *Selection) Offers(name string) bool { return s.offers(name, name) }

func (s *Selection) offers(name, own string) bool {
	switch {
	case s == nil:
		return true
	case slices.ContainsFunc(s.disallowed, func(e string) bool { return disallowsTool(e, name, own) }):
		return false
	case len(s.allowed) > 0:
		return slices.ContainsFunc(s.allowed, func(e string) bool { return allowsTool(e, name, own) })
	}
	pack := PackOf(name)
	return !slices.Contains(optionalPacks, pack) || slices.Contains(s.packs, pack)
}

// Defers reports whether the tool is left out of requests for the model to
// find with tool_search.
func (s *Selection) Defers(name string) bool {
	return s != nil && (slices.Contains(s.deferred, PackOf(name)) || seldom[name] != "" && len(s.deferred) > 0)
}

// defersLargeMCP reports whether the tools of MCP servers are deferred when they
// are large together.
func (s *Selection) defersLargeMCP() bool { return s != nil && !s.chosen }

// Unmatched returns the --tools (or --allowed-tools) entries that chose none
// of the offered tools. MCP entries are left to Registry.UnmatchedMCPEntries.
func (s *Selection) Unmatched(offered []llm.ToolSpec) []string {
	if s == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(s.allowed), func(e string) bool {
		return e == config.PackMCP || strings.HasPrefix(e, mcpToolPrefix) ||
			slices.ContainsFunc(offered, func(t llm.ToolSpec) bool { return entryMatches(e, t.Name) })
	})
}

// Summary says in one line which packs are on, for /doctor.
func (s *Selection) Summary() string {
	if len(s.allowed) > 0 {
		line := "only " + strings.Join(s.allowed, ", ")
		if len(s.disallowed) > 0 {
			line += " without " + strings.Join(s.disallowed, ", ")
		}
		line += " (command line)"
		if len(s.deferred) > 0 {
			line += "; of those, looked up when the model needs them: " + strings.Join(s.deferred, ", ")
		}
		return line
	}
	on, off := []string{config.PackCore}, []string{}
	for _, pack := range optionalPacks {
		if slices.Contains(s.packs, pack) {
			on = append(on, pack)
		} else if !slices.Contains(s.projectOff, pack) {
			off = append(off, pack)
		}
	}
	line := strings.Join(on, ", ")
	if len(off) > 0 {
		line += "; off: " + strings.Join(off, ", ") + " (tools.packs in ~/.kode/config.yaml)"
	}
	if len(s.projectOff) > 0 {
		line += "; turned off by this project's .kode.yaml: " + strings.Join(s.projectOff, ", ")
	}
	if len(s.deferred) > 0 {
		line += "; looked up when the model needs them: " + strings.Join(s.deferred, ", ")
	}
	if len(s.disallowed) > 0 {
		line += "; without " + strings.Join(s.disallowed, ", ") + " (command line)"
	}
	return line
}
