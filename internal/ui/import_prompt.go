package ui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// rows are what the server is, as its definition says.
func (req MCPServerPrompt) rows() []string {
	var rows []string
	if req.ToolsModified { // at the top, which also a small terminal shows
		rows = req.ToolChanges.rows()
	}
	if strings.TrimSpace(req.Source) != "" {
		rows = append(rows, "source:    "+req.Source)
	}
	if strings.TrimSpace(req.Transport) != "" {
		rows = append(rows, "transport: "+req.Transport)
	}
	if strings.TrimSpace(req.Command) != "" {
		rows = append(rows, "command:   "+req.Command)
	}
	if strings.TrimSpace(req.URL) != "" {
		rows = append(rows, "url:       "+httpclient.RedactURL(req.URL))
	}
	if len(req.EnvKeys) > 0 {
		rows = append(rows, "env_keys:  "+strings.Join(req.EnvKeys, ", "))
	}
	if len(req.Env) > 0 {
		rows = append(rows, "env:       "+strings.Join(req.Env, ", "))
	}
	if len(req.Headers) > 0 {
		rows = append(rows, "headers:   "+strings.Join(req.Headers, ", "))
	}
	if strings.TrimSpace(req.APIKeyEnv) != "" {
		rows = append(rows, "api_key:   "+req.APIKeyEnv+" (Bearer header to exact origin only)")
	}
	for _, tl := range req.Tools {
		rows = append(rows, "offers:    "+tl)
	}
	return rows
}

// MCPToolChanges are the tools of a server, by their names, that are others than those that
// the user has approved last.
type MCPToolChanges struct {
	Known              bool // false where kode has kept no list to compare with
	New, Changed, Gone []string
}

// Names reports whether tool is new or changed.
func (c MCPToolChanges) Names(tool string) bool {
	return slices.Contains(c.New, tool) || slices.Contains(c.Changed, tool)
}

// maxChangesNamed is how many tools of a kind are named. Those that are there head the list below.
const maxChangesNamed = 10

func (c MCPToolChanges) rows() (rows []string) {
	for _, kind := range []struct {
		what  string
		names []string
	}{{"new:       ", c.New}, {"changed:   ", c.Changed}, {"gone:      ", c.Gone}} {
		row := kind.what + strings.Join(kind.names[:min(len(kind.names), maxChangesNamed)], ", ")
		if more := len(kind.names) - maxChangesNamed; more > 0 {
			row += fmt.Sprintf(" and %d more", more)
		}
		if len(kind.names) > 0 {
			rows = append(rows, row)
		}
	}
	switch {
	case !c.Known:
		return []string{"changes:   kode has kept no list of the tools that you approved, so it does not know which are new, changed or gone"}
	case len(rows) == 0:
		return []string{"changes:   its tools are as they were; its prompts are not, or whether it has resources"}
	}
	return rows
}

// ImportPrompt is what /import is about to take over.
type ImportPrompt struct {
	Skills  []string
	Servers []ImportServer
	Notes   []string
}

// ImportServer is one of its servers, and what else is to be known of it.
type ImportServer struct {
	MCPServerPrompt
	Note string
}

// ApproveImport shows all of what is taken over, each server as its trust prompt does, and
// asks whether to do it.
func (p *Prompter) ApproveImport(ctx context.Context, req ImportPrompt) (bool, error) {
	var rows []string
	for i, s := range req.Servers {
		if i > 0 || len(req.Skills) > 0 {
			rows = append(rows, "")
		}
		rows = append(rows, "MCP server "+s.Server)
		if s.Note != "" {
			rows = append(rows, "  note:      "+s.Note)
		}
		for _, row := range s.rows() {
			rows = append(rows, "  "+row)
		}
		if len(s.Variables) > 0 {
			rows = append(rows, "  variables: "+strings.Join(s.Variables, ", "))
		}
	}
	return p.trust(ctx, &approvalDialog{
		title:    "Import",
		body:     indented(func(w int) []string { return append(proseRows(w, req.Skills...), textRows(w, rows...)...) }),
		notes:    req.Notes,
		question: "Take this over into kode?",
		whole:    len(req.Servers) > 0,
	})
}
