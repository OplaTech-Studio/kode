package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// ArtifactInfo describes the artifact a viewer shows.
type ArtifactInfo struct {
	Name   string
	Kind   string // plan, doc, media or ArtifactDiff
	Status string // draft, submitted, approved, rejected, changes_requested
	Reason string
	// Approving tells what approving it does, when that is more than usual.
	Approving string
	// Applies is for a diff that a puts into the files of the user, and Closing tells what comes
	// when it is closed, when something does.
	Applies bool
	Closing string
	// Revision is the latest revision.
	Revision  int
	UpdatedAt time.Time
}

// ArtifactComment is a comment on a line range of one revision.
type ArtifactComment struct {
	ID                  string
	Revision            int
	LineStart, LineEnd  int
	Quote, Body, Author string
	Resolved, Delivered bool
}

// ArtifactSource is the artifact a viewer reads and comments on.
type ArtifactSource interface {
	Info() (ArtifactInfo, error)
	// Content returns the text of a revision (1 is the first).
	Content(revision int) (string, error)
	Comments() ([]ArtifactComment, error)
	AddComment(c ArtifactComment) error
	EditComment(id, body string) error
	ResolveComment(id string, resolved bool) error
	DeleteComment(id string) error
}

// planPatience is how many times longer than another question a plan waits for a
// key: who reads it does not press one.
const planPatience = 5

// ArtifactAction is how a viewer was left.
type ArtifactAction uint8

const (
	ArtifactClosed ArtifactAction = iota
	ArtifactApprove
	ArtifactReject
	ArtifactRequestChanges
	// ArtifactSendComments has kode work on the comments at once.
	ArtifactSendComments
	// ArtifactApply is for what Applies.
	ArtifactApply
	// ArtifactUnanswered is for a review in auto mode that nobody answered in time.
	ArtifactUnanswered
)

// ArtifactDecision is what the user decided in a viewer. Mode, for an
// approval, is acceptEdits, auto or default; Reason, for a rejection, is
// what the user typed. Interrupted says that Ctrl+C closed the viewer.
type ArtifactDecision struct {
	Action      ArtifactAction
	Mode        string
	Reason      string
	Interrupted bool
}

// PlanModeChoice is an answer that approves a plan, and the mode that it goes on in.
type PlanModeChoice struct{ Label, Mode string }

// PlanModeChoices are the answers that approve a plan, as Claude Code words
// them when it leaves plan mode, with the mode each one continues in.
var PlanModeChoices = []PlanModeChoice{
	{"Yes, auto-accept edits", "acceptEdits"},
	{"Yes, and run in auto mode", "auto"},
	{"Yes, approve each edit", "default"},
}

// planModes are the answers for this session, one more where nobody is asked about
// anything, and the one that the cursor is on at first, with the mode of the session: enter
// must not leave auto mode, or a run for the night waits at its first question.
func (p *Prompter) planModes() (choices []PlanModeChoice, first int) {
	choices = PlanModeChoices
	if p.mode == nil {
		return choices, 0
	}
	now := p.mode()
	if now == bypassMode {
		choices = append(slices.Clip(choices), PlanModeChoice{"Yes, and bypass permissions", now})
	}
	return choices, max(0, slices.IndexFunc(choices, func(c PlanModeChoice) bool { return c.Mode == now }))
}

// ArtifactViewerKeys are the keys of the /artifacts list and viewer, for /help.
var ArtifactViewerKeys = []HelpKey{
	{Keys: "list: ←/→ · enter", Does: "pick a row's action (open, approve, reject) · do it"},
	{Keys: "list: p · ctrl+g", Does: "preview · open in $VISUAL or $EDITOR (a saved edit is a new revision)"},
	{Keys: "↑/↓ · j/k", Does: "move the line cursor"},
	{Keys: "shift+↑/↓ · drag", Does: "select a range of lines"},
	{Keys: "c", Does: "comment on the line or selection (enter saves, shift+enter new line)"},
	{Keys: "] / [", Does: "next / previous commented line"},
	{Keys: "enter", Does: "open the thread on the line: r resolve · e edit · d delete"},
	{Keys: "pgup/pgdn · wheel · g/G", Does: "scroll · top / end"},
	{Keys: "a · r · s", Does: "plans: approve · reject · request changes with the comments"},
	{Keys: "s", Does: "documents and diffs: send the comments, and kode starts on them"},
	{Keys: "v", Does: "switch revisions"},
	{Keys: "q · esc", Does: "close"},
}

// FormatArtifactKeys lists the viewer's keys for /help.
func FormatArtifactKeys(width int) string {
	return FormatKeyList(ArtifactViewerKeys, width, 0, "")
}

// artifactUnit is a run of source lines the cursor rests on as one, and the
// rendered rows [row0, row1) they take. A blank source line is a unit the
// cursor skips.
type artifactUnit struct {
	start, end int // 1-based source lines
	num        int // the line of the file that a line of a diff is, 0 for none
	row0, row1 int
	blank      bool
}

// markdownRows draws text as Markdown at width columns, without the margin that an
// answer has in the conversation. imgBudget is the image data that it may take.
func markdownRows(st Styles, text string, width int, imgBudget *int) []string {
	var b strings.Builder
	md := newMarkdownStream(&b, st, func() int { return max(minMarkdownWidth, width) + 3 }, nil, imgBudget)
	md.started = true
	_ = md.Write(TermSafe(text))
	_ = md.Flush()
	out := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	for i, r := range out {
		out[i] = strings.TrimPrefix(r, "  ")
	}
	return out
}

