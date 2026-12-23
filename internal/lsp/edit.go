package lsp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

type textEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

// workspaceEdit is the change a server proposes, in either of its two forms.
type workspaceEdit struct {
	Changes         map[string][]textEdit `json:"changes"`
	DocumentChanges []struct {
		// Kind is set for creating, renaming or deleting a file.
		Kind         string `json:"kind"`
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Edits []textEdit `json:"edits"`
	} `json:"documentChanges"`
}

// byFile returns the edits of every file, by URI.
func (w workspaceEdit) byFile() (map[string][]textEdit, error) {
	out := maps.Clone(w.Changes)
	if len(w.DocumentChanges) > 0 {
		out = map[string][]textEdit{} // the preferred form of the same edits
	}
	for _, c := range w.DocumentChanges {
		if c.Kind != "" {
			return nil, fmt.Errorf("the server wants to %s a file, which kode does not do for it", sanitizeOneLine(c.Kind))
		}
		out[c.TextDocument.URI] = append(out[c.TextDocument.URI], c.Edits...)
	}
	return out, nil
}

// loneCR finds a carriage return without a line feed. The protocol calls that a
// line end and gopls does not, so its line numbers would not be kode's.
var loneCR = regexp.MustCompile(`\r([^\n]|$)`)

// lineStarts returns the byte offset of every line of content.
func lineStarts(content string) []int {
	starts := []int{0}
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// offsetOf returns the byte offset of a position, whose column counts UTF-16
// units. A column past the end of its line means that end, and the line after
// the last one means the end of the file.
func offsetOf(content string, starts []int, pos Position) (int, error) {
	if pos.Line == len(starts) && pos.Character == 0 {
		return len(content), nil
	}
	if pos.Line < 0 || pos.Line >= len(starts) || pos.Character < 0 {
		return 0, fmt.Errorf("line %d is not in the file", pos.Line+1)
	}
	line := content[starts[pos.Line]:]
	units := 0
	for i, r := range line {
		if units >= pos.Character || r == '\n' || r == '\r' {
			return starts[pos.Line] + i, nil
		}
		units += utf16.RuneLen(r)
	}
	return len(content), nil
}

// applyTextEdits makes edits, which all count from content as it is.
func applyTextEdits(content string, edits []textEdit) (string, error) {
	type span struct {
		from, to int
		text     string
	}
	starts := lineStarts(content)
	var spans []span
	for _, e := range edits {
		from, err := offsetOf(content, starts, e.Range.Start)
		if err != nil {
			return "", err
		}
		to, err := offsetOf(content, starts, e.Range.End)
		if err != nil {
			return "", err
		}
		if to < from {
			return "", errors.New("an edit ends before it starts")
		}
		spans = append(spans, span{from, to, e.NewText})
	}
	// Insertions at one place keep the order they came in.
	slices.SortStableFunc(spans, func(a, b span) int { return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(a.to, b.to)) })
	var out strings.Builder
	done := 0
	for _, s := range spans {
		if s.from < done {
			return "", errors.New("two edits overlap")
		}
		out.WriteString(content[done:s.from])
		out.WriteString(s.text)
		done = s.to
	}
	out.WriteString(content[done:])
	return out.String(), nil
}

// fileChanges turns a server's edit into new file contents, or fails as a whole:
// half of a rename is broken code. The file of the request comes first.
func (m *Manager) fileChanges(ctx context.Context, f openFile, edit workspaceEdit) ([]tools.FileChange, error) {
	byURI, err := edit.byFile()
	if err != nil {
		return nil, err
	}
	edits := map[string][]textEdit{}
	for uri, list := range byURI {
		abs, ok := m.uriPath(uri)
		if !ok {
			return nil, fmt.Errorf("the server wants to change %s, which is no file", sanitizeOneLine(uri))
		}
		_, rel, err := m.resolveConfinedPath(abs)
		if err != nil {
			return nil, fmt.Errorf("the server wants to change %s: %w", sanitizeOneLine(abs), err)
		}
		edits[rel] = append(edits[rel], list...)
	}

	files := slices.SortedFunc(maps.Keys(edits), func(a, b string) int {
		switch f.rel {
		case a:
			return -1
		case b:
			return 1
		}
		return strings.Compare(a, b)
	})
	var out []tools.FileChange
	for _, rel := range files {
		old, err := readTextViaRoot(m.wsRoot, filepath.FromSlash(rel), rel)
		if err != nil {
			return nil, err
		}
		if loneCR.MatchString(old) {
			return nil, fmt.Errorf("%s has a carriage return without a line feed, which language servers count differently as a line end; use edit_file there", rel)
		}
		changed, err := applyTextEdits(old, edits[rel])
		if err != nil {
			return nil, fmt.Errorf("the server's edit of %s does not fit the file: %w", rel, err)
		}
		if changed != old {
			out = append(out, tools.FileChange{Path: rel, Old: old, New: changed})
		}
	}
	if err := m.sameOnDisk(ctx, f, files); err != nil {
		return nil, err
	}
	return out, nil
}

// rename asks for the edits that rename the symbol at the position of f.
func (m *Manager) rename(ctx context.Context, req EditRequest, f openFile) (workspaceEdit, error) {
	params := f.at()
	params["newName"] = req.NewName
	var edit workspaceEdit
	err := f.client.Call(ctx, "textDocument/rename", params, &edit)
	return edit, err
}

// codeAction is one entry of a server's list. An older server may send a bare
// Command instead, whose command is a string.
type codeAction struct {
	Title    string          `json:"title"`
	Kind     string          `json:"kind"`
	Disabled json.RawMessage `json:"disabled"`
	Edit     *workspaceEdit  `json:"edit"`
	Command  json.RawMessage `json:"command"`
	Data     json.RawMessage `json:"data"`

	raw json.RawMessage
}

