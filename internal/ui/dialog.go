package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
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
	about string // what a list of sessions says instead of the title, if anything
	// body returns the styled rows of what is asked about, each at most
	// width columns; nil when there is nothing to show.
	body func(width int) []string
	// maxBody caps the body rows shown; the rest are counted in a "+N lines
	// (v to view)" row and v prints them all. 0 leaves only the screen height.
	maxBody  int
	notes    []string // dim lines under the body, such as the reason for asking
	question string
	options  []dialogOption
	start    int // the option that the cursor is on at first
}

// noOption is the answer n and Esc pick: the last option, a refusal.
func (d *approvalDialog) noOption() int { return len(d.options) - 1 }

// dialogState is what the user has done so far in a dialog.
type dialogState struct {
	cursor  int
	typing  bool     // the feedback input is open
	typed   []string // its grapheme clusters
	full    bool     // the end of what was typed or pasted last did not fit in it
	ignored int      // keys dropped because they were typed before the dialog showed
	// canLeave says that the user can go and the dialog stays open.
	canLeave bool
}

// backspace removes the last cluster of the note.
func (st *dialogState) backspace() {
	st.full = false
	if n := len(st.typed); n > 0 {
		st.typed = st.typed[:n-1]
	}
}

// appendText adds a key's text to the note, cut to the most it takes. A paste
// is flattened to one line first; full says that some was left out.
func (st *dialogState) appendText(paste bool, text string) {
	if paste {
		text = strings.Join(strings.Fields(text), " ")
	}
	fits := cutGraphemes(text, max(0, maxAskCustomBytes-len(strings.Join(st.typed, ""))))
	st.full = len(fits) < len(text)
	st.typed = append(st.typed, splitGraphemes(fits)...)
}

const (
	// dialogMinCols is the narrowest box drawn; a narrower terminal clips it.
	dialogMinCols = 24
	// dialogChrome is the rows of the box that hold no text: two borders, three
	// blank rows between its parts, and the row kept free under it so its top
	// never scrolls away.
	dialogChrome = 6
	// dialogMinBody is how many rows of what is asked about come before a long
	// title, reason or question.
	dialogMinBody = 4
	// dialogCapRows is what is left of a text that would push them out.
	dialogCapRows = 3
)

// capRows cuts rows to dialogCapRows and says how many are left out.
func capRows(rows []string, styles Styles) []string {
	if len(rows) <= dialogCapRows {
		return rows
	}
	kept := dialogCapRows - 1
	return append(rows[:kept:kept], styles.Dim(fmt.Sprintf("… +%d lines (v to view)", len(rows)-kept)))
}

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
// row to spare; texts around it that are too long to leave it any are cut first.
// It also returns how many rows are hidden and, for v, all of them.
func (d *approvalDialog) lines(styles Styles, cols, termRows int, st *dialogState) (out []string, hidden int, all []string) {
	cols = max(cols, dialogMinCols)
	inner := cols - 1 - 4 // "│ " and " │"

	title := styledRows(SingleLineTermSafe(strings.TrimSpace(d.title)), inner, styles.Bold)
	var notes, question []string
	for _, n := range d.notes {
		notes = append(notes, styledRows(oneLine(n), inner, styles.Dim)...)
	}
	if !st.typing {
		question = styledRows(oneLine(d.question), inner, styles.Bold)
	}
	answers := d.answerRows(styles, inner, st)
	size := func() int { return dialogChrome + len(title) + len(notes) + len(question) + len(answers) }

	var body []string
	if d.body != nil {
		all = d.body(inner)
		var cut []string // the texts in full, once they lost rows
		before := size()
		if termRows > 0 && min(len(all), dialogMinBody)+before > termRows {
			for _, rows := range []*[]string{&title, &notes, &question} {
				cut = append(cut, *rows...)
				*rows = capRows(*rows, styles)
			}
		}
		body, hidden = d.fitBody(all, termRows, size(), styles)
		if n := before - size(); n > 0 {
			hidden += n
			all = append(all[:len(all):len(all)], cut...)
		}
	}
	return boxRows(styles, inner, title, body, notes, append(question, answers...)), hidden, all
}

