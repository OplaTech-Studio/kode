package tools

import (
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
)

const mcpToolPrefix = "mcp__"

// optionalPacks are the packs tools.packs turns on, in the order shown.
var optionalPacks = []string{config.PackWeb, config.PackBrowser, config.PackDebug, config.PackArtifacts}

// packTools names every built-in tool and the pack it is offered with; a
// test holds it equal to what a session with every pack registers.
var packTools = map[string][]string{
	config.PackCore: {
		"ask_user", "bash", "bash_kill", "bash_output", "edit_file", "explore_codebase", "glob", "grep",
		"lsp_query", "memory_search", "memory_upsert", "read_file", "read_outline", "semantic_search",
		"skill", "task", "todo_write", "write_file",
	},
	config.PackWeb: {"web_fetch", "web_search"},
	config.PackBrowser: {
		"browser_click", "browser_close", "browser_console", "browser_open", "browser_screenshot",
		"browser_snapshot", "browser_type",
	},
	config.PackDebug: {
		"debug_break", "debug_continue", "debug_eval", "debug_stack", "debug_start", "debug_step", "debug_stop",
	},
	config.PackArtifacts: {"artifact_read", "artifact_write", "plan_submit"},
}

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

// Selection decides which tools a session offers. A nil Selection offers all.
type Selection struct {
	packs []string
}

// NewSelection returns the selection of a loaded config.
func NewSelection(cfg config.ToolsConfig) *Selection {
	return &Selection{packs: cfg.Packs}
}

// Offers reports whether the session has the tool. MCP tools always count as
// chosen: the user configured their server.
func (s *Selection) Offers(name string) bool {
	if s == nil {
		return true
	}
	pack := PackOf(name)
	return !slices.Contains(optionalPacks, pack) || slices.Contains(s.packs, pack)
}

// Summary says in one line which packs are on, for /doctor.
func (s *Selection) Summary() string {
	on, off := []string{config.PackCore}, []string{}
	for _, pack := range optionalPacks {
		if slices.Contains(s.packs, pack) {
			on = append(on, pack)
		} else {
			off = append(off, pack)
		}
	}
	line := strings.Join(on, ", ")
	if len(off) > 0 {
		line += "; off: " + strings.Join(off, ", ") + " (tools.packs in ~/.kode/config.yaml)"
	}
	return line
}
