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

// The keys mark the notes in the record of rules that an agent was given. No directory
// has these names.
const (
	screenNoteKey = "\x00screens"
	filmNoteKey   = "\x00film"
)

// filmNote is for an agent that makes a film. One looked at single frames of each scene
// and did not see that a title was cut off in the middle of its cross fade.
const filmNote = "[This is kode, about the film, said once. Single frames do not show how it moves. When it is rendered, make one picture of the ten frames " +
	"around each cut, and of the first and the last second (ffmpeg with select and tile), and look at it: a fade ends before its scene does, nothing jumps, " +
	"stands still or covers something else by mistake. Add nothing that was not asked for, such as sound, a slogan, a name or a shade over the picture.]"

// withScreenNote adds what makes a good screen, or a good film, to the result of the
// first call of an agent that writes a part of one or takes a picture of it. It helps
// then, and a session without screens pays nothing for it.
func (r *Registry) withScreenNote(ctx context.Context, name string, args json.RawMessage, out CallOutput) CallOutput {
	given := agent.DeliveredRulesFromContext(ctx)
	if r.screenNote == "" || given == nil || out.IsError {
		return out
	}
	key, note := aboutScreens(name, args), r.screenNote
	if key == filmNoteKey {
		note = filmNote
	}
	if key != "" && len(given.Claim([]string{key})) > 0 {
		out.Content += "\n\n" + note
	}
	return out
}

// aboutScreens is the key of the note that a call is a reason for, or "".
func aboutScreens(name string, args json.RawMessage) string {
	switch name {
	case "browser_screenshot":
		return screenNoteKey
	case "write_file", "edit_file":
		var a struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		switch {
		case json.Unmarshal(args, &a) != nil || !screenFiles[strings.ToLower(filepath.Ext(a.Path))]:
		case strings.Contains(a.Content, "remotion"): // which has no window, no dark mode and nothing to click
			return filmNoteKey
		default:
			return screenNoteKey
		}
	}
	return ""
}