// fitBody returns the rows of body shown on a terminal termRows tall, of which
// taken go to the rest of the dialog, and how many are hidden.
func (d *approvalDialog) fitBody(body []string, termRows, taken int, styles Styles) ([]string, int) {
	limit := len(body)
	if d.maxBody > 0 {
		limit = min(limit, d.maxBody)
	}
	if termRows > 0 {
		limit = min(limit, max(2, termRows-taken))
	}
	if len(body) <= limit {
		return body, 0
	}
	hidden := len(body) - (limit - 1)
	return append(body[:limit-1:limit-1], styles.Dim(fmt.Sprintf("+%d %s (v to view)", hidden, plural(hidden, "line", "lines")))), hidden
}

// styledRows wraps text, safe for the terminal already, to width.
func styledRows(text string, width int, style func(string) string) []string {
	if text == "" {
		return nil
	}
	rows := wrapWords(text, width)
	for i, r := range rows {
		rows[i] = style(r)
	}
	return rows
}

// answerRows draws the numbered answers, or the input for a note.
func (d *approvalDialog) answerRows(styles Styles, inner int, st *dialogState) []string {
	var rows []string
	if st.typing {
		rows = styledRows("Tell kode what to do differently", inner, styles.Bold)
		rows = append(rows, styles.Accent(dialogCursor(styles))+caretField(st.typed, len(st.typed), inner-2, styles))
		if st.full {
			rows = append(rows, styledRows(fmt.Sprintf("the note takes at most %d bytes; the rest was left out", maxAskCustomBytes), inner, styles.Warn)...)
		}
		rows = append(rows, styledRows("enter to send · esc to decline without a note", inner, styles.Dim)...)
	} else {
		for i, o := range d.options {
			if i == d.noOption() && len(d.options) > 1 {
				o.label += " (esc)"
			}
			rows = append(rows, optionRows(o.label, i+1, i == st.cursor, inner, styles)...)
		}
		if st.canLeave {
			rows = append(rows, styledRows("← leaves it open and goes back", inner, styles.Dim)...)
		}
	}
	if st.ignored > 0 {
		rows = append(rows, styles.Dim(fmt.Sprintf("(ignored %d %s typed too early)", st.ignored, plural(st.ignored, "key", "keys"))))
	}
	return rows
}

// optionRows draws answer number n, wrapped under its text.
func optionRows(label string, n int, chosen bool, inner int, styles Styles) []string {
	num := fmt.Sprintf("%d. ", n)
	rows := wrapWords(SingleLineTermSafe(label), inner-2-len(num))
	for i, r := range rows {
		lead := "  " + strings.Repeat(" ", len(num))
		if i == 0 {
			lead = "  " + num
			if chosen {
				lead = dialogCursor(styles) + num
			}
		}
		rows[i] = lead + r
		if chosen {
			rows[i] = styles.Accent(rows[i])
		}
	}
	return rows
}

