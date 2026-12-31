package tools

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const notebookEditName = "notebook_edit"

// What notebook_edit does to a cell.
const (
	replaceCell = "replace"
	insertCell  = "insert"
	deleteCell  = "delete"
)

type notebookEditArgs struct {
	Path   string   `json:"path"`
	Action string   `json:"action"`
	Cell   cellName `json:"cell"`
	Type   string   `json:"type"`
	Source *string  `json:"source"` // nil when the call has none, which must not empty a cell
}

// cellName is the id of a cell or its number, which models also send as a JSON number.
type cellName string

func (n *cellName) UnmarshalJSON(raw []byte) error {
	var name string
	if json.Unmarshal(raw, &name) != nil {
		name = string(raw)
	}
	*n = cellName(strings.TrimSpace(name))
	return nil
}

type notebookEditTool struct{ state *sharedFSState }

func newNotebookEditTool(st *sharedFSState) Tool { return &notebookEditTool{state: st} }

func (t *notebookEditTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: notebookEditName,
		Description: "Change one cell of a Jupyter notebook (.ipynb) that was read with read_file: replace its source, insert a new cell, or delete it. " +
			"The rest of the file stays as it is. A new source clears the outputs of a code cell. No cell is run.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "Relative path within workspace."},
    "action": {"type": "string", "enum": ["replace", "insert", "delete"]},
    "cell": {"type": "string", "description": "The cell as read_file names it: its id, or its number when it shows no id. insert puts the new cell behind it, or at the beginning without it; of several for one place, send the last one first."},
    "type": {"type": "string", "enum": ["code", "markdown"], "description": "Of a new cell."},
    "source": {"type": "string", "description": "The whole new source as plain text, for replace and insert."}
  },
  "required": ["path", "action"]
}`),
	}
}

func (t *notebookEditTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a notebookEditArgs
	_ = json.Unmarshal(raw, &a)
	return RiskEditFile, notebookEditName + " " + strings.TrimSpace(a.Path) + ": " + ui.ClipOneLine(a.does(string(a.Cell)), 100)
}

// does says what the call does, as "replace cell 3", with cell as the name of its cell.
func (a notebookEditArgs) does(cell string) string {
	switch {
	case a.Action != insertCell:
		return a.Action + " cell " + cell
	case cell == "":
		return "insert a " + a.Type + " cell as the first one"
	}
	return "insert a " + a.Type + " cell behind cell " + cell
}

func (t *notebookEditTool) check(ctx context.Context, raw json.RawMessage) (args notebookEditArgs, target changeTarget, denied *CallOutput) {
	// Strict: an insert whose cell is named by another word would land at the beginning.
	if args, denied = decodeStrictToolArgs[notebookEditArgs](raw, notebookEditName); denied != nil {
		return args, target, denied
	}
	if problem := args.problem(); problem != "" {
		return args, target, &CallOutput{Content: notebookEditName + ": " + problem, IsError: true}
	}
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	target, denied = t.state.resolveChange(ctx, ac, args.Path)
	return args, target, denied
}

// problem says what is wrong with the call as it stands, and what to send instead.
func (a notebookEditArgs) problem() string {
	inserts := a.Action == insertCell
	switch {
	case a.Path != "" && !isNotebook(a.Path):
		return a.Path + " is no notebook (.ipynb); change it with edit_file"
	case !slices.Contains([]string{replaceCell, insertCell, deleteCell}, a.Action):
		return fmt.Sprintf("action is %q; it has to be replace, insert or delete", a.Action)
	case !inserts && a.Cell == "":
		return a.Action + " needs cell: the id or the number that read_file shows for it"
	case inserts && a.Type != "code" && a.Type != "markdown":
		return fmt.Sprintf("the type of the new cell is %q; it has to be code or markdown", a.Type)
	case a.Action != deleteCell && a.Source == nil:
		return a.Action + ` needs source; send "" for an empty cell`
	case a.Action == deleteCell && a.Source != nil && *a.Source != "":
		return "delete takes no source; to give the cell another one, use replace"
	}
	return ""
}

func isNotebook(path string) bool {
	return strings.EqualFold(filepath.Ext(strings.TrimSpace(path)), ".ipynb")
}

// Deny implements Denier.
func (t *notebookEditTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *notebookEditTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, target, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	call, _ := agent.ToolEventFromContext(ctx)
	newID := strings.ToLower(rand.Text()[:8]) // one for the preview and for what is written
	var made cellChange
	out, err := t.state.changeFile(ctx, ac, fileEdit{
		op: notebookEditName, target: target,
		unread: func([]byte) CallOutput {
			return CallOutput{Content: staleReadMessage(notebookEditName, target.relPath, ac.ReadTracker, target.trackerKey), IsError: true}
		},
		change: func(content string) (changedText, *CallOutput) {
			var err error
			if made, err = args.apply(content, newID, ac.ReadTracker.renumberedFrom(target.trackerKey, call)); err != nil {
				return changedText{}, &CallOutput{Content: fmt.Sprintf("%s %s: %v", notebookEditName, target.relPath, err), IsError: true}
			}
			return made.changedText, nil
		},
	})
	if err == nil && !out.IsError && made.renumbered > 0 {
		ac.ReadTracker.renumber(target.trackerKey, call, made.renumbered)
	}
	return out, err
}

// jsonPart is a value in an object or a list of JSON: where in the text it stands, and
// its key in an object.
type jsonPart struct {
	key        string
	start, end int
}

// jsonParts lists the values of the object or list that stands at within in text.
func jsonParts(text string, within jsonPart) (parts []jsonPart, err error) {
	dec := json.NewDecoder(strings.NewReader(text[within.start:within.end]))
	opened, err := dec.Token()
	for err == nil && dec.More() {
		var p jsonPart
		if opened == json.Delim('{') {
			key, keyErr := dec.Token()
			if keyErr != nil {
				return nil, keyErr
			}
			p.key, _ = key.(string)
		}
		var value json.RawMessage
		if err = dec.Decode(&value); err == nil {
			p.end = within.start + int(dec.InputOffset())
			p.start = p.end - len(value)
			parts = append(parts, p)
		}
	}
	return parts, err
}

// openNotebook is a notebook with the places of its cells in the file. An edit replaces
// those bytes alone: decoded and written anew, the file would change everywhere.
type openNotebook struct {
	notebook
	text   string
	list   jsonPart   // the cells
	cells  []jsonPart // each of them
	hasIDs bool       // as notebooks do from format 4.5 on
	layout jsonLayout
}

func openNotebookText(text string) (nb openNotebook, err error) {
	if nb.notebook, err = decodeNotebook([]byte(text)); err != nil {
		return nb, fmt.Errorf("it is no valid notebook (%w); read_file with start_line shows its text, and edit_file repairs it", err)
	}
	top, err := jsonParts(text, jsonPart{end: len(text)})
	if err != nil {
		return nb, err
	}
	nb.text = text
	var major, minor int
	for _, p := range top {
		switch p.key {
		case "cells":
			nb.list = p
		case "nbformat":
			major, _ = strconv.Atoi(text[p.start:p.end])
		case "nbformat_minor":
			minor, _ = strconv.Atoi(text[p.start:p.end])
		}
	}
	nb.hasIDs = major > 4 || major == 4 && minor >= 5
	if nb.list.end > 0 {
		if nb.cells, err = jsonParts(text, nb.list); err != nil {
			return nb, err
		}
	}
	if nb.list.end == 0 || nb.Cells == nil || len(nb.cells) != len(nb.Cells) {
		return nb, errors.New(`it has no list of "cells", as notebooks have from format 4 on; change its JSON with edit_file`)
	}
	nb.layout = layoutOf(text, top)
	return nb, nil
}

// names are what the cells are called: by their id, or by their number, counted from 1,
// where they have none.
func (nb *notebook) names() []string {
	names := make([]string, len(nb.Cells))
	for i, c := range nb.Cells {
		names[i] = cmp.Or(string(c.ID), strconv.Itoa(i+1))
	}
	return names
}

// find returns the place of the cell called name. Cells from the number renumbered on have
// other numbers than the call knew.
func (nb *openNotebook) find(name string, renumbered int) (int, error) {
	names := nb.names()
	at := slices.Index(names, name)
	number, _ := strconv.Atoi(name)
	switch {
	case at < 0 && number >= 1 && number <= len(names):
		return 0, fmt.Errorf("cell %d goes by its id, which is %s", number, names[number-1])
	case at < 0:
		return 0, fmt.Errorf("it has no cell %q; read_file shows what each cell is called", name)
	case slices.Contains(names[at+1:], name):
		return 0, fmt.Errorf("two cells are called %s, one by its id and one by its number; change its JSON with edit_file", name)
	case nb.Cells[at].ID == "" && number >= renumbered:
		return 0, fmt.Errorf("not done, as an earlier call of this step gave the cells from number %d on new numbers; its answer has them, so send this one again with the number that the cell has now", renumbered)
	}
	return at, nil
}

// numbersFrom reports whether a cell from the place i on goes by its number, which is another
// one when a cell in front of it comes or goes.
func (nb *openNotebook) numbersFrom(i int) bool {
	for _, c := range nb.Cells[i:] {
		if c.ID == "" {
			return true
		}
	}
	return false
}

// cellChange is what notebook_edit makes of a notebook.
type cellChange struct {
	changedText
	renumbered int // the first number that is another cell's now, 0 for none
}

// apply makes the change in the notebook that content is. The preview shown for approval
// and the write both go through it.
func (a notebookEditArgs) apply(content, newID string, renumbered int) (out cellChange, err error) {
	nb, err := openNotebookText(content)
	if err != nil {
		return out, err
	}
	at, cell := 0, "" // where the cell is, or the new one goes; and what a person calls it
	if a.Cell != "" {
		if at, err = nb.find(string(a.Cell), renumbered); err != nil {
			return out, err
		}
		cell = strconv.Itoa(at + 1)
		if id := nb.Cells[at].ID; id != "" { // which Jupyter does not show
			cell += " (id " + string(id) + ")"
		}
	}
	if a.Action == insertCell {
		if a.Cell != "" {
			at++
		}
		out = nb.withNew(at, a.Type, *a.Source, newID)
	} else if kind := nb.Cells[at].Type; a.Type != "" && a.Type != kind {
		return out, fmt.Errorf("cell %s is a %s cell; to have a %s cell there, insert one behind it and delete this one", a.Cell, kind, a.Type)
	} else if a.Action == deleteCell {
		out = nb.without(at)
	} else if out, err = nb.withSource(at, *a.Source); err != nil {
		return out, fmt.Errorf("cell %s %w", a.Cell, err)
	}
	if len(out.content) > maxReadableFileBytes {
		return out, fmt.Errorf("the file would grow over the %d MiB that kode reads", maxReadableFileBytes>>20)
	}
	out.does = a.does(cell) + out.does
	out.shown = func(after string) (was, is string) {
		if a.Action != insertCell {
			was = string(nb.Cells[at].Source)
		}
		if a.Action == deleteCell {
			return was, ""
		}
		// A hook may have formatted the cell, or taken cells away.
		if now, err := openNotebookText(after); err == nil && at < len(now.Cells) {
			return was, string(now.Cells[at].Source)
		}
		return was, *a.Source
	}
	return out, nil
}

// spliced returns the text of the notebook with text in place of what stands from start to end.
func (nb *openNotebook) spliced(start, end int, text string) string {
	return nb.text[:start] + text + nb.text[end:]
}

// withSource gives the cell at i another source. What a code cell printed belongs to the old one.
func (nb *openNotebook) withSource(i int, source string) (out cellChange, err error) {
	cell := nb.Cells[i]
	if string(cell.Source) == source {
		return out, errors.New("has this source already; nothing was changed")
	}
	parts, err := jsonParts(nb.text, nb.cells[i])
	if err != nil {
		return out, err
	}
	if !slices.ContainsFunc(parts, func(p jsonPart) bool { return p.key == "source" }) {
		return out, errors.New("has no source that could be replaced; insert a new cell behind it and delete this one")
	}
	edited := *nb
	for _, p := range slices.Backward(parts) { // so that the places of those before stay right
		switch {
		case p.key == "source":
			edited.text = edited.spliced(p.start, p.end, nb.layout.source(source))
		case cell.Type != "code":
		case p.key == "outputs":
			edited.text = edited.spliced(p.start, p.end, "[]")
		case p.key == "execution_count":
			edited.text = edited.spliced(p.start, p.end, "null")
		}
	}
	out.content = edited.text
	if len(cell.Outputs) > 0 {
		out.does, out.note = " and clear its outputs", "the outputs of the cell came from its old source and are cleared"
	}
	return out, nil
}

// withNew puts a new cell in front of the one at i, or behind the last one. Its keys stand
// in the order that Jupyter writes them in.
func (nb *openNotebook) withNew(i int, kind, source, id string) (out cellChange) {
	l := nb.layout
	members := []string{l.member("cell_type", l.quoted(kind))}
	if kind == "code" {
		members = append(members, l.member("execution_count", "null"))
	}
	out.note = fmt.Sprintf("the new cell is number %d", i+1)
	if nb.hasIDs {
		members = append(members, l.member("id", l.quoted(id)))
		out.note += " and has the id " + id
	}
	members = append(members, l.member("metadata", "{}"))
	if kind == "code" {
		members = append(members, l.member("outputs", "[]"))
	}
	members = append(members, l.member("source", l.source(source)))

	cell := l.list(2, "{", "}", members)
	switch {
	case len(nb.cells) == 0:
		out.content = nb.spliced(nb.list.start, nb.list.end, l.list(1, "[", "]", []string{cell}))
	case i == 0:
		start := nb.cells[0].start
		out.content = nb.spliced(start, start, cell+l.comma+l.lineAt(2))
	default:
		end := nb.cells[i-1].end
		out.content = nb.spliced(end, end, l.comma+l.lineAt(2)+cell)
	}
	if nb.numbersFrom(i) {
		out.renumbered = i + 1
		out.note += fmt.Sprintf("; those behind it are now numbered from %d on", i+2)
	}
	return out
}

// without takes the cell at i away, with the comma that no longer divides anything.
func (nb *openNotebook) without(i int) (out cellChange) {
	switch {
	case len(nb.cells) == 1:
		out.content = nb.spliced(nb.list.start, nb.list.end, "[]")
	case i == 0:
		out.content = nb.spliced(nb.cells[0].start, nb.cells[1].start, "")
	default:
		out.content = nb.spliced(nb.cells[i-1].end, nb.cells[i].end, "")
	}
	if nb.numbersFrom(i + 1) {
		out.renumbered = i + 1
		out.note = fmt.Sprintf("the cells behind it are now numbered from %d on", i+1)
	}
	return out
}

// jsonLayout is how a JSON text is written, so that what is new in it looks like the rest.
type jsonLayout struct {
	line, indent string // the line end and the indentation of one level, both "" for a text in one line
	comma, colon string
	ascii        bool // other characters are written as \u escapes
}

// layoutOf reads the layout from the first members of the object that text is.
func layoutOf(text string, top []jsonPart) jsonLayout {
	l := jsonLayout{comma: ", ", colon: ":", ascii: escapesUnicode(text)}
	if strings.HasSuffix(text[:top[0].start], " ") {
		l.colon = ": "
	}
	if behind := text[top[0].end:]; strings.HasPrefix(behind, ",") && !strings.HasPrefix(behind, ", ") {
		l.comma = ","
	}
	_, before, _ := strings.Cut(text, "{")
	before, _, _ = strings.Cut(before, `"`) // what stands in front of the first key
	if at := strings.LastIndexByte(before, '\n'); at >= 0 {
		l.comma, l.line, l.indent = ",", "\n", before[at+1:]
		if strings.HasSuffix(before[:at], "\r") {
			l.line = "\r\n"
		}
	}
	return l
}

