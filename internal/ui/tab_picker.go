package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// PickRow is a row of a list with several tabs.
type PickRow struct {
	ID    string // what the choice gives back; a row that stands in two tabs has the same in both
	Label string
	From  string // the tab it belongs to, told where rows of several stand together
	// Cells are a few short facts, each in a column of its own.
	Cells []string
	Role  string // what it is in use for
	// Facts are told under the list while the cursor is on the row.
	Facts   []string
	Current bool
	Keys    []PickKey
}

// PickTab is one of the lists of a Tabs.
type PickTab struct {
	Name  string
	Count string // how many it has, or a sign that it has none
	Rows  []PickRow
	Note  string // a sentence about the whole list, such as why it is empty
	// Asks names a list that is still on its way, or does not come, where all are searched.
	Asks string
	// AnyName takes what is typed here for a name that no list knows.
	AnyName bool
}

// Tabs is a list with several tabs, of which some may come while it is open.
type Tabs struct {
	Title string
	Hint  string // what typing does
	Keep  int    // how many of the cells have to be seen at any width; a long label is cut for them
	// Lists are the tabs as they are now, and Changed tells that they are others. Need is called as
	// the user comes to a tab, and with -1 as they search in all of them.
	Lists   func() []PickTab
	Need    func(tab int)
	Changed <-chan struct{}
	// Tab and Row are where the cursor begins, and Query is what is searched at once.
	Tab   int
	Row   string
	Query string
	Said  string // what came of the last choice, told until the next key
}

// TabChoice is what was chosen: a row with Enter or one of its keys, or a name that was typed.
type TabChoice struct {
	Tab   int
	Row   string
	Typed string
	Key   rune
}

// PickTabs shows t. ok is false when the user left it, or when nobody can answer.
func (p *Prompter) PickTabs(ctx context.Context, t Tabs) (choice TabChoice, ok bool, err error) {
	if !p.CanAnswer() {
		return TabChoice{}, false, nil
	}
	ctx, closeList := p.openList(ctx, false)
	defer closeList(&err)
	return p.editor.runTabs(ctx, t)
}

func (e *Editor) runTabs(ctx context.Context, t Tabs) (TabChoice, bool, error) {
	e.lockInput()
	defer e.unlockInput()
	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return TabChoice{}, false, err
	}
	defer restore()
	f := &inlineFrame{out: e.out}
	defer f.erase()

	open, closed := context.WithCancel(ctx)
	defer closed()
	go func() {
		defer crash.Recover()
		for {
			select {
			case <-open.Done():
				return
			case <-t.Changed:
				e.src.poke()
			}
		}
	}()

	e.keysAtOnce()
	_ = e.discardTypeaheadLocked()
	l := newTabList(t)
	for shown := false; ; shown = true {
		cols, rows, _ := e.tty.Size()
		cols = drawnCols(cols)
		l.lists = t.Lists()
		l.refresh()
		f.draw(l.lines(e.styles, cols, rows), cols)
		if !shown {
			e.screen.paintNow()
		}
		if err := ctx.Err(); err != nil {
			return TabChoice{}, false, err
		}
		ev, err := e.nextKey()
		switch {
		case errors.Is(err, io.EOF):
			return TabChoice{}, false, nil
		case err != nil:
			return TabChoice{}, false, err
		case ev.kind == keyCtrlC:
			return TabChoice{}, false, ErrInputInterrupted
		case ev.kind == keyMouse && ev.mouse.wheel == 0:
			e.screenEvent(ev)
			continue
		case !e.isQuiet() && ev.text+string(rune(ev.kind)) != string(rune(keyText)): // see runPicker
			continue
		}
		if choice, done := l.press(ev); done {
			return choice, choice != TabChoice{}, nil
		}
	}
}

// tabRow is a row as it is shown, with the tab that it is from.
type tabRow struct {
	PickRow
	tab int
}

// tabList is what an open Tabs shows.
type tabList struct {
	t      Tabs
	lists  []PickTab
	tab    int
	rows   []tabRow
	cursor int
	at     map[string]string // where the cursor was in each tab
	query  []rune
	letter rune // a key of the row that waits for enter; another letter makes it the beginning of a search
	said   string
	// height is the most rows that the list had, so that the frame does not jump.
	height int
}

func newTabList(t Tabs) *tabList {
	l := &tabList{t: t, lists: t.Lists(), tab: t.Tab, at: map[string]string{}, query: []rune(t.Query), said: t.Said}
	l.tab = max(0, min(l.tab, len(l.lists)-1))
	l.at[l.lists[l.tab].Name] = t.Row
	t.Need(l.tab)
	if t.Query != "" {
		t.Need(-1)
	}
	l.show()
	return l
}

