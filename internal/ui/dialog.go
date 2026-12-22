package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// dialogOption is one numbered answer of an approval dialog.
type dialogOption struct {
	label  string
	choice Choice
	// feedback marks the "No, and tell kode what to do differently" row:
	// choosing it opens a one-line input whose text goes back to the model.
	feedback bool
}

// approvalDialog is a question in a box, as Claude Code asks for permission:
// a title, what is asked about, why, and numbered answers chosen with the
// arrows, a number, y, n or Esc. It is drawn in the live region (the bottom
// of the screen in both renderers) and erased once answered.
type approvalDialog struct {
	title string
	// body returns the styled rows of what is asked about, each at most
	// width columns; nil when there is nothing to show.
	body func(width int) []string
	// maxBody caps the body rows shown; the rest are counted in a "+N lines
	// (v to view)" row and v prints them all. 0 leaves only the screen height.
	maxBody  int
	notes    []string // dim lines under the body, such as the reason for asking
	question string
	options  []dialogOption
}

// noOption is the answer n and Esc pick: the last option, a refusal.
func (d *approvalDialog) noOption() int { return len(d.options) - 1 }

// dialogState is what the user has done so far in a dialog.
type dialogState struct {
	cursor  int
	typing  bool     // the feedback input is open
	typed   []string // its grapheme clusters
	ignored int      // keys dropped because they were typed before the dialog showed
}

// dialogMinCols is the narrowest box drawn; a narrower terminal clips it.
const dialogMinCols = 24

// boxChars are the corners and edges of the box: rounded lines, or ASCII
// without colors (NO_COLOR, dumb terminals).
func boxChars(styles Styles) (tl, tr, bl, br, h, v string) {
	if styles.NoColor() {
		return "+", "+", "+", "+", "-", "|"
	}
	return "╭", "╮", "╰", "╯", "─", "│"
}

// lines lays the dialog out for a terminal cols wide and termRows tall (0:
// unknown): the title, the body, the notes and the question with its
// answers, a blank row between them, in a box that spans the width short of
// the last column. The body loses rows until the box fits the height with a
// row to spare. It also returns how many body rows are hidden and all of them.
func (d *approvalDialog) lines(styles Styles, cols, termRows int, st *dialogState) (out []string, hidden int, all []string) {
	cols = max(cols, dialogMinCols)
	inner := cols - 1 - 4 // "│ " and " │"
	wrapped := func(text string, style func(string) string) []string {
		var rows []string
		for _, r := range wrapWords(oneLine(text), inner) {
			rows = append(rows, style(r))
		}
		return rows
	}

	var title, notes, ask []string
	if t := strings.TrimSpace(d.title); t != "" {
		title = wrapped(t, styles.Bold)
	}
	for _, n := range d.notes {
		if strings.TrimSpace(n) != "" {
			notes = append(notes, wrapped(n, styles.Dim)...)
		}
	}
	if st.typing {
		ask = wrapped("Tell kode what to do differently", styles.Bold)
		ask = append(ask, styles.Accent(dialogCursor(styles))+caretField(st.typed, len(st.typed), inner-2, styles))
		ask = append(ask, wrapped("enter to send · esc to decline without a note", styles.Dim)...)
	} else {
		ask = wrapped(d.question, styles.Bold)
		for i, o := range d.options {
			num := fmt.Sprintf("%d. ", i+1)
			label := o.label
			if i == d.noOption() && len(d.options) > 1 {
				label += " (esc)"
			}
			for j, r := range wrapWords(oneLine(label), inner-2-len(num)) {
				lead := "  " + strings.Repeat(" ", len(num))
				if j == 0 {
					lead = "  " + num
				}
				switch {
				case i != st.cursor:
					ask = append(ask, lead+r)
				case j == 0:
					ask = append(ask, styles.Accent(dialogCursor(styles)+num+r))
				default:
					ask = append(ask, styles.Accent(lead+r))
				}
			}
		}
	}
	if st.ignored > 0 {
		ask = append(ask, styles.Dim(fmt.Sprintf("(ignored %d %s typed too early)", st.ignored, plural(st.ignored, "key", "keys"))))
	}

	var body []string
	if d.body != nil {
		all = d.body(inner)
		body = all
		limit := len(all)
		if d.maxBody > 0 {
			limit = min(limit, d.maxBody)
		}
		if termRows > 0 {
			// The box keeps a row free under it so its top never scrolls away.
			chrome := 2 + 1 + len(title) + len(notes) + len(ask) + 3 // borders, spare row, rows, blank rows
			limit = min(limit, max(2, termRows-chrome))
		}
		if len(all) > limit {
			hidden = len(all) - (limit - 1)
			body = append(all[:limit-1:limit-1], styles.Dim(fmt.Sprintf("+%d %s (v to view)", hidden, plural(hidden, "line", "lines"))))
		}
	}

	var rows []string
	for _, section := range [][]string{title, body, notes, ask} {
		if len(section) == 0 {
			continue
		}
		if len(rows) > 0 {
			rows = append(rows, "")
		}
		rows = append(rows, section...)
	}
	tl, tr, bl, br, h, v := boxChars(styles)
	edge := styles.Accent
	out = append(out, edge(tl+strings.Repeat(h, inner+2)+tr))
	for _, r := range rows {
		r = clipStyled(r, inner)
		out = append(out, edge(v)+" "+r+strings.Repeat(" ", max(0, inner-visibleWidth(r)))+" "+edge(v))
	}
	out = append(out, edge(bl+strings.Repeat(h, inner+2)+br))
	return out, hidden, all
}