// escapesUnicode reports whether text writes characters beyond ASCII as \u escapes, as
// json.dump does unless it is told otherwise. A text that has none is taken for one that
// does not, which is how Jupyter writes.
func escapesUnicode(text string) bool {
	escaped := false
	for i := 0; i < len(text); i++ {
		switch {
		case text[i] >= utf8.RuneSelf:
			return false
		case text[i] == '\\':
			i++ // also over a backslash that is itself escaped
			if !escaped && strings.HasPrefix(text[i:], "u") {
				code, err := strconv.ParseUint(text[i+1:min(len(text), i+5)], 16, 16)
				escaped = err == nil && code >= utf8.RuneSelf
			}
		}
	}
	return escaped
}

// lineAt begins a line at a level of indentation.
func (l jsonLayout) lineAt(level int) string {
	return l.line + strings.Repeat(l.indent, level)
}

// list writes an object or a list that stands at a level, with its values one level below.
func (l jsonLayout) list(level int, opened, closed string, values []string) string {
	if len(values) == 0 {
		return opened + closed
	}
	return opened + l.lineAt(level+1) + strings.Join(values, l.comma+l.lineAt(level+1)) + l.lineAt(level) + closed
}

func (l jsonLayout) member(key, value string) string { return `"` + key + `"` + l.colon + value }