// layoutArtifact renders text as Markdown at width columns, one source line
// at a time so every row maps back to the lines it came from; a fenced code
// block or a table renders whole. Code that renders one row per line keeps a
// unit per line. Text is made terminal-safe here.
func layoutArtifact(st Styles, text string, width int) (rows []string, rowUnit []int, units []artifactUnit) {
	width = max(minMarkdownWidth, width)
	render := func(src string) []string { return markdownRows(st, src, width, nil) }
	add := func(start, end int, rs []string, blank bool) {
		u := artifactUnit{start: start, end: end, row0: len(rows), blank: blank}
		for _, r := range rs {
			rows = append(rows, r)
			rowUnit = append(rowUnit, len(units))
		}
		u.row1 = len(rows)
		units = append(units, u)
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	meta := textutil.FrontmatterLines(lines)
	for i := range meta {
		// As it is: as Markdown "*_test.go" would lose characters.
		add(i+1, i+1, render("~~~~~~yaml\n"+lines[i]+"\n~~~~~~"), strings.TrimSpace(lines[i]) == "")
	}
	for i := meta; i < len(lines); {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			add(i+1, i+1, []string{""}, true)
			i++
		case isFence(trimmed):
			j := i + 1
			for j < len(lines) && !closesFence(strings.TrimSpace(lines[j]), trimmed) {
				j++
			}
			end := min(j, len(lines)-1)
			rs := render(strings.Join(lines[i:end+1], "\n"))
			inner := j - i - 1
			if inner > 0 && len(rs) == inner {
				for k := range inner {
					add(i+2+k, i+2+k, rs[k:k+1], false)
				}
			} else {
				add(i+1, end+1, rs, false)
			}
			i = end + 1
		case strings.HasPrefix(trimmed, "|") && i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "|"):
			j := i
			for j < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[j]), "|") {
				j++
			}
			add(i+1, j, render(strings.Join(lines[i:j], "\n")), false)
			i = j
		default:
			add(i+1, i+1, render(line), false)
			i++
		}
	}
	return rows, rowUnit, units
}

func isFence(trimmed string) bool {
	return strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")
}

func closesFence(trimmed, open string) bool {
	ch := open[:1]
	n := len(open) - len(strings.TrimLeft(open, ch))
	return strings.HasPrefix(trimmed, strings.Repeat(ch, n)) && strings.Trim(trimmed, ch) == ""
}

// artifactPanel is the input or list open at the bottom of the viewer.
type artifactPanel uint8

const (
	panelNone artifactPanel = iota
	panelComment
	panelThread
	panelApprove
	panelReject
	panelRevisions
)

const (
	artifactGutter       = 10 // selection bar 2, marker 3, line number 4, space 1
	artifactChromeRows   = 4  // title, rule, hints, action bar
	artifactWheelRows    = 3
	maxArtifactInputRows = 6
)

// artifactView is the full-screen artifact viewer: rendered Markdown with a
// line cursor, range selection, comment markers in the gutter and, for
// plans, the approve / reject / request changes actions.
type artifactView struct {
	st     Styles
	src    ArtifactSource
	review bool             // plan_submit waits: closing needs a decision
	modes  []PlanModeChoice // the answers that approve
	mode   int              // the one that is offered first
	// canLeave says that the user can go without one, and a review stays open.
	canLeave bool

	info     ArtifactInfo
	rev      int
	text     string
	comments []ArtifactComment

	cols, rows int
	body       []string
	rowUnit    []int
	units      []artifactUnit
	laidW      int

	cursor, anchor, top int
	dragging            bool

	panel   artifactPanel
	input   textField // of the open comment or reason
	editID  string    // the comment an open input edits
	pick    int       // highlighted row of a list panel
	confirm bool      // d was pressed once in a thread
	notice  string

	decision ArtifactDecision
}

func newArtifactView(st Styles, src ArtifactSource, review bool) (*artifactView, error) {
	v := &artifactView{modes: PlanModeChoices, st: st, src: src, review: review, anchor: -1}
	info, err := src.Info()
	if err != nil {
		return nil, err
	}
	v.info = info
	if err := v.load(info.Revision); err != nil {
		return nil, err
	}
	return v, nil
}

func (v *artifactView) isPlan() bool { return v.info.Kind == "plan" }

// waits says that the artifact is a plan which the user has not decided on, so that
// comments are the changes it needs. review means that kode stands still until then.
func (i ArtifactInfo) waits(review bool) bool {
	return i.Kind == "plan" && (review || i.Status != "approved" && i.Status != "rejected")
}

// unseen counts the unresolved comments of the user that kode has not been given.
func unseen(comments []ArtifactComment) int {
	n := 0
	for _, c := range comments {
		if !c.Resolved && !c.Delivered && c.Author != "agent" {
			n++
		}
	}
	return n
}

// load shows revision rev and reloads the comments.
func (v *artifactView) load(rev int) error {
	text, err := v.src.Content(rev)
	if err != nil {
		return err
	}
	v.rev, v.text = rev, text
	v.laidW = 0
	v.cursor, v.anchor, v.top = 0, -1, 0
	return v.reloadComments()
}

func (v *artifactView) reloadComments() error {
	cs, err := v.src.Comments()
	if err != nil {
		return err
	}
	v.comments = cs
	return nil
}