// show makes the rows of the tab or of the search, with the cursor where it was.
func (l *tabList) show() {
	l.rows = l.found()
	l.cursor = 0
	if len(l.query) > 0 {
		return
	}
	was := l.at[l.lists[l.tab].Name]
	at := slices.IndexFunc(l.rows, func(r tabRow) bool { return r.ID == was })
	if was == "" {
		at = slices.IndexFunc(l.rows, func(r tabRow) bool { return r.Current })
	}
	l.cursor = max(0, at)
}

// refresh takes lists that have come meanwhile. The cursor stays on its row.
func (l *tabList) refresh() {
	id := ""
	if l.cursor < len(l.rows) {
		id = l.rows[l.cursor].ID
	}
	moved := l.cursor > 0
	l.tab = min(l.tab, len(l.lists)-1) // there can be fewer once more is known
	l.rows = l.found()
	at := slices.IndexFunc(l.rows, func(r tabRow) bool { return r.ID == id })
	if at >= 0 && (moved || len(l.query) == 0) {
		l.cursor = at
	}
	l.cursor = max(0, min(l.cursor, len(l.rows)-1))
}

// found is the rows of the tab, or those of all tabs that have every word of the query. What begins
// with it comes first, and each model once.
func (l *tabList) found() []tabRow {
	words := strings.Fields(strings.ToLower(string(l.query)))
	if len(words) == 0 {
		out := make([]tabRow, len(l.lists[l.tab].Rows))
		for i, r := range l.lists[l.tab].Rows {
			out[i] = tabRow{r, l.tab}
		}
		return out
	}
	seen := map[string]bool{}
	ranks := make([][]tabRow, 3)
	var typed []tabRow
	if open := l.lists[l.tab]; open.AnyName { // the user came here for this one
		typed = []tabRow{{PickRow{Label: l.typedName(), From: open.Name, Facts: []string{"enter uses this name from " + open.Name + ", which lists nothing now"}}, l.tab}}
	}
	for tab, list := range l.lists {
		for _, r := range list.Rows {
			if rank := rankOf(r, words); rank < len(ranks) && !seen[r.ID] {
				seen[r.ID] = true
				ranks[rank] = append(ranks[rank], tabRow{r, tab})
			}
		}
	}
	for _, rows := range ranks { // the nearest names first, and the same one of several providers together
		slices.SortStableFunc(rows, func(a, b tabRow) int {
			return cmp.Or(cmp.Compare(min(a.tab, 1), min(b.tab, 1)), cmp.Compare(len(nameOf(a.Label)), len(nameOf(b.Label))), strings.Compare(nameOf(a.Label), nameOf(b.Label)))
		})
	}
	return append(typed, slices.Concat(ranks...)...)
}

// typedName is what is searched, as a name.
func (l *tabList) typedName() string { return strings.TrimSpace(string(l.query)) }

// nameOf is label without who has made the model, in lower case.
func nameOf(label string) string {
	return strings.ToLower(label[strings.LastIndex(label, "/")+1:])
}

// rankOf is how well words fit r: 0 where its name begins with the first, 1 where the name has all,
// 2 where one is in the name of its tab or begins one of its cells, and 3 where one is nowhere.
func rankOf(r PickRow, words []string) int {
	label, from := strings.ToLower(r.Label), strings.ToLower(r.From)
	rank := 1
	for _, w := range words {
		if strings.Contains(label, w) {
			continue
		}
		if !strings.Contains(from, w) && !slices.ContainsFunc(r.Cells, func(cell string) bool { return strings.HasPrefix(strings.ToLower(cell), w) }) {
			return 3
		}
		rank = 2
	}
	if rank == 1 && strings.HasPrefix(nameOf(r.Label), words[0]) {
		return 0
	}
	return rank
}

// press does what the user pressed. A letter that is a key of the row does nothing until enter, as it
// may as well begin a name. done closes the list.
func (l *tabList) press(ev inputEvent) (choice TabChoice, done bool) {
	if ev.kind == keyText && ev.text == "" {
		return TabChoice{}, false
	}
	l.said = ""
	letter := l.letter
	l.letter = 0
	switch ev.kind {
	case keyText, keyPaste:
		if letter != 0 {
			ev = inputEvent{kind: keyPaste, text: string(letter) + ev.text}
		}
		l.edit(ev)
	case keyBackspace, keyCtrlU, keyCtrlW:
		l.edit(ev)
	case keyEscape, keyCtrlD:
		if letter == 0 && len(l.query) == 0 {
			return TabChoice{}, true
		}
		l.endSearch()
	case keyEnter:
		return l.choose(letter)
	case keyLeft, keyShiftTab:
		l.turn(-1)
	case keyRight, keyTab:
		l.turn(1)
	default:
		l.move(ev)
	}
	return TabChoice{}, false
}

