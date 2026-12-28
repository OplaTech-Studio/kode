package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

// screenFiles are the files that say how a page looks.
var screenFiles = map[string]bool{
	".html": true, ".gohtml": true, ".templ": true, ".css": true, ".scss": true, ".sass": true, ".less": true,
	".tsx": true, ".jsx": true, ".vue": true, ".svelte": true, ".astro": true,
}

// screenNoteKey marks the note in the record of rules that an agent was given. No
// directory has this name.
const screenNoteKey = "\x00screens"

// withScreenNote adds what makes a good screen to the result of the first call of
// an agent that writes a part of one or takes a picture of it. It helps then, and
// a session without screens pays nothing for it.
func (r *Registry) withScreenNote(ctx context.Context, name string, args json.RawMessage, out CallOutput) CallOutput {
	given := agent.DeliveredRulesFromContext(ctx)
	if r.screenNote == "" || given == nil || out.IsError || !aboutScreens(name, args) || len(given.Claim([]string{screenNoteKey})) == 0 {
		return out
	}
	out.Content += "\n\n" + r.screenNote
	return out
}

func aboutScreens(name string, args json.RawMessage) bool {
	switch name {
	case "browser_screenshot":
		return true
	case "write_file", "edit_file":
		var a struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		// The components of a film have no window, no dark mode and nothing to click.
		return json.Unmarshal(args, &a) == nil && screenFiles[strings.ToLower(filepath.Ext(a.Path))] && !strings.Contains(a.Content, "remotion")
	}
	return false
}
