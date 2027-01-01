package ui

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// inlineFrame draws a block of lines below the cursor and redraws it in place.
// Each line is clipped to the terminal width and the rows it takes are counted
// by display width, so the next redraw moves up over exactly what was drawn.
type inlineFrame struct {
	out  io.Writer
	rows int // terminal rows the last draw occupied
	// below is how many of them are under the cursor, which waits in a line prompt.
	below int
}

func (f *inlineFrame) top(b *bytes.Buffer) {
	if up := f.rows - 1 - f.below; up > 0 {
		_, _ = fmt.Fprintf(b, "\x1b[%dA", up)
	}
	f.below = 0
	b.WriteString("\r\x1b[J")
}

func (f *inlineFrame) draw(lines []string, cols int) {
	var b bytes.Buffer
	f.top(&b)
	b.WriteString(hideCursor)
	rows := 0
	for i, ln := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		ln = clipStyled(ln, cols-1)
		b.WriteString(ln)
		rows += max(1, (visibleWidth(ln)+cols-1)/cols)
	}
	writeLive(f.out, b.Bytes(), rows)
	f.rows = rows
}

func (f *inlineFrame) erase() {
	if f.rows <= 0 {
		return
	}
	var b bytes.Buffer
	f.top(&b)
	b.WriteString(showCursor)
	writeLive(f.out, b.Bytes(), 0)
	f.rows = 0
}

// visibleWidth is the display width of s without its SGR escapes.
func visibleWidth(s string) int {
	return uniseg.StringWidth(promptSGR.ReplaceAllString(s, ""))
}

// clipStyled cuts s to at most w display columns, ending in "…" when it was
// cut. SGR escapes are kept and take no columns; a cut line ends with a reset.
func clipStyled(s string, w int) string {
	if visibleWidth(s) <= w {
		return s
	}
	var b strings.Builder
	used, styled := 0, false
	for s != "" {
		if s[0] == 0x1b {
			if loc := promptSGR.FindStringIndex(s); loc != nil && loc[0] == 0 {
				b.WriteString(s[:loc[1]])
				s = s[loc[1]:]
				styled = true
				continue
			}
		}
		cl, rest, _, _ := uniseg.FirstGraphemeClusterInString(s, -1)
		cw := max(1, uniseg.StringWidth(cl))
		if used+cw > w-1 {
			break
		}
		b.WriteString(cl)
		used += cw
		s = rest
	}
	b.WriteString("…")
	if styled {
		b.WriteString(sgrReset)
	}
	return b.String()
}

// enterDialogLocked switches the terminal to raw mode for an inline dialog,
// through rawMode so a panic still restores it; in fullscreen the view jumps
// to the bottom and the input box gives way to it. The caller holds inputMu,
// calls dialogShownLocked (or, for a line prompt, paints) after drawing the
// first frame and calls the returned restore.
func (e *Editor) enterDialogLocked(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.src.ctx = ctx
	restore, err := e.rawMode()
	if err != nil {
		return nil, fmt.Errorf("enable raw terminal: %w", err)
	}
	e.hideDock()
	e.screen.jumpToBottom()
	closed := e.menuOpens()
	return func() { closed(); restore() }, nil
}

// menuOpens counts a menu, a viewer or a question that stands open until closed.
func (e *Editor) menuOpens() (closed func()) {
	count := func(n int) {
		e.termMu.Lock()
		defer e.termMu.Unlock()
		e.menus += n
	}
	count(1)
	return func() { count(-1) }
}

// MenuOpen reports whether a menu, a viewer or a question stands open, so that esc leaves it.
func (p *Prompter) MenuOpen() bool {
	p.editor.termMu.Lock()
	defer p.editor.termMu.Unlock()
	return p.editor.menus > 0
}

// PickItem is one row of an arrow-key picker: a dim detail column, then the
// label. Both are shown on one line, cut to the terminal width.
type PickItem struct {
	Detail string
	Label  string
	// Note is drawn dim after the label (a model's context size, say).
	Note string
	// Current marks what is in use now: the cursor starts on it and it is
	// shown as "(current)".
	Current bool
	// Start has the cursor start here in place of on the current row, as when
	// the list comes back after a key.
	Start bool
	// Keys are the extra keys this row answers to besides Enter (see PickKey).
	Keys []PickKey
}

