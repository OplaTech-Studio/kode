package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ArtifactRow is one artifact in the /artifacts list.
type ArtifactRow struct {
	Name string
	Kind string // plan, doc or media
	// Detail is the dim text after the name: kind, revision, status, age.
	Detail string
}

// ArtifactListAction is what the user chose for a row.
type ArtifactListAction uint8

const (
	ArtifactOpen ArtifactListAction = iota
	ArtifactListApprove
	ArtifactListReject
)

// ArtifactListOptions configures the /artifacts list.
type ArtifactListOptions struct {
	Rows []ArtifactRow
	// Cursor is the row highlighted first.
	Cursor int
	// Preview returns the Markdown of row i for p; "" shows the detail only.
	Preview func(i int) (string, error)
	// Editor opens row i in the user's editor (ctrl+g) while the list has
	// handed the terminal over and returns a line to show under the list;
	// nil leaves ctrl+g out.
	Editor func(ctx context.Context, i int) (string, error)
}

// ArtifactListKeys is the list's footer.
const ArtifactListKeys = "Keyboard: ↑/↓ Navigate  ←/→ Action  p Preview  enter Open  ctrl+g Open in editor  esc Dismiss"

const artifactPreviewRows = 12

// listEntry is a line of the list: a row, or the Media group (row -1).
type listEntry struct{ row int }

type artifactList struct {
	st       Styles
	opts     ArtifactListOptions
	cursor   int // index into entries()
	action   int
	expanded bool
	preview  bool
	notice   string
	cache    map[int][]string
	cacheW   int
}

func (l *artifactList) mediaCount() int {
	n := 0
	for _, r := range l.opts.Rows {
		if r.Kind == "media" {
			n++
		}
	}
	return n
}

// entries is the documents, then the Media group, then (expanded) the media.
func (l *artifactList) entries() []listEntry {
	var out, media []listEntry
	for i, r := range l.opts.Rows {
		if r.Kind == "media" {
			media = append(media, listEntry{row: i})
		} else {
			out = append(out, listEntry{row: i})
		}
	}
	if len(media) > 0 {
		out = append(out, listEntry{row: -1})
		if l.expanded {
			out = append(out, media...)
		}
	}
	return out
}

func rowActions(kind string) []string {
	if kind == "plan" {
		return []string{"open", "approve", "reject"}
	}
	return []string{"open"}
}

func (l *artifactList) current() (listEntry, bool) {
	es := l.entries()
	if len(es) == 0 {
		return listEntry{}, false
	}
	l.cursor = max(0, min(l.cursor, len(es)-1))
	return es[l.cursor], true
}

// selectRow puts the cursor on the entry of row, leaving it where it was
// when no entry holds that row.
func (l *artifactList) selectRow(row int) {
	for i, en := range l.entries() {
		if en.row == row {
			l.cursor = i
		}
	}
}

// move shifts the cursor to the entry by steps, wrapping, and puts the
// action choice back on the entry's first action; with no entries it stays.
func (l *artifactList) move(n, by int) {
	if n > 0 {
		l.cursor, l.action = (l.cursor+n+by)%n, 0
	}
}

// cycleAction moves the action choice one step along the actions of the
// entry under the cursor: back for ←, forward for →.
func (l *artifactList) cycleAction(cur listEntry, has, back bool) {
	if !has || cur.row < 0 {
		return
	}
	k := len(rowActions(l.opts.Rows[cur.row].Kind))
	d := 1
	if back {
		d = k - 1
	}
	l.action = (l.action + d) % k
}

func (l *artifactList) lines(cols, termRows int) []string {
	st := l.st
	w := cols - 1
	lines := []string{st.Dim(strings.Repeat("─", max(10, w))), "  " + st.Bold("Artifacts"), ""}
	es := l.entries()
	if len(es) == 0 {
		lines = append(lines, st.Dim("    no artifacts yet: in plan mode kode writes its plan here"))
	}
	chrome := 7
	if l.preview {
		chrome += artifactPreviewRows + 2
	}
	visible := len(es)
	if termRows > 0 {
		visible = max(1, min(visible, termRows-chrome))
	}
	start := max(0, min(l.cursor-visible/2, len(es)-visible))
	for i := start; i < min(len(es), start+visible); i++ {
		e := es[i]
		sel := i == l.cursor
		if e.row < 0 {
			verb := "expand"
			if l.expanded {
				verb = "collapse"
			}
			label := fmt.Sprintf("Media · %d %s (enter to %s)", l.mediaCount(), plural(l.mediaCount(), "item", "items"), verb)
			if sel {
				lines = append(lines, "  "+st.Accent("› ")+st.Dim(label))
			} else {
				lines = append(lines, "    "+st.Dim(label))
			}
			continue
		}
		r := l.opts.Rows[e.row]
		indent := ""
		if r.Kind == "media" {
			indent = "  "
		}
		name := oneLine(r.Name)
		if !sel {
			lines = append(lines, clipStyled("    "+indent+name+"  "+st.Dim(oneLine(r.Detail)), w))
			continue
		}
		var acts []string
		for j, a := range rowActions(r.Kind) {
			if j == l.action {
				acts = append(acts, st.Accent("["+a+"]"))
			} else {
				acts = append(acts, st.Dim(a))
			}
		}
		lines = append(lines, clipStyled("  "+st.Accent("› ")+indent+st.Bold(name)+"  "+strings.Join(acts, "  ")+"  "+st.Dim(oneLine(r.Detail)), w))
	}
	if l.preview {
		lines = append(lines, l.previewLines(w)...)
	}
	lines = append(lines, "", st.Dim("  "+ellipsize(ArtifactListKeys, max(10, w-2))))
	if l.notice != "" {
		lines = append(lines, "  "+st.Warn(ellipsize(oneLine(l.notice), w-2)))
	}
	return lines
}