func (v *artifactView) resize(cols, rows int) {
	v.cols, v.rows = max(20, cols), max(8, rows)
	if w := v.cols - 1 - artifactGutter; w != v.laidW {
		v.laidW = w
		v.body, v.rowUnit, v.units = layoutOf(v.st, v.info.Kind, v.text, w)
		v.cursor = v.nonBlank(min(v.cursor, len(v.units)-1), 1)
		if v.anchor >= len(v.units) {
			v.anchor = -1
		}
	}
	v.keepVisible()
}

// nonBlank is the first unit from u in direction dir (then the other way)
// that is not a blank line.
func (v *artifactView) nonBlank(u, dir int) int {
	for i := u; i >= 0 && i < len(v.units); i += dir {
		if !v.units[i].blank {
			return i
		}
	}
	for i := u; i >= 0 && i < len(v.units); i -= dir {
		if !v.units[i].blank {
			return i
		}
	}
	return max(0, min(u, len(v.units)-1))
}

func (v *artifactView) panelRows() []string { return v.renderPanel(v.cols - 1) }

func (v *artifactView) bodyHeight() int {
	return max(1, v.rows-artifactChromeRows-len(v.panelRows()))
}

func (v *artifactView) keepVisible() {
	if len(v.units) == 0 {
		return
	}
	u := v.units[v.cursor]
	h := v.bodyHeight()
	if u.row0 < v.top {
		v.top = u.row0
	}
	if u.row1 > v.top+h {
		v.top = max(u.row0, u.row1-h)
	}
	v.clampTop()
}

func (v *artifactView) clampTop() {
	v.top = max(0, min(v.top, len(v.body)-v.bodyHeight()))
}

func (v *artifactView) scroll(n int) {
	v.top += n
	v.clampTop()
}

// move steps the cursor over n non-blank units; extend keeps (or starts)
// the selection.
func (v *artifactView) move(n int, extend bool) {
	if len(v.units) == 0 {
		return
	}
	switch {
	case extend && v.anchor < 0:
		v.anchor = v.cursor
	case !extend:
		v.anchor = -1
	}
	dir := 1
	if n < 0 {
		dir, n = -1, -n
	}
	c := v.cursor
	for ; n > 0; n-- {
		next := c + dir
		for next >= 0 && next < len(v.units) && v.units[next].blank {
			next += dir
		}
		if next < 0 || next >= len(v.units) {
			break
		}
		c = next
	}
	v.cursor = c
	v.keepVisible()
}

func (v *artifactView) jumpTo(u int) {
	v.anchor = -1
	v.cursor = v.nonBlank(u, 1)
	v.keepVisible()
}

// selection is the range of units the next comment is about.
func (v *artifactView) selection() (lo, hi int) {
	lo, hi = v.cursor, v.cursor
	if v.anchor >= 0 {
		lo, hi = min(v.anchor, v.cursor), max(v.anchor, v.cursor)
	}
	return lo, hi
}

func (v *artifactView) selectedLines() (start, end int) {
	if len(v.units) == 0 {
		return 1, 1
	}
	lo, hi := v.selection()
	return v.units[lo].start, v.units[hi].end
}

// shown is the comments on the revision in view.
func (v *artifactView) shown() []ArtifactComment {
	var out []ArtifactComment
	for _, c := range v.comments {
		if c.Revision == v.rev {
			out = append(out, c)
		}
	}
	return out
}

// thread is the comments whose lines overlap unit u.
func (v *artifactView) thread(u int) []ArtifactComment {
	if u < 0 || u >= len(v.units) {
		return nil
	}
	s, e := v.units[u].start, v.units[u].end
	var out []ArtifactComment
	for _, c := range v.shown() {
		if c.LineStart <= e && c.LineEnd >= s {
			out = append(out, c)
		}
	}
	return out
}

// marker counts the comments starting in unit u: open ones, and all.
func (v *artifactView) marker(u int) (open, all int) {
	s, e := v.units[u].start, v.units[u].end
	for _, c := range v.shown() {
		if c.LineStart >= s && c.LineStart <= e {
			all++
			if !c.Resolved {
				open++
			}
		}
	}
	return open, all
}

// send gives kode the comments it has not seen: as the changes that a plan needs, or
// as work to start on.
func (v *artifactView) send() (closes bool) {
	if unseen(v.comments) == 0 {
		v.notice = "no open comments to send: select lines and press c first"
		return false
	}
	v.decision = ArtifactDecision{Action: ArtifactSendComments}
	if v.info.waits(v.review) {
		v.decision.Action = ArtifactRequestChanges
	}
	return true
}

// jumpComment moves to the next (dir 1) or previous commented unit.
func (v *artifactView) jumpComment(dir int) {
	n := len(v.units)
	for i := 1; i <= n; i++ {
		u := ((v.cursor+dir*i)%n + n) % n
		if _, all := v.marker(u); all > 0 {
			v.jumpTo(u)
			return
		}
	}
	v.notice = "no comments on this revision"
}

func (v *artifactView) unitAtRow(y int) int {
	r := v.top + y - 2 // title and rule come first
	r = max(0, min(r, len(v.body)-1))
	if r < 0 || r >= len(v.rowUnit) {
		return v.cursor
	}
	return v.rowUnit[r]
}