// source writes the source of a cell as Jupyter does, as a list of its lines.
func (l jsonLayout) source(source string) string {
	var lines []string
	for line := range strings.Lines(source) {
		lines = append(lines, l.quoted(line))
	}
	return l.list(3, "[", "]", lines)
}

func (l jsonLayout) quoted(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string has no error
	quoted := strings.TrimSuffix(b.String(), "\n")
	if !l.ascii {
		return quoted
	}
	b.Reset()
	for _, r := range quoted {
		if r < utf8.RuneSelf {
			b.WriteRune(r)
			continue
		}
		for _, unit := range utf16.AppendRune(nil, r) {
			_, _ = fmt.Fprintf(&b, `\u%04x`, unit)
		}
	}
	return b.String()
}

// renumbering says from which number on a call gave the cells of a notebook new ones. The
// calls behind it in the same step were written before that.
type renumbering struct{ step, index, from int }

// renumberedFrom returns the first number that is not what call takes it for.
func (t *ReadTracker) renumberedFrom(key string, call agent.ToolEvent) int {
	if t == nil {
		return math.MaxInt
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if last := t.renumbered[key]; last.from > 0 && last.step == call.Step && last.index < call.Index {
		return last.from
	}
	return math.MaxInt
}

func (t *ReadTracker) renumber(key string, call agent.ToolEvent, from int) {
	if t == nil {
		return
	}
	from = min(from, t.renumberedFrom(key, call))
	t.mu.Lock()
	defer t.mu.Unlock()
	t.renumbered[key] = renumbering{call.Step, call.Index, from}
}