// boxRows draws sections in a box inner columns wide, a blank row between them.
func boxRows(styles Styles, inner int, sections ...[]string) []string {
	var rows []string
	for _, section := range sections {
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
	out := []string{edge(tl + strings.Repeat(h, inner+2) + tr)}
	for _, r := range rows {
		r = clipStyled(r, inner)
		out = append(out, edge(v)+" "+r+strings.Repeat(" ", max(0, inner-visibleWidth(r)))+" "+edge(v))
	}
	return append(out, edge(bl+strings.Repeat(h, inner+2)+br))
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
	defer func() { _, _ = io.WriteString(e.out, showCursor) }()
	defer e.waitsForApproval(cmp.Or(d.about, d.title))()

	s := newDialogSession(e, d)
	s.firstFrame()
	answer := s.loop(ctx)
	return answer.choice, answer.note, answer.err
}

// dialogAnswer is what ends a dialog: the option it gives, the note typed for
// the feedback option, and why it ended before an answer if it did.
type dialogAnswer struct {
	choice Choice
	note   string
	err    error
}

// dialogSession is one open dialog: the box it paints, the state the keys have
// built in it, and the body rows of the last frame.
type dialogSession struct {
	e      *Editor
	d      *approvalDialog
	f      *inlineFrame
	st     *dialogState
	no     Choice   // the refusal, what Esc, Ctrl+D and an early end choose
	hidden int      // body rows the last frame left out
	all    []string // every body row of the last frame, for v
}

func newDialogSession(e *Editor, d *approvalDialog) *dialogSession {
	return &dialogSession{
		e:  e,
		d:  d,
		f:  &inlineFrame{out: e.out},
		st: &dialogState{canLeave: e.canLeave(), cursor: d.start},
		no: d.options[d.noOption()].choice,
	}
}

// firstFrame paints the box, then drops the keys typed before it, so that none
// of them can answer it, and keeps it quiet for a moment.
func (s *dialogSession) firstFrame() {
	s.draw()
	s.e.screen.paintNow()
	if s.st.ignored = s.e.discardTypeaheadLocked(); s.st.ignored > 0 {
		s.draw()
	}
	s.e.waitForQuiet(true)
}

// draw paints the box for the terminal as it is now.
func (s *dialogSession) draw() {
	cols, rows, _ := s.e.tty.Size()
	if cols < 20 {
		cols = defaultTermWidth
	}
	lines, hidden, all := s.d.lines(s.e.styles, cols, rows, s.st)
	s.hidden, s.all = hidden, all
	s.f.draw(lines, cols)
}

// loop reads keys until one answers the dialog; every way it ends erases the
// box first.
func (s *dialogSession) loop(ctx context.Context) dialogAnswer {
	for {
		if err := ctx.Err(); err != nil {
			return s.stop(dialogAnswer{choice: s.no, err: err})
		}
		ev, readErr := s.e.readAnswer(s.e.readInputEvent, s.noteEmpty, s.ignoredKeys)
		if readErr != nil {
			return s.stop(s.endOfInput(readErr))
		}
		if ev.kind == keyCtrlC {
			return s.stop(dialogAnswer{choice: s.no, err: ErrInputInterrupted})
		}
		if answer, done := s.answerKey(ev); done {
			return s.stop(answer)
		}
		s.draw()
	}
}

// endOfInput is what the dialog answers when the input ends: the refusal, or
// the error that ended it.
func (s *dialogSession) endOfInput(readErr error) dialogAnswer {
	if errors.Is(readErr, io.EOF) {
		return dialogAnswer{choice: s.no}
	}
	return dialogAnswer{choice: s.no, err: readErr}
}

// noteEmpty keeps the left arrow from leaving while a note is being typed.
func (s *dialogSession) noteEmpty() bool { return len(s.st.typed) == 0 }

// ignoredKeys counts keys dropped as typed too early, as the box shows.
func (s *dialogSession) ignoredKeys(keys int) {
	s.st.ignored += keys
	s.draw()
}

// stop erases the box and gives the answer that ends the dialog.
func (s *dialogSession) stop(a dialogAnswer) dialogAnswer {
	s.f.erase()
	return a
}

// answerKey answers one key: the note's own keys while it is open, a burst of
// keys typed quickly, or a key that moves the cursor.
func (s *dialogSession) answerKey(ev inputEvent) (dialogAnswer, bool) {
	if s.st.typing {
		return s.noteKey(ev)
	}
	if ev.kind == keyText {
		return s.typedKeys(ev)
	}
	return s.navKey(ev)
}

// noteKey edits the note while its input is open: enter sends it, esc and
// Ctrl+D decline without one.
func (s *dialogSession) noteKey(ev inputEvent) (dialogAnswer, bool) {
	switch ev.kind {
	case keyEnter:
		return dialogAnswer{choice: s.no, note: strings.TrimSpace(strings.Join(s.st.typed, ""))}, true
	case keyEscape, keyCtrlD:
		return dialogAnswer{choice: s.no}, true
	case keyBackspace:
		s.st.backspace()
	case keyCtrlU:
		s.st.typed, s.st.full = nil, false
	case keyText, keyPaste:
		s.st.appendText(ev.kind == keyPaste, ev.text)
	}
	return dialogAnswer{}, false
}

// typedKeys answers keys typed quickly, which arrive as one event: each
// answers in turn, and what follows the opening of the note goes into it.
func (s *dialogSession) typedKeys(ev inputEvent) (dialogAnswer, bool) {
	for i, r := range ev.text {
		pick := s.d.keyOption(r, s.hidden > 0)
		if pick == viewKey {
			s.f.erase()
			s.d.printAll(s.e.out, s.all)
			continue
		}
		if pick < 0 {
			continue
		}
		if answer, done := s.picked(pick); done {
			return answer, true
		}
		s.st.typed = splitGraphemes(ev.text[i+utf8.RuneLen(r):])
		break
	}
	return dialogAnswer{}, false
}

// navKey moves the cursor for a key that is not text, and picks the option it
// names.
func (s *dialogSession) navKey(ev inputEvent) (dialogAnswer, bool) {
	pick := -1
	switch ev.kind {
	case keyPaste:
		s.e.pastedIntoBox(ev.text)
	case keyUp:
		s.st.cursor = (s.st.cursor + len(s.d.options) - 1) % len(s.d.options)
	case keyDown, keyTab:
		s.st.cursor = (s.st.cursor + 1) % len(s.d.options)
	case keyEnter:
		pick = s.st.cursor
	case keyEscape:
		pick = s.d.noOption()
	case keyCtrlD:
		return dialogAnswer{choice: s.no}, true
	}
	if pick < 0 {
		return dialogAnswer{}, false
	}
	return s.picked(pick)
}

// picked moves the cursor to option pick and answers with it, unless it is the
// feedback option, which opens the note instead.
func (s *dialogSession) picked(pick int) (dialogAnswer, bool) {
	s.st.cursor = pick
	if !s.d.options[pick].feedback {
		return dialogAnswer{choice: s.d.options[pick].choice}, true
	}
	s.st.typing = true
	return dialogAnswer{}, false
}

// dialogShownLocked runs once a dialog's first frame is drawn: the frame is
// painted, then keys typed before it are dropped, so none can answer it.
func (e *Editor) dialogShownLocked() {
	e.screen.paintNow()
	_ = e.discardTypeaheadLocked()
}

// quietTime is until when keys are no answer to the open dialog. The dialog sets
// it, and so does a terminal that attaches to it.
type quietTime struct {
	mu        sync.Mutex
	until     time.Time
	attention attention
}

// waitForQuiet starts the time an open dialog takes no answer when the user did
// not open it here and now: they may have been typing something else as it
// appeared.
func (e *Editor) waitForQuiet(appeared bool) {
	e.quiet.mu.Lock()
	defer e.quiet.mu.Unlock()
	e.quiet.until = time.Time{}
	if appeared {
		e.quiet.until = e.now().Add(e.dialogQuiet)
	}
}

func (e *Editor) isQuiet() bool {
	e.quiet.mu.Lock()
	defer e.quiet.mu.Unlock()
	return !e.now().Before(e.quiet.until)
}

// tooEarly returns how many keys ev has that cannot be meant for the open
// dialog, as the keyboard has not been quiet for long enough since it appeared.
// Each of them starts the wait again. Ctrl+C always counts.
func (e *Editor) tooEarly(ev inputEvent) int {
	if e.isQuiet() || ev.kind == keyCtrlC || ev.kind == keyMouse || (ev.kind == keyText && ev.text == "") {
		return 0
	}
	e.waitForQuiet(true)
	return max(1, utf8.RuneCountInString(ev.text))
}

// readAnswer returns the next key from read that can answer the open dialog;
// early is told about those that cannot. leftIsFree says that ← does nothing in
// the dialog at the moment, so that the user can go with it. It is nil for what
// is closed instead.
func (e *Editor) readAnswer(read func() (inputEvent, error), leftIsFree func() bool, early func(keys int)) (inputEvent, error) {
	for {
		ev, err := read()
		if err != nil {
			return ev, err
		}
		if leftIsFree != nil && e.leaves(ev, leftIsFree()) {
			continue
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
// new line), and runs of blank lines collapsed to one marker. Nothing in it is
// drawn as a comment: one line does not tell whether a "#" is inside quotes
// opened on an earlier one, and text that runs must not look like text that
// does not.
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
		spans := highlightCodeLine("sh", safe)
		for k := range spans {
			spans[k].style &^= spanDim
		}
		for k, row := range wrapCodeSpans(spans, max(1, width-len(indent))) {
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

// textRows wraps untrusted lines to width for a dialog body. Each is shown as
// it is, with its line breaks and tabs as escapes, as an answer is about the
// exact path or command.
func textRows(width int, lines ...string) []string {
	var out []string
	for _, l := range lines {
		out = append(out, wrapCells(SingleLineTermSafe(l), width)...)
	}
	return out
}