// handle applies one key or mouse event and reports whether the view closes.
func (v *artifactView) handle(ev inputEvent) (bool, error) {
	if ev.kind == keyCtrlC && v.review {
		return true, ErrInputInterrupted
	}
	if ev.kind == keyNotice {
		v.notice = ev.text
		return false, nil
	}
	if v.panel != panelNone {
		return v.handlePanel(ev), nil
	}
	v.notice = ""
	switch ev.kind {
	case keyEscape, keyCtrlC, keyCtrlD:
		closed := v.close()
		v.decision.Interrupted = ev.kind == keyCtrlC
		return closed, nil
	case keyMouse:
		v.mouse(ev.mouse)
	case keyUp:
		v.move(-1, false)
	case keyDown:
		v.move(1, false)
	case keyShiftUp:
		v.move(-1, true)
	case keyShiftDown:
		v.move(1, true)
	case keyPageUp:
		v.move(-v.bodyHeight(), false)
	case keyPageDown:
		v.move(v.bodyHeight(), false)
	case keyHome, keyCtrlHome:
		v.jumpTo(0)
	case keyEnd, keyCtrlEnd:
		v.jumpTo(len(v.units) - 1)
	case keyEnter:
		v.openThread()
	case keyText:
		// Keys typed quickly arrive as one event: what follows the key that
		// opened an input goes into it.
		for i, r := range ev.text {
			if done := v.typed(r); done {
				return true, nil
			}
			if v.panel == panelComment || v.panel == panelReject {
				if rest := ev.text[i+utf8.RuneLen(r):]; rest != "" {
					v.addInput(rest)
				}
				return false, nil
			}
			if v.panel != panelNone {
				return false, nil
			}
		}
	}
	return false, nil
}

func (v *artifactView) close() bool {
	if v.review {
		v.notice = "kode waits for your decision: a approve · r reject · s request changes"
		return false
	}
	v.decision = ArtifactDecision{Action: ArtifactClosed}
	return true
}

func (v *artifactView) typed(r rune) bool {
	switch r {
	case 'q':
		return v.close()
	case 'j':
		v.move(1, false)
	case 'k':
		v.move(-1, false)
	case 'J':
		v.move(1, true)
	case 'K':
		v.move(-1, true)
	case ' ':
		v.move(v.bodyHeight(), false)
	case 'g':
		v.jumpTo(0)
	case 'G':
		v.jumpTo(len(v.units) - 1)
	case ']':
		v.jumpComment(1)
	case '[':
		v.jumpComment(-1)
	case 'c':
		v.panel, v.input, v.editID = panelComment, textField{}, ""
	case 'v':
		if v.info.Kind != ArtifactDiff {
			v.panel, v.pick = panelRevisions, 0
		}
	case 's':
		return v.send()
	case 'a', 'r':
		switch {
		case r == 'a' && v.info.Applies:
			v.decision = ArtifactDecision{Action: ArtifactApply}
			return true
		case !v.isPlan():
			v.notice = "only plans are approved; c comments on this document"
		case r == 'a' && v.rev < v.info.Revision:
			v.notice = fmt.Sprintf("this is revision %d, and kode goes by revision %d: v shows it", v.rev, v.info.Revision)
		case r == 'a':
			v.panel, v.pick = panelApprove, v.mode
		default:
			v.panel, v.input = panelReject, textField{}
		}
	}
	return false
}

func (v *artifactView) mouse(m mouseEvent) {
	switch {
	case m.wheel != 0:
		v.scroll(m.wheel * artifactWheelRows)
	case m.press:
		if m.y-1 < 2 || m.y-1 >= 2+v.bodyHeight() {
			return
		}
		u := v.unitAtRow(m.y - 1)
		if v.units[u].blank {
			u = v.nonBlank(u, 1)
		}
		v.cursor, v.anchor, v.dragging = u, u, true
	case m.drag && v.dragging:
		y := m.y - 1
		switch {
		case y < 2:
			v.scroll(-1)
			y = 2
		case y >= 2+v.bodyHeight():
			v.scroll(1)
			y = 1 + v.bodyHeight()
		}
		u := v.unitAtRow(y)
		if !v.units[u].blank {
			v.cursor = u
		}
	case m.release && v.dragging:
		v.dragging = false
		if v.anchor == v.cursor {
			v.anchor = -1
		}
	}
}

func (v *artifactView) openThread() {
	th := v.thread(v.cursor)
	if len(th) == 0 {
		v.notice = "no comments on this line: c adds one"
		return
	}
	v.panel, v.pick, v.confirm = panelThread, 0, false
}

func (v *artifactView) handlePanel(ev inputEvent) bool {
	switch v.panel {
	case panelComment, panelReject:
		return v.handleInput(ev)
	case panelThread:
		v.handleThread(ev)
	case panelApprove:
		return v.handleApprove(ev)
	case panelRevisions:
		v.handleRevisions(ev)
	}
	return false
}

func (v *artifactView) handleInput(ev inputEvent) bool {
	switch ev.kind {
	case keyEscape, keyCtrlC, keyCtrlD:
		v.panel, v.input, v.editID = panelNone, textField{}, ""
	case keyNewline:
		v.addInput("\n")
	case keyUp:
		v.input.moveRow(-1, v.inputWidth())
	case keyDown:
		v.input.moveRow(1, v.inputWidth())
	case keyText, keyPaste:
		v.addInput(ev.text)
	case keyEnter:
		text := strings.TrimSpace(v.input.String())
		if v.panel == panelReject {
			v.decision = ArtifactDecision{Action: ArtifactReject, Reason: text}
			return true
		}
		if text == "" {
			v.notice = "the comment is empty"
			return false
		}
		v.saveComment(text)
	default:
		v.input.edit(ev)
	}
	return false
}