// PickKey is a single-letter action a picker row offers, such as d to remove
// it. While the filter is empty, a key any row offers acts on the highlighted
// row (when that row offers it) instead of starting the filter; "/" or any other
// letter starts it, and from then on every letter filters. The footer names the
// highlighted row's keys.
type PickKey struct {
	Key   rune
	Label string // footer hint after the key: "remove" shows "d to remove"
}

// Pick shows title and items as an arrow-key list and returns the index the
// user chose with Enter. ok is false when the user cancelled with Esc, when
// there is nothing to pick, or when no one can answer (headless); Ctrl+C
// cancels with ErrInputInterrupted.
func (p *Prompter) Pick(ctx context.Context, title string, items []PickItem) (int, bool, error) {
	idx, _, ok, err := p.PickKey(ctx, title, items)
	return idx, ok, err
}

// PickKey is Pick that also reports which of the row's Keys chose it; key is
// 0 when the row was chosen with Enter.
func (p *Prompter) PickKey(ctx context.Context, title string, items []PickItem) (idx int, key rune, ok bool, err error) {
	if len(items) == 0 || !p.CanAnswer() {
		return 0, 0, false, nil
	}
	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()
	return p.editor.runPicker(ctx, title, items)
}

func (e *Editor) runPicker(ctx context.Context, title string, items []PickItem) (int, rune, bool, error) {
	e.lockInput()
	defer e.unlockInput()

	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	defer restore()
	f, done := e.questionFrame()
	defer done()
	list := newPickList(items)
	list.leave = e.leaveHint()
	_ = e.discardTypeaheadLocked() // the user opens a list, and every key that comes once it is there is for it
	for shown := false; ; shown = true {
		cols, rows, _ := e.tty.Size()
		cols = drawnCols(cols)
		f.draw(e.withPage(pickerLines(e.styles, title, list, cols, rows-e.pageRows(cols, rows)), cols, rows), cols)
		if !shown {
			e.screen.paintNow()
		}

		if err := ctx.Err(); err != nil {
			return 0, 0, false, err
		}
		ev, readErr := e.readInputEvent()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return 0, 0, false, nil
			}
			return 0, 0, false, readErr
		}
		switch ev.kind {
		case keyEscape, keyCtrlD:
			return 0, 0, false, nil
		case keyCtrlC:
			return 0, 0, false, ErrInputInterrupted
		}
		if key, chosen := list.press(ev); chosen {
			return list.view[list.cursor], key, true, nil
		}
	}
}

// pickList is the rows of a picker, and what the user typed to filter them.
type pickList struct {
	items    []PickItem
	reserved map[rune]bool // the keys that any row offers
	view     []int         // the rows that the filter lets through
	cursor   int           // in view
	query    []rune
	// filtering is set while letters filter, also before the first one.
	filtering bool
	leave     string // what the hint says of esc
}

func newPickList(items []PickItem) *pickList {
	at := slices.IndexFunc(items, func(it PickItem) bool { return it.Start })
	if at < 0 {
		at = max(0, slices.IndexFunc(items, func(it PickItem) bool { return it.Current }))
	}
	return &pickList{items: items, reserved: reservedPickKeys(items), view: filterPickItems(items, ""), cursor: at}
}

// press does what the user pressed, and reports whether it chose the row under
// the cursor and with which key, 0 for Enter.
func (l *pickList) press(ev inputEvent) (key rune, chosen bool) {
	switch ev.kind {
	case keyUp:
		l.move(-1)
	case keyDown:
		l.move(1)
	case keyHome:
		l.cursor = 0
	case keyEnd:
		l.cursor = max(0, len(l.view)-1)
	case keyEnter:
		return 0, len(l.view) > 0
	case keyText:
		return l.typed(ev.text)
	case keyPaste: // it is for the filter, never for the keys of a row
		if !l.filtering && len(l.reserved) > 0 {
			ev.text = strings.TrimPrefix(ev.text, "/")
			l.filtering = true
		}
		l.edit(ev)
	case keyBackspace, keyCtrlU, keyCtrlW:
		l.edit(ev)
		l.filtering = len(l.query) > 0
	}
	return 0, false
}

func (l *pickList) move(by int) {
	if n := len(l.view); n > 0 {
		l.cursor = (l.cursor + n + by) % n
	}
}