func (l *artifactList) previewLines(w int) []string {
	st := l.st
	out := []string{"  " + st.Dim(strings.Repeat("╌", max(10, w-2)))}
	e, ok := l.current()
	if !ok || e.row < 0 {
		return append(out, st.Dim("    enter shows the media items"))
	}
	if l.cacheW != w {
		l.cache, l.cacheW = map[int][]string{}, w
	}
	rows, ok := l.cache[e.row]
	if !ok {
		r := l.opts.Rows[e.row]
		text, err := "", error(nil)
		if l.opts.Preview != nil {
			text, err = l.opts.Preview(e.row)
		}
		switch {
		case err != nil:
			rows = []string{st.Warn("preview failed: " + oneLine(err.Error()))}
		case text == "":
			rows = []string{st.Dim(oneLine(r.Name) + " · " + oneLine(r.Detail))}
		default:
			rows, _, _ = layoutArtifact(st, text, w-6)
		}
		if len(rows) > artifactPreviewRows {
			more := len(rows) - artifactPreviewRows + 1
			rows = append(rows[:artifactPreviewRows-1:artifactPreviewRows-1], st.Dim(fmt.Sprintf("… %d more rows (enter opens)", more)))
		}
		l.cache[e.row] = rows
	}
	for _, r := range rows {
		out = append(out, clipStyled("    "+r, w))
	}
	return out
}

// ArtifactList shows the /artifacts list and returns the row and action
// chosen with enter; ok is false when it was dismissed. ctrl+g opens the
// highlighted row in the user's editor, handing the terminal over and
// taking it back, and the list stays open.
func (p *Prompter) ArtifactList(ctx context.Context, opts ArtifactListOptions) (idx int, act ArtifactListAction, ok bool, err error) {
	if !p.CanAnswer() {
		return 0, 0, false, nil
	}
	release := p.begin("")
	defer release()
	return p.editor.runArtifactList(ctx, &artifactList{st: p.styles, opts: opts, cursor: max(0, opts.Cursor)})
}

func (e *Editor) runArtifactList(ctx context.Context, l *artifactList) (int, ArtifactListAction, bool, error) {
	e.lockInput()
	defer e.unlockInput()
	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	defer func() { restore() }()
	defer func() { _, _ = io.WriteString(e.out, showCursor) }()

	// The cursor starts on the row the caller named.
	l.selectRow(l.opts.Cursor)
	r := &artifactListRun{e: e, ctx: ctx, l: l, f: &inlineFrame{out: e.out}, restore: &restore}
	return r.loop()
}

// artifactListEnd is how the list closed: the row and action the user chose,
// or the error that took the list down.
type artifactListEnd struct {
	row int
	act ArtifactListAction
	ok  bool
	err error
}

// artifactListRun is the /artifacts list on the terminal: it draws the list's
// frame, reads one key at a time and applies it to the list.
type artifactListRun struct {
	e       *Editor
	ctx     context.Context
	l       *artifactList
	f       *inlineFrame
	restore *func() // the dialog's raw mode restore, replaced when the terminal is lent out
	shown   bool
}

func (r *artifactListRun) loop() (int, ArtifactListAction, bool, error) {
	for {
		end, closed := r.turn()
		if closed {
			return end.row, end.act, end.ok, end.err
		}
	}
}

// turn draws the list as it stands, reads one key and applies it, reporting
// whether the key closed the list.
func (r *artifactListRun) turn() (artifactListEnd, bool) {
	r.draw()
	if err := r.ctx.Err(); err != nil {
		r.f.erase()
		return artifactListEnd{err: err}, true
	}
	ev, readErr := r.e.readInputEvent()
	if readErr != nil {
		r.f.erase()
		if errors.Is(readErr, io.EOF) {
			return artifactListEnd{}, true
		}
		return artifactListEnd{err: readErr}, true
	}
	end, closed := r.key(ev)
	if closed {
		r.f.erase()
	}
	return end, closed
}