// dialogCursor marks the highlighted option and the feedback input.
func dialogCursor(styles Styles) string {
	if styles.NoColor() {
		return "> "
	}
	return "❯ "
}

// runDialog shows d until it is answered and returns the chosen option's
// Choice and, for the feedback option, the text typed (empty: a plain no).
// The box is painted before keys typed earlier are dropped, so none can
// answer it. Ctrl+C returns ErrInputInterrupted; Ctrl+D or the end of the
// input pick the refusal.
func (e *Editor) runDialog(ctx context.Context, d *approvalDialog) (Choice, string, error) {
	e.lockInput()
	defer e.unlockInput()

	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return ChoiceNo, "", err
	}
	defer restore()
	_, _ = io.WriteString(e.out, enablePasteANSI)
	defer func() { _, _ = io.WriteString(e.out, disablePasteANSI+showCursor) }()

	no := d.options[d.noOption()].choice
	st := &dialogState{}
	f := &inlineFrame{out: e.out}
	var hidden int
	var all []string
	draw := func() {
		cols, rows, _ := e.tty.Size()
		if cols < 20 {
			cols = defaultTermWidth
		}
		var lines []string
		lines, hidden, all = d.lines(e.styles, cols, rows, st)
		f.draw(lines, cols)
	}
	draw()
	e.screen.paintNow()
	if st.ignored = e.discardTypeaheadLocked(); st.ignored > 0 {
		draw()
	}
	e.waitForQuiet(true)

	for {
		if err := ctx.Err(); err != nil {
			f.erase()
			return no, "", err
		}
		ev, readErr := e.readAnswer(e.readInputEvent, func(keys int) { st.ignored += keys; draw() })
		if readErr != nil {
			f.erase()
			if errors.Is(readErr, io.EOF) {
				return no, "", nil
			}
			return no, "", readErr
		}
		if ev.kind == keyCtrlC {
			f.erase()
			return no, "", ErrInputInterrupted
		}
		if st.typing {
			switch ev.kind {
			case keyEnter:
				f.erase()
				return no, strings.TrimSpace(strings.Join(st.typed, "")), nil
			case keyEscape, keyCtrlD:
				f.erase()
				return no, "", nil
			case keyBackspace:
				if n := len(st.typed); n > 0 {
					st.typed = st.typed[:n-1]
				}
			case keyCtrlU:
				st.typed = nil
			case keyText, keyPaste:
				text := ev.text
				if ev.kind == keyPaste {
					text = strings.Join(strings.Fields(text), " ")
				}
				if len(strings.Join(st.typed, ""))+len(text) <= maxAskCustomBytes {
					st.typed = append(st.typed, splitGraphemes(text)...)
				}
			}
			draw()
			continue
		}

		if ev.kind == keyText {
			// Keys typed quickly arrive as one event: each answers in turn,
			// and what follows the opening of the note goes into it.
			for i, r := range ev.text {
				pick := d.keyOption(r, hidden > 0)
				if pick == viewKey {
					f.erase()
					d.printAll(e.out, all)
					continue
				}
				if pick < 0 {
					continue
				}
				st.cursor = pick
				if !d.options[pick].feedback {
					f.erase()
					return d.options[pick].choice, "", nil
				}
				st.typing = true
				st.typed = splitGraphemes(ev.text[i+utf8.RuneLen(r):])
				break
			}
			draw()
			continue
		}
		pick := -1
		switch ev.kind {
		case keyUp:
			st.cursor = (st.cursor + len(d.options) - 1) % len(d.options)
		case keyDown, keyTab:
			st.cursor = (st.cursor + 1) % len(d.options)
		case keyEnter:
			pick = st.cursor
		case keyEscape:
			pick = d.noOption()
		case keyCtrlD:
			f.erase()
			return no, "", nil
		}
		if pick >= 0 {
			st.cursor = pick
			if !d.options[pick].feedback {
				f.erase()
				return d.options[pick].choice, "", nil
			}
			st.typing = true
		}
		draw()
	}
}