// typed takes text for a key of the row under the cursor, or for the filter.
// Keys typed quickly arrive as one text.
func (l *pickList) typed(text string) (key rune, chosen bool) {
	if r, n := utf8.DecodeRuneInString(text); !l.filtering && len(l.reserved) > 0 {
		if r == '/' {
			l.filtering, text = true, text[n:]
		} else if strings.ReplaceAll(text, text[:n], "") == "" && l.reserved[r] { // pressed once or more
			return r, len(l.view) > 0 && slices.ContainsFunc(l.items[l.view[l.cursor]].Keys, func(k PickKey) bool { return k.Key == r })
		}
	}
	l.edit(inputEvent{kind: keyText, text: text})
	return 0, false
}

// edit changes the filter as the key does.
func (l *pickList) edit(ev inputEvent) {
	query := typedQuery(l.query, ev)
	l.filter(query)
}

func (l *pickList) filter(query []rune) {
	if len(query) == len(l.query) {
		return
	}
	l.query, l.filtering = query, true
	l.view, l.cursor = filterPickItems(l.items, string(query)), 0
}

// reservedPickKeys is the set of keys any row offers.
func reservedPickKeys(items []PickItem) map[rune]bool {
	keys := map[rune]bool{}
	for _, it := range items {
		for _, k := range it.Keys {
			keys[k.Key] = true
		}
	}
	return keys
}

// fitLabel cuts a row's label and the dim text after it to width: the
// trailing text goes first, then the label is cut with "…".
func fitLabel(label, tail string, width int) (string, string) {
	if width <= 1 {
		return "", ""
	}
	lw := uniseg.StringWidth(label)
	if lw >= width {
		return ellipsize(label, width), ""
	}
	if uniseg.StringWidth(tail) > width-lw {
		if width-lw > 3 {
			return label, shorten(tail, width-lw)
		}
		return label, ""
	}
	return label, tail
}

// detailCell keeps the caller's column padding (oneLine would collapse it)
// while still putting the text on one safe row.
func detailCell(s string) string {
	return TermSafe(strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s))
}

// filterPickItems returns the indexes of items whose detail or label contains
// query, ignoring case; an empty query keeps every item.
func filterPickItems(items []PickItem, query string) []int {
	q := strings.ToLower(strings.TrimSpace(query))
	view := make([]int, 0, len(items))
	for i, it := range items {
		if q == "" || strings.Contains(strings.ToLower(it.Detail+" "+it.Label), q) {
			view = append(view, i)
		}
	}
	return view
}

const (
	// maxPickNoteRows bounds what is told of the highlighted row under a list.
	maxPickNoteRows = 3
	// minPickNoteCols is the least that the notes need to stand in a column.
	minPickNoteCols = 12
)

// pickLayout is a picker drawn for a width, before its height is known.
type pickLayout struct {
	rows []string // one for each row in view
	// note is what the highlighted row has no room for, told under the list in
	// noteRows rows. They are as many for every row, so that the list stays where it
	// is while the cursor moves.
	note     []string
	noteRows int
}

// layoutPicks draws the rows in view, each on one line.
func layoutPicks(styles Styles, list *pickList, cols int) pickLayout {
	detailW, labelCol := 0, 0
	for _, it := range list.items {
		detailW = max(detailW, uniseg.StringWidth(detailCell(it.Detail)))
		labelCol = max(labelCol, uniseg.StringWidth(oneLine(it.Label)))
	}
	gap := "  "
	if detailW == 0 {
		gap = ""
	}
	room := cols - 1 - 4 - detailW - len(gap)
	if room-labelCol < minPickNoteCols {
		labelCol = 0 // each note follows its label
	}
	var out pickLayout
	for vi, at := range list.view {
		it := list.items[at]
		detail := detailCell(it.Detail)
		detail += strings.Repeat(" ", detailW-uniseg.StringWidth(detail))
		label, tail := oneLine(it.Label), ""
		if it.Note != "" {
			tail += "  " + oneLine(it.Note)
		}
		if it.Current {
			tail += "  (current)"
		}
		text := label
		if tail != "" {
			// Notes line up in one column after the longest label.
			label += strings.Repeat(" ", max(0, labelCol-uniseg.StringWidth(label)))
		}
		name, rest := fitLabel(label, tail, room)
		if name != label || rest != tail {
			full := strings.TrimSpace(tail)
			if name != label { // else it can be read in the list
				full = text + tail
			}
			more := capped(packParts(max(10, cols-1-6), strings.Split(full, hintSep)), maxPickNoteRows, max(10, cols-1-6))
			for i, row := range more {
				more[i] = styles.Dim(strings.TrimLeft(row, " ")) // two blanks set the last part apart
			}
			out.noteRows = max(out.noteRows, len(more))
			if vi == list.cursor {
				out.note = more
			}
		}
		if vi == list.cursor {
			out.rows = append(out.rows, "  "+styles.Accent("❯ "+detail+gap+name+rest))
		} else {
			out.rows = append(out.rows, "    "+styles.Dim(detail)+gap+name+styles.Dim(rest))
		}
	}
	if len(out.rows) == 0 {
		out.rows = []string{styles.Dim("    no matches")}
	}
	return out
}

