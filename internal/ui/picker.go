package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// inlineFrame draws a block of lines below the cursor and redraws it in place.
// Each line is clipped to the terminal width and the rows it takes are counted
// by display width, so the next redraw moves up over exactly what was drawn.
type inlineFrame struct {
	out  io.Writer
	rows int // terminal rows the last draw occupied
}

func (f *inlineFrame) top(b *bytes.Buffer) {
	if f.rows > 1 {
		_, _ = fmt.Fprintf(b, "\x1b[%dA", f.rows-1)
	}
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
	return restore, nil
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
	defer func() { _, _ = io.WriteString(e.out, showCursor) }()

	f := &inlineFrame{out: e.out}
	list := newPickList(items)
	for shown := false; ; shown = true {
		cols, rows, _ := e.tty.Size()
		if cols < 20 {
			cols = defaultTermWidth
		}
		f.draw(pickerLines(e.styles, title, list, cols, rows), cols)
		if !shown {
			e.dialogShownLocked()
		}

		if err := ctx.Err(); err != nil {
			f.erase()
			return 0, 0, false, err
		}
		ev, readErr := e.readInputEvent()
		if readErr != nil {
			f.erase()
			if errors.Is(readErr, io.EOF) {
				return 0, 0, false, nil
			}
			return 0, 0, false, readErr
		}
		switch ev.kind {
		case keyEscape, keyCtrlD:
			f.erase()
			return 0, 0, false, nil
		case keyCtrlC:
			f.erase()
			return 0, 0, false, ErrInputInterrupted
		}
		if key, chosen := list.press(ev); chosen {
			f.erase()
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
	case keyPaste:
		l.add(ev.text)
	case keyBackspace:
		l.filter(l.query[:max(0, len(l.query)-1)])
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
	l.add(text)
	return 0, false
}

// add puts text at the end of the filter.
func (l *pickList) add(text string) {
	l.filter(append(l.query, slices.DeleteFunc([]rune(text), func(r rune) bool { return !unicode.IsPrint(r) })...))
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
			return label, ellipsize(tail, width-lw)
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

// pickerLines renders the picker frame for the rows in view. When they do not
// fit the terminal height, a window of rows around the cursor is shown.
func pickerLines(styles Styles, title string, list *pickList, cols, termRows int) []string {
	items, view, cursor := list.items, list.view, list.cursor
	detailW, labelCol := 0, 0
	for _, it := range items {
		detailW = max(detailW, uniseg.StringWidth(detailCell(it.Detail)))
		labelCol = max(labelCol, uniseg.StringWidth(oneLine(it.Label)))
	}
	head := "  " + styles.Bold(oneLine(title))
	if list.filtering {
		head += styles.Dim("  filter: ") + oneLine(string(list.query))
	}
	lines := []string{
		styles.Dim(strings.Repeat("─", max(10, cols-1))),
		head,
		"",
	}
	const chrome = 6 // rule, title, blank, blank, hint, and the row the cursor rests on
	visible := len(view)
	if termRows > 0 {
		visible = max(1, min(visible, termRows-chrome))
	}
	if len(view) == 0 {
		lines = append(lines, styles.Dim("    no matches"))
		visible = 0
	}
	start := max(0, min(cursor-visible/2, len(view)-visible))
	for vi := start; vi < start+visible; vi++ {
		it := items[view[vi]]
		detail := detailCell(it.Detail)
		detail += strings.Repeat(" ", detailW-uniseg.StringWidth(detail))
		gap := "  "
		if detailW == 0 {
			gap = ""
		}
		tail := ""
		if it.Note != "" {
			tail += "  " + oneLine(it.Note)
		}
		if it.Current {
			tail += "  (current)"
		}
		label := oneLine(it.Label)
		if tail != "" {
			// Notes line up in one column after the longest label.
			label += strings.Repeat(" ", labelCol-uniseg.StringWidth(label))
		}
		name, rest := fitLabel(label, tail, cols-1-4-detailW-len(gap))
		if vi == cursor {
			lines = append(lines, "  "+styles.Accent("› "+detail+gap+name+rest))
		} else {
			lines = append(lines, "    "+styles.Dim(detail)+gap+name+styles.Dim(rest))
		}
	}
	parts := []string{"↑/↓ to navigate"}
	if !list.filtering && len(view) > 0 {
		// The highlighted row's keys come early, so a narrow footer keeps them.
		for _, k := range items[view[cursor]].Keys {
			parts = append(parts, string(k.Key)+" "+k.Label)
		}
	}
	if len(list.reserved) > 0 { // what a key did stays
		parts = append(parts, "/ filter", "enter select", "esc close")
	} else {
		parts = append(parts, "type to filter", "enter to select", "esc to cancel")
	}
	if visible < len(view) {
		parts = append([]string{fmt.Sprintf("%d/%d", cursor+1, len(view))}, parts...)
	}
	lines = append(lines, "", styles.Dim("  "+fitHint(max(10, cols-3), "↑/↓ to navigate", parts...)))
	return lines
}

// oneLine makes untrusted text safe for a single terminal row: line breaks and
// tabs become spaces, runs of spaces collapse, and controls are escaped.
func oneLine(s string) string {
	return TermSafe(strings.Join(strings.Fields(s), " "))
}