// dialogShownLocked runs once a dialog's first frame is drawn: the frame is
// painted, then keys typed before it are dropped, so none can answer it.
func (e *Editor) dialogShownLocked() {
	e.screen.paintNow()
	_ = e.discardTypeaheadLocked()
}

// waitForQuiet starts the time an open dialog takes no answer when the agent
// opened it: the user may have been typing something else as it appeared.
func (e *Editor) waitForQuiet(agentOpened bool) {
	e.quietUntil = time.Time{}
	if agentOpened {
		e.quietUntil = e.now().Add(e.dialogQuiet)
	}
}

// tooEarly returns how many keys ev has that cannot be meant for the open
// dialog, as the keyboard has not been quiet for long enough since it appeared.
// Each of them starts the wait again. Ctrl+C always counts.
func (e *Editor) tooEarly(ev inputEvent) int {
	if !e.now().Before(e.quietUntil) || ev.kind == keyCtrlC || ev.kind == keyMouse || (ev.kind == keyText && ev.text == "") {
		return 0
	}
	e.waitForQuiet(true)
	return max(1, utf8.RuneCountInString(ev.text))
}

// readAnswer returns the next key from read that can answer the open dialog;
// early is told about those that cannot.
func (e *Editor) readAnswer(read func() (inputEvent, error), early func(keys int)) (inputEvent, error) {
	for {
		ev, err := read()
		if err != nil {
			return ev, err
		}
		n := e.tooEarly(ev)
		if n == 0 {
			return ev, nil
		}
		early(n)
	}
}

// viewKey is what keyOption returns for v when part of the body is hidden.
const viewKey = -2

// keyOption maps a typed key to the option it picks: a number, y for the
// first, n for the refusal; viewKey for v when canView; -1 for anything else.
func (d *approvalDialog) keyOption(r rune, canView bool) int {
	switch r = unicode.ToLower(r); {
	case r >= '1' && r <= '9' && int(r-'0') <= len(d.options):
		return int(r - '1')
	case r == 'y':
		return 0
	case r == 'n':
		return d.noOption()
	case r == 'v' && canView:
		return viewKey
	}
	return -1
}

// printAll prints every body row above the box, into the conversation the
// user can scroll; the box is drawn again under it.
func (d *approvalDialog) printAll(out io.Writer, rows []string) {
	markBlock(out, false)
	var b strings.Builder
	for _, r := range rows {
		b.WriteString("  " + r + "\r\n")
	}
	_, _ = io.WriteString(out, b.String())
}

// commandRows lays a shell command out for a dialog body: lightly
// highlighted, every line on rows of its own, a line too long for one row
// wrapped onto rows indented under it (so a wrapped row never reads as a
// new line), and runs of blank lines collapsed to one marker.
func commandRows(command string, width int, styles Styles) []string {
	lines := strings.Split(strings.ReplaceAll(command, "\r\n", "\n"), "\n")
	indent := "  "
	var out []string
	for i := 0; i < len(lines); {
		j := i
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j-i >= frameBlankRun {
			out = append(out, styles.Dim(fmt.Sprintf("… %d blank lines …", j-i)))
			i = j
			continue
		}
		safe := TermSafe(expandTabs(lines[i]))
		for k, row := range wrapCodeSpans(highlightCodeLine("sh", safe), max(1, width-len(indent))) {
			text := spansText(row, styles)
			if k > 0 {
				text = indent + text
			}
			out = append(out, text)
		}
		i++
	}
	return out
}

// frameBlankRun blank lines in a row collapse to one marker.
const frameBlankRun = 3

// spansText draws highlighted spans, plain without colors.
func spansText(spans []styledSpan, styles Styles) string {
	var b strings.Builder
	for _, sp := range spans {
		codes := ""
		if !styles.NoColor() {
			codes = sgrPrefixForStyle(sp.style)
		}
		if codes == "" {
			b.WriteString(sp.text)
			continue
		}
		b.WriteString(codes + sp.text + sgrReset)
	}
	return b.String()
}

// diffRows lays a diff out for a dialog body: hunk headers dim, removed
// lines red, added green, each wrapped to width. The file headers are left
// out; the title names the file.
func diffRows(path, oldContent, newContent string, width int, styles Styles) []string {
	lines, _ := diffLines(path, oldContent, newContent, -1)
	var out []string
	for _, l := range lines {
		if l.kind == diffMeta && (strings.HasPrefix(l.text, "--- ") || strings.HasPrefix(l.text, "+++ ")) {
			continue
		}
		for _, seg := range wrapCells(TermSafe(expandTabs(l.text)), width) {
			out = append(out, styleDiffLine(diffOp{kind: l.kind, text: seg}, styles))
		}
	}
	return out
}

// textRows wraps untrusted lines to width for a dialog body.
func textRows(width int, lines ...string) []string {
	var out []string
	for _, l := range lines {
		out = append(out, wrapCells(oneLine(l), width)...)
	}
	return out
}