func (v *artifactView) addInput(text string) {
	text = commentText(text)
	if len(v.input.String())+len(text) > maxFieldBytes {
		v.notice = "a comment holds at most 4 KiB"
		return
	}
	v.input.insert(text)
}

func (v *artifactView) saveComment(text string) {
	var err error
	if v.editID != "" {
		err = v.src.EditComment(v.editID, text)
	} else {
		s, e := v.selectedLines()
		err = v.src.AddComment(ArtifactComment{Revision: v.rev, LineStart: s, LineEnd: e, Body: text, Author: "user"})
	}
	if err != nil {
		v.notice = "comment not saved: " + oneLine(err.Error())
		return
	}
	v.notice = "comment saved"
	if err := v.reloadComments(); err != nil {
		v.notice = "comment saved, but the comments cannot be read again: " + oneLine(err.Error())
	}
	v.panel, v.input, v.editID, v.anchor = panelNone, textField{}, "", -1
}

func (v *artifactView) handleThread(ev inputEvent) {
	th := v.thread(v.cursor)
	if len(th) == 0 {
		v.panel = panelNone
		return
	}
	v.pick = min(v.pick, len(th)-1)
	c := th[v.pick]
	// With an input method for Vietnamese the second d comes as a blank, backspaces and "đ".
	confirm := v.confirm && (ev.kind == keyBackspace || ev.kind == keyText && ev.text == " ")
	var err error
	switch ev.kind {
	case keyEscape, keyCtrlC, keyCtrlD:
		v.panel = panelNone
	case keyUp:
		v.pick = (v.pick + len(th) - 1) % len(th)
	case keyDown, keyTab:
		v.pick = (v.pick + 1) % len(th)
	case keyText:
		switch ev.text {
		case "q":
			v.panel = panelNone
		case "r":
			err = v.src.ResolveComment(c.ID, !c.Resolved)
		case "e":
			v.panel, v.editID = panelComment, c.ID
			v.input.set(commentText(c.Body))
		case "d", "đ":
			if v.confirm {
				err = v.src.DeleteComment(c.ID)
				v.notice = "comment deleted"
			} else {
				confirm = true
				v.notice = "press d again to delete this comment"
			}
		}
	}
	v.confirm = confirm
	if err != nil {
		v.notice = oneLine(err.Error())
	}
	if err := v.reloadComments(); err != nil {
		v.notice = oneLine(err.Error())
	}
	if v.panel == panelThread && len(v.thread(v.cursor)) == 0 {
		v.panel = panelNone
	}
}

func (v *artifactView) handleApprove(ev inputEvent) bool {
	n := len(v.modes)
	pick := -1
	switch ev.kind {
	case keyEscape, keyCtrlC, keyCtrlD:
		v.panel = panelNone
	case keyUp:
		v.pick = (v.pick + n - 1) % n
	case keyDown, keyTab:
		v.pick = (v.pick + 1) % n
	case keyEnter:
		pick = v.pick
	case keyText:
		if r := []rune(ev.text); len(r) == 1 && r[0] >= '1' && int(r[0]-'0') <= n {
			pick = int(r[0] - '1')
		}
	}
	if pick < 0 {
		return false
	}
	v.decision = ArtifactDecision{Action: ArtifactApprove, Mode: v.modes[pick].Mode}
	return true
}

func (v *artifactView) handleRevisions(ev inputEvent) {
	n := v.info.Revision
	switch ev.kind {
	case keyEscape, keyCtrlC, keyCtrlD:
		v.panel = panelNone
	case keyUp:
		v.pick = max(0, v.pick-1)
	case keyDown:
		v.pick = min(n-1, v.pick+1)
	case keyEnter:
		rev := n - v.pick
		if err := v.load(rev); err != nil {
			v.notice = oneLine(err.Error())
			return
		}
		v.resize(v.cols, v.rows)
		v.panel = panelNone
		v.notice = fmt.Sprintf("showing revision %d of %d", rev, n)
	}
}

// heading is what the page is called: nobody has made the changes an artifact.
func (i ArtifactInfo) heading() string {
	if i.Kind == ArtifactDiff {
		return "Diff"
	}
	return "Artifact"
}

// facts says what the artifact is, for the title: a revision of it, unless it
// is a diff, and its status.
func (i ArtifactInfo) facts(rev int) string {
	switch {
	case i.Kind == ArtifactDiff:
		return oneLine(i.Status)
	case rev != i.Revision:
		return fmt.Sprintf("%s · revision %d of %d · %s", i.Kind, rev, i.Revision, statusLabel(i.Status))
	}
	return fmt.Sprintf("%s · revision %d · %s", i.Kind, rev, statusLabel(i.Status))
}

// statusLabel words a status for the title.
func statusLabel(s string) string {
	if s == "changes_requested" {
		return "changes requested"
	}
	return s
}