// draw paints the list's frame at the terminal's size; the first frame marks
// the dialog as shown, which drops the keys typed before it appeared.
func (r *artifactListRun) draw() {
	cols, rows, _ := r.e.tty.Size()
	if cols < 20 {
		cols = defaultTermWidth
	}
	r.f.draw(r.l.lines(cols, rows), cols)
	if !r.shown {
		r.e.dialogShownLocked()
		r.shown = true
	}
}

// key applies one key to the list and reports whether the list closed.
func (r *artifactListRun) key(ev inputEvent) (artifactListEnd, bool) {
	l := r.l
	l.notice = ""
	n := len(l.entries())
	cur, has := l.current()
	switch ev.kind {
	case keyUp:
		l.move(n, -1)
	case keyDown:
		l.move(n, 1)
	case keyLeft, keyRight:
		l.cycleAction(cur, has, ev.kind == keyLeft)
	case keyEnter:
		return r.enter(cur, has)
	case keyText:
		return r.typed(ev.text, cur, has)
	case keyCtrlG:
		r.handOverEditor(cur, has)
	case keyEscape, keyCtrlD:
		return artifactListEnd{}, true
	case keyCtrlC:
		return artifactListEnd{err: ErrInputInterrupted}, true
	}
	return artifactListEnd{}, false
}

// enter picks the entry under the cursor, or expands or collapses the Media
// group when the cursor is on that group.
func (r *artifactListRun) enter(cur listEntry, has bool) (artifactListEnd, bool) {
	if !has {
		return artifactListEnd{}, false
	}
	if cur.row < 0 {
		r.l.expanded = !r.l.expanded
		return artifactListEnd{}, false
	}
	return artifactListEnd{row: cur.row, act: ArtifactListAction(r.l.action), ok: true}, true
}

// typed applies the letter keys: p shows or hides the preview, and o, a and
// r choose open, approve and reject.
func (r *artifactListRun) typed(text string, cur listEntry, has bool) (artifactListEnd, bool) {
	switch text {
	case "p":
		r.l.preview = !r.l.preview
		return artifactListEnd{}, false
	case "o", "a", "r":
		return r.pickAction(text, cur, has)
	}
	return artifactListEnd{}, false
}

// pickAction opens, approves or rejects the entry under the cursor; a row
// that has no such action says so and leaves the list open.
func (r *artifactListRun) pickAction(text string, cur listEntry, has bool) (artifactListEnd, bool) {
	if !has || cur.row < 0 {
		return artifactListEnd{}, false
	}
	act := map[string]ArtifactListAction{"o": ArtifactOpen, "a": ArtifactListApprove, "r": ArtifactListReject}[text]
	if int(act) >= len(rowActions(r.l.opts.Rows[cur.row].Kind)) {
		r.l.notice = "only plans are approved or rejected"
		return artifactListEnd{}, false
	}
	return artifactListEnd{row: cur.row, act: act, ok: true}, true
}

// handOverEditor opens the row under the cursor in the user's editor with the
// terminal lent to it and shows what the editor said in the list; the cached
// previews go, since the row's text may have changed.
func (r *artifactListRun) handOverEditor(cur listEntry, has bool) {
	if !has || cur.row < 0 || r.l.opts.Editor == nil {
		return
	}
	r.f.erase()
	row := cur.row
	err := r.e.handOverTerminal(r.restore, func() error {
		note, err := r.l.opts.Editor(r.ctx, row)
		r.l.notice = note
		return err
	})
	if err != nil {
		r.l.notice = err.Error()
	}
	r.l.cache, r.l.cacheW = nil, 0
}

// HandOverTerminal lends the terminal to an external attached program (such as
// $VISUAL or $EDITOR), pausing fullscreen and raw mode cleanly around run and
// discarding any typeahead before returning control to kode.
func (p *Prompter) HandOverTerminal(ctx context.Context, run func() error) error {
	if !p.CanAnswer() {
		return errors.New("interactive terminal is unavailable")
	}
	release := p.begin("")
	defer release()
	return p.editor.runExternal(ctx, run)
}

func (e *Editor) runExternal(ctx context.Context, run func() error) error {
	e.lockInput()
	defer e.unlockInput()
	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return err
	}
	defer func() { restore() }()
	return e.handOverTerminal(&restore, run)
}

// handOverTerminal lends the terminal to a program the user runs (an
// editor): raw mode is undone, fullscreen leaves the alternate screen and
// its mouse reporting, run runs, and then both come back, with keys typed
// meanwhile dropped. *restore is the raw mode's restore, replaced by the
// new one.
func (e *Editor) handOverTerminal(restore *func(), run func() error) error {
	(*restore)()
	resume := e.screen.pause()
	runErr := run()
	resume()
	next, err := e.rawMode()
	if err != nil {
		*restore = func() { /* the terminal kept its mode, so nothing puts it back */ }
		return errors.Join(runErr, fmt.Errorf("enable raw terminal: %w", err))
	}
	*restore = next
	_ = e.discardTypeaheadLocked()
	return runErr
}