// endSearch goes from what was searched to its tab, with the cursor on the row that was found, so that
// its keys can be used.
func (l *tabList) endSearch() {
	if len(l.query) == 0 {
		return
	}
	if l.cursor < len(l.rows) && l.rows[l.cursor].ID != "" {
		row := l.rows[l.cursor]
		l.tab = row.tab
		l.at[l.lists[l.tab].Name] = row.ID
	}
	l.query = nil
	l.show()
}

// move takes the keys that go up and down.
func (l *tabList) move(ev inputEvent) {
	last, page := len(l.rows)-1, max(1, l.height-1)
	switch ev.kind {
	case keyUp:
		if l.cursor--; l.cursor < 0 {
			l.cursor = last
		}
	case keyDown:
		if l.cursor++; l.cursor > last {
			l.cursor = 0
		}
	case keyPageUp:
		l.cursor -= page
	case keyPageDown:
		l.cursor += page
	case keyMouse:
		l.cursor -= 3 * ev.mouse.wheel
	case keyHome, keyCtrlHome:
		l.cursor = 0
	case keyEnd, keyCtrlEnd:
		l.cursor = last
	}
	l.cursor = max(0, min(l.cursor, last))
}

// turn goes to another tab. While all are searched there is none.
func (l *tabList) turn(by int) {
	if len(l.query) > 0 || len(l.lists) < 2 {
		return
	}
	if l.cursor < len(l.rows) {
		l.at[l.lists[l.tab].Name] = l.rows[l.cursor].ID
	}
	l.tab = (l.tab + len(l.lists) + by) % len(l.lists)
	l.t.Need(l.tab)
	l.show()
}

// edit changes what is searched, unless the text is a key of the row.
func (l *tabList) edit(ev inputEvent) {
	r, n := utf8.DecodeRuneInString(ev.text)
	if ev.kind == keyText && len(l.query) == 0 && n > 0 && n == len(ev.text) && l.keyOf(r).Key != 0 {
		l.letter = r
		return
	}
	query := typedQuery(l.query, ev)
	if string(query) == string(l.query) {
		return
	}
	if len(l.query) == 0 {
		l.t.Need(-1)
	}
	l.query = query
	l.show()
}

// keyOf is what r does with the row under the cursor.
func (l *tabList) keyOf(r rune) PickKey {
	if l.cursor < len(l.rows) {
		for _, k := range l.rows[l.cursor].Keys {
			if k.Key == r {
				return k
			}
		}
	}
	return PickKey{}
}

// choose closes the list with the row under the cursor, or with the name that was typed.
func (l *tabList) choose(key rune) (TabChoice, bool) {
	if l.cursor >= len(l.rows) {
		return TabChoice{}, false
	}
	if row := l.rows[l.cursor]; row.ID != "" {
		return TabChoice{Tab: l.tab, Row: row.ID, Key: key}, true
	}
	return TabChoice{Tab: l.tab, Typed: l.typedName()}, true
}

// hintHeight is how many rows there are for what the keys do.
const hintHeight = 2

// lines are the rows of the frame. What is above and below the list has a place of its own, so that
// nothing jumps while lists come or the cursor moves.
func (l *tabList) lines(styles Styles, cols, termRows int) []string {
	width := max(10, cols-1)
	head := []string{styles.Dim(strings.Repeat("─", width)), l.head(styles, width)}
	if len(l.lists) > 1 {
		head = append(head, l.tabsRow(styles, width))
	}
	facts := 2
	room := termRows - len(head) - hintHeight - facts - 4 // the note, the row the cursor rests on, and two blank ones
	if room < 3 {
		facts, room = 0, room+facts+2
	}
	l.height = max(1, min(max(l.height, len(l.rows), 3), max(1, room)))
	lines := append(head, "  "+styles.Dim(ellipsize(oneLine(l.note()), width-2)))
	if facts > 0 {
		lines = append(lines, "")
	}
	lines = append(lines, l.window(styles, width)...)
	if facts > 0 {
		lines = append(append(lines, ""), l.facts(styles, width, facts)...)
	}
	hint := l.hint(max(10, cols-3))
	for _, row := range hint {
		lines = append(lines, styles.Dim("  "+row))
	}
	return append(lines, make([]string, hintHeight-len(hint))...)
}