// render composes the screen: title, rule, the document with its gutter,
// an open panel, the key hints and the action bar.
func (v *artifactView) render() []string {
	w := v.cols - 1
	st := v.st
	out := make([]string, 0, v.rows)

	title := st.Bold(v.info.heading()) + " · " + st.Bold(oneLine(v.info.Name)) + st.Dim(" · "+v.info.facts(v.rev))
	if v.review {
		title += " · " + st.Warn("waiting for your decision")
	}
	if len(v.units) > 0 {
		s, e := v.selectedLines()
		pos := fmt.Sprintf("line %d", s)
		if e > s {
			pos = fmt.Sprintf("lines %d-%d", s, e)
		}
		pos += fmt.Sprintf(" of %d", v.units[len(v.units)-1].end)
		gap := w - visibleWidth(title) - visibleWidth(pos) - 2
		if gap > 0 {
			title += strings.Repeat(" ", gap+1) + st.Dim(pos)
		}
	}
	out = append(out, clipStyled(" "+title, w), st.Dim(strings.Repeat("─", w)))

	panel := v.renderPanel(w)
	h := max(1, v.rows-artifactChromeRows-len(panel))
	lo, hi := v.selection()
	for i := range h {
		r := v.top + i
		if r >= len(v.body) {
			out = append(out, "")
			continue
		}
		u := v.rowUnit[r]
		unit := v.units[u]
		first := r == unit.row0
		bar := "  "
		switch {
		case u >= lo && u <= hi && (v.anchor >= 0 || u == v.cursor):
			bar = st.Accent("▌ ")
			if v.anchor < 0 {
				bar = st.Accent("❯ ")
			}
		}
		mark := "   "
		if first {
			if open, all := v.marker(u); open > 0 {
				mark = st.Warn(countMark(open))
			} else if all > 0 {
				mark = st.Dim("[✓]")
			}
		}
		num := "    "
		line := unit.start
		if v.info.Kind == ArtifactDiff {
			line = unit.num
		}
		if first && !unit.blank && line > 0 {
			num = fmt.Sprintf("%4d", line)
			if line > 9999 {
				num = "····"
			}
			num = st.Dim(num)
		}
		out = append(out, clipStyled(bar+mark+num+" "+v.body[r], w))
	}
	out = append(out, panel...)

	out = append(out, st.Dim(" "+refitHint(w-1, oneLine(v.hint()))))
	return append(out, " "+v.actionBar(w-1))
}

// planKeys is the review of a plan as the question that it is. put shows a notice
// in it.
type planKeys struct {
	*artifactView
	e   *Editor
	put func(notice string)
}

// leftIsFree: ← moves the caret in a comment, and has no other use here.
func (k *planKeys) leftIsFree() bool { return k.input.empty() }

func (k *planKeys) ownField() bool { return k.panel == panelComment || k.panel == panelReject }

// takes is for the letters of the panel that is open. A key can be held down, and what
// follows one that opens a field, in one go, goes into the field.
func (k *planKeys) takes(text string) bool {
	r, n := utf8.DecodeRuneInString(text)
	held := strings.ReplaceAll(text, text[:n], "") == ""
	switch k.panel {
	case panelNone:
		return strings.ContainsRune("cr", r) || held && strings.ContainsRune("qjkJKgG][vsa ", r)
	case panelApprove:
		return held && r == 'a' || len(text) == 1 && r >= '1' && int(r-'0') <= len(k.modes)
	case panelThread:
		return held && strings.ContainsRune("qredđ ", r)
	}
	return false
}

func (k *planKeys) says(string) (ev inputEvent, answer string) { return ev, "" }

func (k *planKeys) keysWent(early int) {
	if early > 0 {
		k.put(earlyNote(early))
		return
	}
	k.put(k.message())
}

// message is what the user types meanwhile, on the one row that a notice has.
func (k *planKeys) message() string {
	cols, _ := k.e.screen.size()
	return strings.Join(k.e.messageRows(max(40, cols/2), k, NewStyles(true)), " · ")
}

func (v *artifactView) hint() string {
	keys := "↑/↓ line · shift+↑/↓ or drag select · ]/[ comments · enter thread · pgup/pgdn · g/G"
	if v.review && v.canLeave && v.input.empty() {
		keys = "← leaves it for later · " + keys
	}
	return cmp.Or(v.notice, keys)
}

func countMark(n int) string {
	if n > 9 {
		return "[+]"
	}
	return "[" + strconv.Itoa(n) + "]"
}

func (v *artifactView) actionBar(w int) string {
	st := v.st
	key := func(k, label string) string { return st.Accent(k) + " " + label }
	var parts []string
	if v.isPlan() {
		parts = append(parts, key("a", "approve"), key("r", "reject"))
	}
	if v.info.Applies {
		parts = append(parts, key("a", "apply"))
	}
	comment := key("c", "comment")
	n := unseen(v.comments)
	comments := fmt.Sprintf("%d %s", n, textutil.Plural(n, "comment", "comments"))
	switch {
	case v.info.waits(v.review) && n > 0:
		parts = append(parts, key("s", "request changes ("+comments+")"), comment)
	case v.info.waits(v.review):
		parts = append(parts, comment, key("s", "request changes"))
	case n > 0:
		parts = append(parts, key("s", "send "+comments), comment)
	default:
		parts = append(parts, comment)
	}
	if v.info.Kind != ArtifactDiff {
		parts = append(parts, key("v", "revisions"))
	}
	if !v.review {
		parts = append(parts, key("q", "close"+TermSafe(v.info.Closing)))
	}
	return clipStyled(strings.ReplaceAll(fitHint(w, "", parts...), hintSep, st.Dim(hintSep)), w)
}

