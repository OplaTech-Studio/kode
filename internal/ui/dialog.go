package ui

import (
	"cmp"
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
// arrows, a number or Esc. It is drawn in the live region (the bottom
// of the screen in both renderers) and erased once answered.
type approvalDialog struct {
	kind  string // PageQuestion.Kind for another screen; empty for general approvals
	title string
	about string // what a list of sessions says instead of the title, if anything
	// asks and from are the question for another screen, where the title does not show, and
	// who puts it. Without asks that shows question and title.
	asks, from string
	// body returns the styled rows of what is asked about, each at most
	// width columns; nil when there is nothing to show.
	body func(width int) []string
	// blocks is what body shows for another screen, all of it; nil for the rows of body.
	blocks func() []PageBlock
	// maxBody caps the body rows shown until v is pressed, which goes through them
	// page by page. 0 leaves only the screen height.
	maxBody int
	notes   []string // dim lines under the body, such as the reason for asking
	// ends is when it is refused without an answer, zero for never, and later that the judge is asked
	// again then instead.
	ends     time.Time
	later    bool
	question string
	options  []dialogOption
	start    int // the option that the cursor is on at first
	// whole has every answer but the refusal show the next page until the end of the body
	// has been on the screen.
	whole bool
	// yesNo has y and n answer at once. It is for a question that the user has just
	// asked for; elsewhere such a letter begins a message, or takes enter.
	yesNo bool
}

// noOption is the answer n and Esc pick: the last option, a refusal.
func (d *approvalDialog) noOption() int { return len(d.options) - 1 }

// dialogState is what the user has done so far in a dialog.
type dialogState struct {
	cursor  int
	from    int  // the first row of the body that shows
	viewed  bool // v was pressed: the rows of the body are what matters now
	ended   bool // the end of the body has been on the screen
	typing  bool // the feedback input is open
	moved   bool // the user has moved the cursor
	note    textField
	full    bool     // the end of what was typed or pasted last did not fit in it
	early   int      // how many keys came too soon since one counted
	message []string // the rows about a message that is typed meanwhile
	// canLeave says that the user can go and the dialog stays open.
	canLeave bool
}

const (
	// dialogMinCols is the narrowest box drawn; a narrower terminal clips it.
	dialogMinCols = 24
	// dialogSides is the columns of "│ " and " │", and the last one, kept free.
	dialogSides = 5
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
	return append(rows[:kept:kept], styles.Dim(fmt.Sprintf("… %d more lines (v to view)", len(rows)-kept)))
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
// row to spare; texts around it that are too long to leave it any are cut first,
// and a terminal too short for that has tightRows.
// It also returns how many rows are hidden and, for v, where the next ones begin.
func (d *approvalDialog) lines(styles Styles, cols, termRows int, st *dialogState) (out []string, hidden, next int) {
	cols = max(cols, dialogMinCols)
	inner := cols - dialogSides

	title := styledRows(SingleLineTermSafe(strings.TrimSpace(d.title)), inner, styles.Bold)
	var notes, question []string
	for _, n := range d.notes {
		notes = append(notes, styledRows(oneLine(n), inner, styles.Dim)...)
	}
	if !st.typing {
		question = styledRows(oneLine(d.question), inner, styles.Bold)
	}
	answers := d.answerRows(styles, inner, st)
	whole := dialogParts{title: title, notes: notes, question: question, answers: answers}
	size := func() int { return dialogChrome + len(title) + len(notes) + len(question) + len(answers) }

	var body []string
	if d.body != nil {
		all := d.body(inner)
		var cut []string // the texts in full, once they lost rows
		before := size()
		if termRows > 0 && min(len(all), dialogMinBody)+before > termRows {
			for _, rows := range []*[]string{&title, &notes, &question} {
				cut = append(cut, *rows...)
				*rows = capRows(*rows, styles)
			}
		}
		if size() < before {
			all = append(all[:len(all):len(all)], cut...)
		}
		body, next = d.page(all, termRows, size(), inner, st, styles)
		hidden = len(all) - len(body)
	}
	if termRows > 0 && size()+len(body) > termRows {
		if d.body != nil {
			whole.body = d.body(inner)
		}
		var rows []string
		rows, hidden, next = d.tightRows(styles, inner, termRows-2, st, whole)
		return boxRows(styles, inner, rows), hidden, next
	}
	return boxRows(styles, inner, title, body, notes, append(question, answers...)), hidden, next
}

// page returns the rows of body from st.from on that fit a terminal termRows tall, of
// which taken go to the rest of the dialog, and where the page after them begins. Where
// it is not all of them, the last row says which they are.
func (d *approvalDialog) page(body []string, termRows, taken, inner int, st *dialogState, styles Styles) (rows []string, next int) {
	limit := len(body)
	if d.maxBody > 0 && !st.viewed {
		limit = min(limit, d.maxBody)
	}
	if termRows > 0 {
		limit = min(limit, max(2, termRows-taken))
	}
	if len(body) <= limit {
		return body, 0
	}
	from := min(st.from, len(body)-(limit-1))
	next = from + limit - 1
	mark := pageMark(from, next, len(body), inner)
	if st.typing { // v is a letter of the note
		mark, _, _ = strings.Cut(mark, " (v ")
	}
	return append(body[from:next:next], styles.Dim(mark)), next % len(body)
}

// pageMark says that rows from to next of all are shown, and what v shows.
func pageMark(from, next, all, inner int) string {
	what := "the rest"
	if next == all {
		what = "the start"
	}
	shown := fmt.Sprintf("lines %d-%d", from+1, next)
	if next == from+1 {
		shown = fmt.Sprintf("line %d", next)
	}
	if mark := fmt.Sprintf("%s of %d (v to view %s)", shown, all, what); len(mark) <= inner {
		return mark
	}
	_, shown, _ = strings.Cut(shown, " ")
	return fmt.Sprintf("%s of %d (v for more)", shown, all)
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
		rows = append(rows, styles.Accent(dialogCursor(styles))+caretField(st.note, inner-2, styles))
		if st.full {
			rows = append(rows, styledRows(fmt.Sprintf("the note takes at most %d bytes; the rest was left out", maxFieldBytes), inner, styles.Warn)...)
		}
		for _, row := range hintRows(inner, 3, "", "enter to send", "esc to decline without a note") {
			rows = append(rows, styles.Dim(row))
		}
	} else {
		for i := range d.options {
			rows = append(rows, optionRows(d.optionLabel(i), i+1, i == st.cursor, inner, styles)...)
		}
		if st.canLeave {
			rows = append(rows, styledRows("← leaves this question for later", inner, styles.Dim)...)
		}
	}
	if len(st.message) > 0 {
		rows = append(append(rows, ""), st.message...)
	}
	if st.early > 0 {
		rows = append(rows, styledRows(earlyNote(st.early), inner, styles.Warn)...)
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
// Keys that belong to a message the user is typing do not answer it. Ctrl+C and Ctrl+D
// return ErrInputInterrupted; the end of the input picks the refusal.
func (e *Editor) runDialog(ctx context.Context, d *approvalDialog) (choice Choice, note string, err error) {
	w := Wait{Title: cmp.Or(d.about, d.title)}
	if e.onWait != nil {
		w.Page = d.forPage()
	}
	outside, err := e.askOutside(ctx, w, func(ctx context.Context) (err error) {
		choice, note, err = e.showDialog(ctx, d)
		return err
	})
	if outside != nil {
		a := d.outsideAnswer(w.Page, *outside)
		return a.choice, a.note, nil
	}
	return choice, note, err
}

// showDialog is runDialog for the terminal alone.
func (e *Editor) showDialog(ctx context.Context, d *approvalDialog) (Choice, string, error) {
	e.waitForPause(ctx)
	e.lockInput()
	defer e.unlockInput()

	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return ChoiceNo, "", err
	}
	defer restore()
	defer func() { _, _ = io.WriteString(e.out, showCursor) }()

	s := newDialogSession(e, d)
	defer e.typed.Store(false)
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
	no     Choice // the refusal, what Esc, Ctrl+D and an early end choose
	hidden int    // body rows the last frame left out
	next   int    // the body row that v goes on with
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

// firstFrame paints the box. No key typed before it can answer it.
func (s *dialogSession) firstFrame() {
	s.e.questionOpens()
	s.draw()
	s.e.questionShown()
}

// draw paints the box for the terminal as it is now.
func (s *dialogSession) draw() {
	s.e.typed.Store(s.st.typing && !s.st.note.empty())
	cols, rows, _ := s.e.tty.Size()
	if cols <= 0 { // unknown; lines() has a least width of its own
		cols = defaultTermWidth
	}
	s.st.message = s.e.messageRows(max(cols, dialogMinCols)-dialogSides, s, s.e.styles)
	var lines []string
	lines, s.hidden, s.next = s.d.lines(s.e.styles, cols, rows, s.st)
	s.st.ended = s.st.ended || s.hidden == 0 || s.st.viewed && s.next == 0
	s.f.draw(lines, cols)
}

// turnPage shows the next rows of the body. After a page that held all of it comes the
// dialog as it was at first.
func (s *dialogSession) turnPage() {
	s.st.from, s.st.viewed = s.next, s.next > 0 || s.st.from > 0 || !s.st.viewed
}

// loop reads keys until one answers the dialog; every way it ends erases the
// box first.
func (s *dialogSession) loop(ctx context.Context) dialogAnswer {
	for {
		if err := ctx.Err(); err != nil {
			return s.stop(dialogAnswer{choice: s.no, err: err})
		}
		ev, readErr := s.e.readAnswer(s.e.readInputEvent, s)
		if readErr != nil {
			return s.stop(s.endOfInput(readErr))
		}
		if ev.kind == keyCtrlC {
			return s.stop(dialogAnswer{choice: s.no, err: ErrInputInterrupted})
		}
		s.st.early = 0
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

// leftIsFree keeps the left arrow from leaving while a note is being typed.
func (s *dialogSession) leftIsFree() bool { return s.st.note.empty() }

func (s *dialogSession) ownField() bool { return s.st.typing }

// onNote reports whether the user has gone to the answer with a note, so that words are that note.
func (s *dialogSession) onNote() bool { return s.st.moved && s.d.options[s.st.cursor].feedback }

// takes is for the numbers, and v when there is more to view. What follows the
// number of the answer with a note, in one go, is the note.
func (s *dialogSession) takes(text string) bool {
	r, n := utf8.DecodeRuneInString(text)
	pick := s.d.keyOption(r, s.hidden > 0)
	return pick < 0 && s.onNote() || onlyDigits(text) || (pick == viewKey || pick >= 0 && s.d.yesNo) && n == len(text) || pick >= 0 && s.d.options[pick].feedback && unicode.IsDigit(r)
}

// says takes a message that is nothing but yes or no for the answer, also in Vietnamese
// with or without its marks.
func (s *dialogSession) says(message string) (ev inputEvent, answer string) {
	switch strings.ToLower(strings.TrimSpace(message)) {
	case "y", "yes", "ok", "okay", "có", "co", "được", "duoc", "đồng ý", "dong y":
		return inputEvent{kind: keyText, text: "y"}, s.d.options[0].label
	case "n", "no", "không", "khong":
		return inputEvent{kind: keyText, text: "n"}, s.d.options[s.d.noOption()].label
	}
	return ev, ""
}

func (s *dialogSession) keysWent(early int) {
	s.st.early += early
	s.draw()
}

// earlyNote says what became of keys that came before the user can have read the
// question, and what to do now.
func earlyNote(keys int) string {
	if keys == 1 {
		return "that key came before you could read this · press it again"
	}
	return fmt.Sprintf("those %d keys came before you could read this · press them again", keys)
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
		return dialogAnswer{choice: s.no, note: strings.TrimSpace(s.st.note.String())}, true
	case keyEscape, keyCtrlD:
		return dialogAnswer{choice: s.no}, true
	case keyPaste:
		s.st.full = !s.st.note.insert(strings.Join(strings.Fields(ev.text), " "))
	case keyText:
		s.st.full = !s.st.note.insert(ev.text)
	default:
		s.st.full = false
		s.st.note.edit(ev)
	}
	return dialogAnswer{}, false
}

// typedKeys answers keys typed quickly, which arrive as one event: each
// answers in turn, and what follows the opening of the note goes into it.
func (s *dialogSession) typedKeys(ev inputEvent) (dialogAnswer, bool) {
	if r, n := utf8.DecodeRuneInString(ev.text); n > 0 && s.onNote() && s.d.keyOption(r, s.hidden > 0) < 0 {
		s.st.typing = true
		s.st.note.set(ev.text)
		return dialogAnswer{}, false
	}
	for i, r := range ev.text {
		pick := s.d.keyOption(r, s.hidden > 0)
		if pick == viewKey {
			s.turnPage()
			continue
		}
		if pick < 0 {
			continue
		}
		if answer, done := s.picked(pick); done {
			return answer, true
		}
		if s.st.typing {
			s.st.note.set(ev.text[i+utf8.RuneLen(r):])
		}
		break
	}
	return dialogAnswer{}, false
}

// navKey moves the cursor for a key that is not text, and picks the option it
// names.
func (s *dialogSession) navKey(ev inputEvent) (dialogAnswer, bool) {
	pick, was := -1, s.st.cursor
	defer func() { s.st.moved = s.st.moved || s.st.cursor != was }()
	switch ev.kind {
	case keyUp, keyShiftTab:
		s.st.cursor = (s.st.cursor + len(s.d.options) - 1) % len(s.d.options)
	case keyDown, keyTab:
		s.st.cursor = (s.st.cursor + 1) % len(s.d.options)
	case keyEnter:
		pick = s.st.cursor
	case keyEscape:
		pick = s.d.noOption()
	case keyCtrlD: // it leaves, as Ctrl+C does: nobody has said no
		return dialogAnswer{choice: s.no, err: ErrInputInterrupted}, true
	}
	if pick < 0 {
		return dialogAnswer{}, false
	}
	return s.picked(pick)
}

// picked moves the cursor to option pick and answers with it, unless it is the
// feedback option, which opens the note instead.
func (s *dialogSession) picked(pick int) (dialogAnswer, bool) {
	if s.d.whole && !s.st.ended && pick != s.d.noOption() {
		s.st.cursor = s.d.start
		s.turnPage()
		return dialogAnswer{}, false
	}
	s.st.cursor = pick
	if !s.d.options[pick].feedback {
		return dialogAnswer{choice: s.d.options[pick].choice}, true
	}
	s.st.typing = true
	return dialogAnswer{}, false
}

// dialogShownLocked runs once the first frame of what the user has opened is drawn: keys
// typed before it are dropped, and then it is painted. Every key that comes once it can be
// seen is for it.
func (e *Editor) dialogShownLocked() {
	_ = e.discardTypeaheadLocked()
	e.screen.paintNow()
}

// viewKey is what keyOption returns for v when part of the body is hidden.
const viewKey = -2

// keyOption maps a key to the option it picks: a number, y for the first, n for
// the refusal (see says); viewKey for v when canView; -1 for anything else.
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

// proseRows is textRows for words to read, which breaks between them.
func proseRows(width int, lines ...string) []string {
	var out []string
	for _, l := range lines {
		out = append(out, wrapWords(SingleLineTermSafe(l), width)...)
	}
	return out
}