func (l *tabList) head(styles Styles, width int) string {
	title, right := "  "+styles.Bold(oneLine(l.t.Title)), styles.Dim(l.t.Hint)
	if typed := string(l.query); typed != "" {
		const label = "  search: "
		title += styles.Dim(label) + oneLine(typed)
		if visibleWidth(title) >= width { // what is typed has to be seen, and its end before all
			clusters := splitGraphemes(oneLine(typed))
			for len(clusters) > 1 && uniseg.StringWidth(label+strings.Join(clusters, "")) >= width {
				clusters = clusters[1:]
			}
			title = styles.Dim(label) + strings.Join(clusters, "")
		}
		return title
	}
	if gap := width - visibleWidth(title) - visibleWidth(right); gap >= 2 {
		return title + strings.Repeat(" ", gap) + right
	}
	return title
}

// tabsRow names the tabs. Where they have no room, those around the open one are named.
func (l *tabList) tabsRow(styles Styles, width int) string {
	const sep = " │ "
	names := make([]string, len(l.lists))
	for i, t := range l.lists {
		names[i] = oneLine(strings.TrimSpace(t.Name + " " + t.Count))
	}
	from, to := l.tab, l.tab+1
	fits := func(from, to int) bool {
		return uniseg.StringWidth(strings.Join(names[from:to], sep)) <= width-6
	}
	for grown := true; grown; {
		grown = false
		if to < len(names) && fits(from, to+1) {
			to, grown = to+1, true
		}
		if from > 0 && fits(from-1, to) {
			from, grown = from-1, true
		}
	}
	shown := make([]string, 0, to-from)
	for i := from; i < to; i++ {
		switch {
		case i != l.tab || len(l.query) > 0:
			shown = append(shown, styles.Dim(names[i]))
		case styles.NoColor():
			shown = append(shown, "["+names[i]+"]")
		default:
			shown = append(shown, styles.Accent(names[i]))
		}
	}
	row := strings.Join(shown, styles.Dim(sep))
	if from > 0 {
		row = styles.Dim("‹ ") + row
	}
	if to < len(names) {
		row += styles.Dim(" ›")
	}
	return "  " + row
}

// note is the sentence over the list.
func (l *tabList) note() string {
	if len(l.query) == 0 {
		return l.lists[l.tab].Note
	}
	out := fmt.Sprintf("%d found", len(l.rows))
	if len(l.rows) == 0 {
		out = "nothing found"
	}
	for _, t := range l.lists {
		if t.Asks != "" {
			out += hintSep + t.Asks
		}
	}
	return out
}

// window draws the rows around the cursor.
func (l *tabList) window(styles Styles, width int) []string {
	from := max(0, min(l.cursor-l.height/2, len(l.rows)-l.height))
	to := min(len(l.rows), from+l.height)
	columns := l.columns(width)
	out := make([]string, 0, l.height)
	for i := from; i < to; i++ {
		out = append(out, l.row(styles, l.rows[i], columns, width, i == l.cursor))
	}
	return append(out, make([]string, l.height-len(out))...)
}

// tabColumns are the widths of the columns, over all rows so that they stay while the cursor moves.
type tabColumns struct {
	label, from, role int
	cells             []int
	skip              int // how many of the first cells have no room
}

func (l *tabList) columns(width int) tabColumns {
	var c tabColumns
	// Where there is little room, what is under the list tells it of the row under the cursor.
	tell := len(l.query) > 0 || l.tab == 0 && len(l.lists) > 2 && width >= 90
	c.skip = 0
	if width < 72 && l.t.Keep > 1 {
		c.skip = 1
	}
	for _, r := range l.rows {
		c.label, c.role = max(c.label, uniseg.StringWidth(r.Label)), max(c.role, uniseg.StringWidth(r.Role))
		if tell {
			c.from = max(c.from, uniseg.StringWidth(r.From))
		}
		for i, cell := range r.Cells {
			if i == len(c.cells) {
				c.cells = append(c.cells, 0)
			}
			c.cells[i] = max(c.cells[i], uniseg.StringWidth(cell))
		}
	}
	c.from = min(c.from, 12)
	taken := 4 + 2 // the cursor, and what is between the columns
	if c.from > 0 {
		taken += 2 + c.from
	}
	for _, w := range c.cells[min(len(c.cells), c.skip):min(len(c.cells), l.t.Keep)] {
		taken += w + len(hintSep) - 1
	}
	if c.role > 0 {
		taken += 2 + c.role
	}
	c.label = min(c.label, max(16, width-taken))
	return c
}