// renderApprove offers the modes to continue in, below what approving does.
func (v *artifactView) renderApprove(rule string, w int) []string {
	st := v.st
	rows := []string{rule}
	if v.info.Approving != "" {
		for _, ln := range wrapWords(TermSafe(v.info.Approving), max(10, w-2)) {
			rows = append(rows, " "+ln)
		}
	}
	rows = append(rows, " "+st.Bold("Approve this plan and continue with:"))
	for i, c := range v.modes {
		label := fmt.Sprintf("%d. %s", i+1, c.Label)
		if i == v.pick {
			rows = append(rows, "  "+st.Accent(dialogCursor(st)+label))
		} else {
			rows = append(rows, "    "+label)
		}
	}
	return append(rows, st.Dim("  "+refitHint(w-2, "enter choose · esc back")))
}

func (v *artifactView) renderPanel(w int) []string {
	rule := v.st.Dim(strings.Repeat("─", w))
	switch v.panel {
	case panelComment, panelReject:
		return v.renderComment(rule, w)
	case panelThread:
		return v.renderThread(rule, w)
	case panelApprove:
		return v.renderApprove(rule, w)
	case panelRevisions:
		return v.renderRevisions(rule)
	}
	return nil
}

// renderComment draws the note being typed about the selected lines, or the
// reason a plan is rejected.
func (v *artifactView) renderComment(rule string, w int) []string {
	st := v.st
	rows := []string{rule, " " + st.Bold(v.commentHead())}
	rows = v.appendInputRows(rows, w)
	return append(rows, st.Dim("  "+refitHint(w-2, "enter save · shift+enter new line · esc cancel")))
}

// commentHead is what the comment is on, or that the plan is rejected.
func (v *artifactView) commentHead() string {
	if v.panel != panelComment {
		return "Reject this plan · why? (sent to kode)"
	}
	s, e := v.selectedLines()
	head := fmt.Sprintf("Comment on line %d", s)
	if e > s {
		head = fmt.Sprintf("Comment on lines %d-%d", s, e)
	}
	if v.editID != "" {
		head = "Edit comment"
	}
	return head
}

// inputWidth is the columns of the note being typed: beside its bar, with one left
// for the caret behind the last letter.
func (v *artifactView) inputWidth() int { return max(10, v.cols-6) }

// appendInputRows adds the note being typed as it is wrapped; of a note longer
// than the panel, the rows down to the caret.
func (v *artifactView) appendInputRows(rows []string, w int) []string {
	typed, caret := v.input.rows(v.inputWidth(), v.st)
	from := max(0, caret-maxArtifactInputRows+1)
	for _, ln := range typed[from:min(len(typed), from+maxArtifactInputRows)] {
		rows = append(rows, clipStyled("  "+v.st.Accent("│")+" "+ln, w))
	}
	return rows
}

// renderThread draws the comments of the thread the cursor is in, and the body
// of the one picked.
func (v *artifactView) renderThread(rule string, w int) []string {
	st := v.st
	th := v.thread(v.cursor)
	rows := []string{rule, " " + st.Bold(fmt.Sprintf("Thread · %d %s", len(th), textutil.Plural(len(th), "comment", "comments")))}
	for i, c := range th {
		rows = append(rows, pickedRow(i == v.pick, ellipsize(commentRow(c), w-4), st))
	}
	if v.pick < len(th) {
		rows = v.appendCommentBody(rows, th[v.pick].Body, w)
	}
	return append(rows, st.Dim("  "+refitHint(w-2, "↑/↓ choose · r resolve · e edit · d delete · esc close")))
}

// commentRow is one comment of the thread: its lines, what became of it, who
// wrote it and what it says.
func commentRow(c ArtifactComment) string {
	return fmt.Sprintf("[%s] %s · %s · %s", commentRef(c), oneLine(c.Author), commentState(c), oneLine(c.Body))
}

// commentRef is the lines a comment is on, a range when it spans several.
func commentRef(c ArtifactComment) string {
	ref := strconv.Itoa(c.LineStart)
	if c.LineEnd > c.LineStart {
		ref += "-" + strconv.Itoa(c.LineEnd)
	}
	return ref
}

// commentState is what became of a comment.
func commentState(c ArtifactComment) string {
	switch {
	case c.Resolved:
		return "resolved"
	case c.Delivered:
		return "sent"
	}
	return "open"
}

// appendCommentBody adds the body of the comment picked, its first rows.
func (v *artifactView) appendCommentBody(rows []string, body string, w int) []string {
	st := v.st
	var wrapped []string
	for _, ln := range strings.Split(body, "\n") {
		wrapped = append(wrapped, wrapCells(TermSafe(ln), max(10, w-6))...)
	}
	for _, ln := range wrapped[:min(len(wrapped), 5)] {
		rows = append(rows, "      "+st.Dim(ln))
	}
	return rows
}

// pickedRow draws one of a list of choices, marked with the cursor when it is
// the one chosen.
func pickedRow(chosen bool, text string, st Styles) string {
	if chosen {
		return "  " + st.Accent("❯ "+text)
	}
	return "    " + text
}

// renderRevisions draws the revisions to choose among, around the one shown.
func (v *artifactView) renderRevisions(rule string) []string {
	st := v.st
	rows := []string{rule, " " + st.Bold("Revisions")}
	n := v.info.Revision
	first := max(0, min(v.pick-3, n-7))
	for i := first; i < min(n, first+7); i++ {
		rows = append(rows, pickedRow(i == v.pick, v.revisionLabel(i), st))
	}
	return append(rows, st.Dim("  enter show · esc back"))
}

// revisionLabel names revision i of the list, counted down from the latest.
func (v *artifactView) revisionLabel(i int) string {
	rev := v.info.Revision - i
	label := "revision " + strconv.Itoa(rev)
	if rev == v.info.Revision {
		label += " (latest)"
	}
	if rev == v.rev {
		label += " · shown"
	}
	return label
}