// usable reports whether kode can make the change itself. A command would run
// in the server, which may do anything with it.
func (a codeAction) usable() bool {
	return !present(a.Command) && !present(a.Disabled) && (a.Edit != nil || present(a.Data))
}

// present reports whether a server sent the field: some send null for none.
func present(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// codeActions returns what the server offers at the column of the request, or
// for its whole line when it has none, and how many of them need a command.
func (m *Manager) codeActions(ctx context.Context, column int, f openFile) (usable []codeAction, commands int, err error) {
	at := Range{Start: f.pos, End: f.pos}
	if column == 0 {
		starts := lineStarts(f.content)
		end := len(f.content)
		if f.pos.Line+1 < len(starts) {
			end = starts[f.pos.Line+1]
		}
		line := strings.TrimRight(f.content[starts[f.pos.Line]:end], "\r\n")
		at = Range{Start: Position{Line: f.pos.Line}, End: Position{Line: f.pos.Line, Character: len(utf16.Encode([]rune(line)))}}
	}
	// A quick fix belongs to a diagnostic, which the server wants to see again.
	diags, _ := f.client.waitDiagnostics(ctx, f.uri, f.ticket, m.diagWait)
	onLine := []Diagnostic{}
	for _, d := range diags {
		if d.Range.Start.Line <= f.pos.Line && d.Range.End.Line >= f.pos.Line {
			onLine = append(onLine, d)
		}
	}
	var list []json.RawMessage
	if err := f.client.Call(ctx, "textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": f.uri},
		"range":        at,
		"context":      map[string]any{"diagnostics": onLine, "triggerKind": 1},
	}, &list); err != nil {
		return nil, 0, err
	}
	for _, raw := range list {
		a := codeAction{raw: raw}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, 0, fmt.Errorf("decode code action: %w", err)
		}
		switch {
		case a.usable():
			usable = append(usable, a)
		case present(a.Command):
			commands++
		}
	}
	return usable, commands, nil
}

// listCodeActions is lsp_query code_action: what lsp_edit code_action can apply.
func (m *Manager) listCodeActions(ctx context.Context, req QueryRequest, f openFile) (string, error) {
	list, commands, err := m.codeActions(ctx, req.Column, f)
	if err != nil {
		return "", err
	}
	note := ""
	if commands > 0 {
		note = fmt.Sprintf("\n(%d more only run a command in the server, which kode does not do)", commands)
	}
	if len(list) == 0 {
		return fmt.Sprintf("lsp (%s): nothing to apply at %s:%d%s", f.server, f.rel, req.Line, note), nil
	}
	var lines []string
	for _, a := range list {
		lines = append(lines, fmt.Sprintf("%q %s", sanitizeOneLine(a.Title), sanitizeOneLine(a.Kind)))
	}
	return listed(fmt.Sprintf("code actions at %s:%d (%d), applied by title with lsp_edit:", f.rel, req.Line, len(list)), lines, maxLocationsShown) + note, nil
}

// applyCodeAction asks for the edits of the code action called req.Title.
func (m *Manager) applyCodeAction(ctx context.Context, req EditRequest, f openFile) (workspaceEdit, error) {
	list, _, err := m.codeActions(ctx, req.Column, f)
	if err != nil {
		return workspaceEdit{}, err
	}
	i := slices.IndexFunc(list, func(a codeAction) bool { return sanitizeOneLine(a.Title) == sanitizeOneLine(req.Title) })
	if i < 0 {
		return workspaceEdit{}, fmt.Errorf("no code action %q at %s:%d; lsp_query code_action lists them", req.Title, f.rel, req.Line)
	}
	a := list[i]
	if a.Edit == nil {
		a = codeAction{}
		if err := f.client.Call(ctx, "codeAction/resolve", list[i].raw, &a); err != nil {
			return workspaceEdit{}, err
		}
	}
	if a.Edit == nil || present(a.Command) {
		return workspaceEdit{}, errors.New("this action runs a command in the server, which kode does not do")
	}
	return *a.Edit, nil
}

// EditRequest is a change of the code that a language server works out.
type EditRequest struct {
	QueryRequest
	NewName string // for rename
	Title   string // for code_action
}

const (
	editRename     QueryAction = "rename"
	editCodeAction QueryAction = "code_action"
)

// Edits returns the files that req would change, with their new content. It
// writes nothing.
func (m *Manager) Edits(ctx context.Context, req EditRequest) ([]tools.FileChange, error) {
	if m == nil {
		return nil, errors.New("lsp manager is not initialized")
	}
	var plan func(context.Context, EditRequest, openFile) (workspaceEdit, error)
	switch req.Action {
	case editRename:
		if plan = m.rename; strings.TrimSpace(req.NewName) == "" {
			return nil, errors.New("rename needs new_name")
		}
	case editCodeAction:
		if plan = m.applyCodeAction; strings.TrimSpace(req.Title) == "" {
			return nil, errors.New("code_action needs title; lsp_query code_action lists them")
		}
	default:
		return nil, fmt.Errorf("unknown lsp_edit action %q (want rename or code_action)", req.Action)
	}
	var out []tools.FileChange
	err := m.onFile(ctx, req.QueryRequest, func(ctx context.Context, f openFile) error {
		edit, err := plan(ctx, req, f)
		if err != nil {
			return err
		}
		out, err = m.fileChanges(ctx, f, edit)
		return err
	})
	if err == nil && len(out) == 0 {
		err = errors.New("the server proposes no change")
	}
	return out, err
}