func (l *tabList) row(styles Styles, r tabRow, c tabColumns, width int, here bool) string {
	label := pad(WithoutMiddle(oneLine(r.Label), c.label), c.label)
	rest := ""
	if c.from > 0 {
		rest += "  " + pad(ellipsize(oneLine(r.From), c.from), c.from)
	}
	before, kept := false, 0
	for i, cell := range r.Cells {
		if i < c.skip {
			continue
		}
		switch {
		case before && cell != "":
			rest += hintSep
		case i > c.skip:
			rest += "   "
		default:
			rest += "  "
		}
		rest += pad(oneLine(cell), c.cells[i])
		before = before || cell != ""
		if i == l.t.Keep-1 {
			kept = len(rest)
		}
	}
	role := ""
	if r.Role != "" {
		role = "  " + oneLine(r.Role)
	}
	if r.Current {
		role += "  (current)"
	}
	rest = strings.TrimRight(rest, " ")
	if room := width - 4 - c.label - uniseg.StringWidth(role); uniseg.StringWidth(rest) > room && kept > 0 && kept < len(rest) {
		rest = strings.TrimRight(rest[:kept], " ") // the cells behind those that are kept go first
	}
	if r.Role != "" && uniseg.StringWidth(rest+role) > width-4-c.label {
		role = "  " + oneLine(r.Role)
	}
	label, rest = fitLabel(label, rest+role, width-4)
	if here {
		return "  " + styles.Accent("❯ "+label+rest)
	}
	return "    " + label + styles.Dim(rest)
}

// WithoutMiddle shortens s to width columns, for what differs at its end: the names of models, which begin
// with who has made them, and commands, which begin with the same folder.
func WithoutMiddle(s string, width int) string {
	if uniseg.StringWidth(s) <= width {
		return s
	}
	clusters := splitGraphemes(s)
	from, to := 0, len(clusters)
	for used := 1; from < to; {
		at := to - 1
		if from*2 < len(clusters)-to {
			at = from
		}
		if used += uniseg.StringWidth(clusters[at]); used > width {
			break
		}
		if at == from {
			from++
		} else {
			to--
		}
	}
	return strings.Join(clusters[:from], "") + "…" + strings.Join(clusters[to:], "")
}

func pad(s string, width int) string {
	return s + strings.Repeat(" ", max(0, width-uniseg.StringWidth(s)))
}

// facts is all that is known of the row under the cursor, in rows rows.
func (l *tabList) facts(styles Styles, width, rows int) []string {
	out := make([]string, 0, rows)
	if k := l.keyOf(l.letter); k.Key != 0 || l.said != "" {
		text := l.said
		if k.Key != 0 {
			text = k.Label + ": " + k.Does
		}
		for _, row := range capped(wrapWords(oneLine(text), width-4), rows, width-4) {
			out = append(out, "    "+row)
		}
	} else if l.cursor < len(l.rows) {
		r := l.rows[l.cursor]
		parts := make([]string, 0, len(r.Facts)+1)
		if l.columns(width).label < uniseg.StringWidth(r.Label) {
			parts = append(parts, oneLine(r.Label))
		}
		for _, f := range r.Facts {
			parts = append(parts, oneLine(f))
		}
		for _, row := range capped(packParts(width-4, parts), rows, width-4) {
			out = append(out, "    "+styles.Dim(row))
		}
	}
	return append(out, make([]string, rows-len(out))...)
}

func (l *tabList) hint(width int) []string {
	if k := l.keyOf(l.letter); k.Key != 0 {
		return hintRows(width, hintHeight, "", "enter to do it", "more letters search", "esc to leave it")
	}
	parts := []string{cmp.Or(l.place(), "↑/↓ to choose"), "enter to use"}
	if l.cursor < len(l.rows) && len(l.query) == 0 {
		for _, k := range l.rows[l.cursor].Keys {
			parts = append(parts, string(k.Key)+" "+k.Label)
		}
	}
	if len(l.query) > 0 {
		return hintRows(width, hintHeight, "", append(parts, "esc to go to its provider")...)
	}
	if len(l.lists) > 1 {
		parts = append(parts, "←/→ other provider")
	}
	return hintRows(width, hintHeight, "", append(parts, "esc to close")...)
}

// place says where the cursor is in a list that is longer than its window.
func (l *tabList) place() string {
	if len(l.rows) <= l.height {
		return ""
	}
	return fmt.Sprintf("%d/%d", l.cursor+1, len(l.rows))
}