// Fullscreen reports whether the fullscreen renderer is on.
func (p *Prompter) Fullscreen() bool {
	return p.CanAnswer() && p.editor.screen.Active()
}

// ViewArtifact shows an artifact for reading, commenting and, for a plan,
// deciding. In fullscreen it opens the full-screen viewer; otherwise it
// prints the rendered artifact with line numbers and asks through a dialog.
// review means plan_submit waits for the answer: the viewer only closes with
// a decision, and Ctrl+C returns ErrInputInterrupted.
func (p *Prompter) ViewArtifact(ctx context.Context, src ArtifactSource, review bool) (dec ArtifactDecision, err error) {
	if !p.CanAnswer() {
		return ArtifactDecision{}, errors.New("no terminal to show the artifact on")
	}
	if !review {
		ctx, closeList := p.openList(ctx, true)
		defer closeList(&err)
		return p.showArtifact(ctx, src, false)
	}
	p.lockQueue()
	defer p.queueMu.Unlock()
	defer p.activity.hold("main")()
	modes, _ := p.planModes()
	w := Wait{Title: "Review the plan"}
	if p.editor.onWait != nil {
		w.Page = planQuestion(src, modes)
	}
	nobody, err := p.attended(ctx, planPatience*p.patience(ctx), func(ctx context.Context) error {
		outside, err := p.editor.askOutside(ctx, w, func(ctx context.Context) (err error) {
			dec, err = p.showArtifact(ctx, src, true)
			return err
		})
		if outside != nil {
			dec = planDecision(*outside, src, modes)
		}
		return err
	})
	if nobody {
		return ArtifactDecision{Action: ArtifactUnanswered}, nil
	}
	return dec, err
}

func (p *Prompter) showArtifact(ctx context.Context, src ArtifactSource, review bool) (ArtifactDecision, error) {
	if p.editor.screen.Active() {
		v, err := newArtifactView(p.styles, src, review)
		if err != nil {
			return ArtifactDecision{}, err
		}
		v.modes, v.mode = p.planModes()
		return p.editor.runArtifactView(ctx, v)
	}
	return p.classicArtifact(ctx, src, review)
}

// sendKeys sends the keys typed into v to keys until ctx ends or none can be read.
// It waits until each is handled: what ← means next depends on that.
func (e *Editor) sendKeys(ctx context.Context, v *artifactView, keys chan<- inputEvent, handled <-chan struct{}) error {
	send := func(ev inputEvent) {
		select {
		case keys <- ev:
		case <-ctx.Done():
			return
		}
		select {
		case <-handled:
		case <-ctx.Done():
		}
	}
	q := &planKeys{artifactView: v, e: e, put: func(notice string) { send(inputEvent{kind: keyNotice, text: notice}) }}
	for ctx.Err() == nil {
		var ev inputEvent
		var err error
		if v.review {
			ev, err = e.readAnswer(e.readTyped, q)
		} else {
			ev, err = e.readTyped()
		}
		if err != nil {
			return err
		}
		send(ev)
	}
	return nil
}

// runArtifactView runs the viewer as the screen's overlay until it closes,
// reading keys on a goroutine as the memory graph does so a resize repaints
// at once.
func (e *Editor) runArtifactView(ctx context.Context, v *artifactView) (ArtifactDecision, error) {
	if v.review {
		e.waitForPause(ctx)
	}
	e.lockInput()
	defer e.unlockInput()
	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return ArtifactDecision{}, err
	}
	defer restore()

	viewCtx, cancel := context.WithCancel(ctx)
	keys := make(chan inputEvent)
	handled := make(chan struct{}, 1)
	readErr := make(chan error, 1)
	readerDone := make(chan struct{})
	resized := make(chan struct{}, 1)
	started := false
	defer func() {
		cancel()
		if started {
			<-readerDone
		}
		e.typed.Store(false)
		e.screen.setOnResize(e.resized)
		e.screen.clearOverlay()
	}()
	e.screen.setOnResize(func() {
		select {
		case resized <- struct{}{}:
		default:
		}
	})
	paint := func() {
		e.typed.Store(!v.input.empty())
		v.resize(e.screen.size())
		e.screen.showOverlay(v.render())
	}
	v.canLeave = e.canLeave()
	if v.review {
		e.questionOpens()
		v.notice = (&planKeys{artifactView: v, e: e}).message()
	}
	paint()
	if v.review {
		e.questionShown()
	} else {
		e.dialogShownLocked()
		e.keysAtOnce()
	}
	e.src.ctx = viewCtx
	started = true
	go func() {
		defer close(readerDone)
		defer crash.Recover()
		if err := e.sendKeys(viewCtx, v, keys, handled); err != nil {
			readErr <- err
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ArtifactDecision{}, ctx.Err()
		case err := <-readErr:
			if ctx.Err() != nil { // an answer from another screen ends the reading too, and may be seen here first
				return ArtifactDecision{}, ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				if v.review {
					return ArtifactDecision{}, ErrInputInterrupted
				}
				return ArtifactDecision{}, nil
			}
			return ArtifactDecision{}, err
		case ev := <-keys:
			done, err := v.handle(ev)
			if err != nil {
				return ArtifactDecision{}, err
			}
			if done {
				return v.decision, nil
			}
			handled <- struct{}{}
		case <-resized:
		}
		paint()
	}
}