// capped is rows of at most width columns, at most most of them, the last ending in "…"
// after a whole word when there are more.
func capped(rows []string, most, width int) []string {
	if len(rows) <= most {
		return rows
	}
	return append(rows[:most-1:most-1], shorten(rows[most-1]+" "+rows[most], width))
}

// hint is what the keys do. The position is told when the list is longer than its place.
func (l *pickList) hint(width, most int, position bool) []string {
	const nav = "↑/↓ to navigate"
	var parts []string
	if position {
		parts = append(parts, fmt.Sprintf("%d/%d", l.cursor+1, len(l.view)))
	}
	parts = append(parts, nav)
	if !l.filtering && len(l.view) > 0 {
		// The highlighted row's keys come early, so a narrow footer keeps them.
		for _, k := range l.items[l.view[l.cursor]].Keys {
			parts = append(parts, string(k.Key)+" "+k.Label)
		}
	}
	if len(l.reserved) > 0 { // what a key did stays
		parts = append(parts, "/ to filter", "enter to select", "esc to close")
	} else {
		parts = append(parts, "type to filter", "enter to select", cmp.Or(l.leave, escCancels))
	}
	return hintRows(width, most, nav, parts...)
}

// pickerLines renders the picker frame for the rows in view. When they do not
// fit the terminal height, a window of rows around the cursor is shown. The
// title, the highlighted row and the keys are always there: a short window
// loses the blank rows first, then what is told under the list.
func pickerLines(styles Styles, title string, list *pickList, cols, termRows int) []string {
	head := "  " + styles.Bold(oneLine(title))
	if list.filtering {
		filter := styles.Dim("  filter: ") + oneLine(string(list.query))
		if head += filter; visibleWidth(head) >= cols {
			head = filter // what is typed has to be seen
		}
	}
	l := layoutPicks(styles, list, cols)
	visible, blanks, mostHint := len(l.rows), 1, 4
	if termRows > 0 {
		mostHint = max(2, min(mostHint, termRows/4))
		if len(list.reserved) > 0 { // nobody guesses these
			mostHint += 2
		}
	}
	hint := list.hint(max(10, cols-3), mostHint, false)
	taken := func() int {
		n := 3 + len(hint) + l.noteRows + 2*blanks // the rule, the title and the row the cursor rests on
		if l.noteRows > 0 {
			n += blanks
		}
		return n
	}
	for _, position := range []bool{false, true} {
		if termRows <= 0 {
			break
		}
		hint = list.hint(max(10, cols-3), mostHint, position)
		if termRows-taken() < min(len(l.rows), 4) {
			blanks = 0
		}
		if termRows-taken() < min(len(l.rows), 2) {
			l.note, l.noteRows = nil, 0
		}
		if visible = max(1, min(len(l.rows), termRows-taken())); visible == len(l.rows) {
			break
		}
	}
	blank := make([]string, blanks)
	start := max(0, min(list.cursor-visible/2, len(l.rows)-visible))
	lines := slices.Concat([]string{styles.Dim(strings.Repeat("─", max(10, cols-1))), head}, blank, l.rows[start:start+visible])
	rowsEnd := len(lines)
	if l.noteRows > 0 {
		lines = append(lines, blank...)
		for i := range l.noteRows {
			row := ""
			if i < len(l.note) {
				row = "      " + l.note[i]
			}
			lines = append(lines, row)
		}
	}
	lines = append(lines, blank...)
	for _, row := range hint {
		lines = append(lines, styles.Dim("  "+row))
	}
	if list.filtering { // the frame keeps its height, so that the rows stay where the eyes are
		whole := newPickList(list.items)
		whole.leave = list.leave
		missing := len(pickerLines(styles, title, whole, cols, termRows)) - len(lines)
		lines = slices.Insert(lines, rowsEnd, make([]string, max(0, missing))...)
	}
	return lines
}

// oneLine makes untrusted text safe for a single terminal row: line breaks and
// tabs become spaces, runs of spaces collapse, and controls are escaped.
func oneLine(s string) string {
	return TermSafe(strings.Join(strings.Fields(s), " "))
}
