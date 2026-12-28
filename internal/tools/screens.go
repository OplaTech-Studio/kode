package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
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
	pageNoteKey   = "\x00pages"
)

// filmNote is for an agent that makes a film. One looked at single frames of each scene
// and did not see that a title was cut off in the middle of its cross fade.
const filmNote = "[This is kode, about the film, said once. Single frames do not show how it moves. When it is rendered, make one picture of the ten frames " +
	"around each cut, and of the first and the last second (ffmpeg with select and tile), and look at it: a fade ends before its scene does, nothing jumps, " +
	"stands still or covers something else by mistake. Add nothing that was not asked for, such as sound, a slogan, a name or a shade over the picture.]"

// makesPages matches a program that makes a document of Word or slides.
var makesPages = regexp.MustCompile(`\b(?:from|import)\s+(?:pptx|docx)\b|pptxgenjs|(?:require\(|from )["']docx["']`)

// pageNote is for an agent that makes documents. What it wrote was right, on pages whose
// lower half was empty.
const pageNote = "[This is kode, about the pages, said once. Look at all of them as pictures before you say that it is done: soffice --headless --convert-to pdf " +
	"where LibreOffice is, pdftoppm -r 60 -png, one sheet of them. A slide uses its height: a few words stand large, and a number, a chart, a table or a row of columns " +
	"fills the space that a short list leaves empty. In a report a page ends where a chapter does and not in front of a paragraph that has room there. " +
	"The same margins, one font and one accent color everywhere; numbers in the text, in tables and in charts are written the way the language of the document does.]"

// withScreenNote adds what makes a good screen, film or page to the result of the
// first call of an agent that writes a part of one or takes a picture of it. It helps
// then, and a session without screens pays nothing for it.
func (r *Registry) withScreenNote(ctx context.Context, name string, args json.RawMessage, out CallOutput) CallOutput {
	given := agent.DeliveredRulesFromContext(ctx)
	if r.screenNote == "" || given == nil || out.IsError {
		return out
	}
	key, note := aboutScreens(name, args), r.screenNote
	switch key {
	case filmNoteKey:
		note = filmNote
	case pageNoteKey:
		note = pageNote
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
	case "bash":
		if makesPages.Match(args) {
			return pageNoteKey
		}
	case "write_file", "edit_file":
		var a struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		switch {
		case json.Unmarshal(args, &a) != nil:
		case makesPages.MatchString(a.Content):
			return pageNoteKey
		case !screenFiles[strings.ToLower(filepath.Ext(a.Path))]:
		case strings.Contains(a.Content, "remotion"): // which has no window, no dark mode and nothing to click
			return filmNoteKey
		default:
			return screenNoteKey
		}
	}
	return ""
}
