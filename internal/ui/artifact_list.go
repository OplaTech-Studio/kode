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
	for i, en := range l.entries() {
		if en.row == l.opts.Cursor {
			l.cursor = i
		}
	}
	f := &inlineFrame{out: e.out}
	for shown := false; ; shown = true {
		cols, rows, _ := e.tty.Size()
		if cols < 20 {
			cols = defaultTermWidth
		}
		f.draw(l.lines(cols, rows), cols)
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
		l.notice = ""
		n := len(l.entries())
		cur, has := l.current()
		switch ev.kind {
		case keyUp:
			if n > 0 {
				l.cursor, l.action = (l.cursor+n-1)%n, 0
			}
		case keyDown:
			if n > 0 {
				l.cursor, l.action = (l.cursor+1)%n, 0
			}
		case keyLeft, keyRight:
			if has && cur.row >= 0 {
				k := len(rowActions(l.opts.Rows[cur.row].Kind))
				d := 1
				if ev.kind == keyLeft {
					d = k - 1
				}
				l.action = (l.action + d) % k
			}
		case keyEnter:
			if !has {
				continue
			}
			if cur.row < 0 {
				l.expanded = !l.expanded
				continue
			}
			f.erase()
			return cur.row, ArtifactListAction(l.action), true, nil
		case keyText:
			switch ev.text {
			case "p":
				l.preview = !l.preview
			case "o", "a", "r":
				if !has || cur.row < 0 {
					continue
				}
				act := map[string]ArtifactListAction{"o": ArtifactOpen, "a": ArtifactListApprove, "r": ArtifactListReject}[ev.text]
				if int(act) >= len(rowActions(l.opts.Rows[cur.row].Kind)) {
					l.notice = "only plans are approved or rejected"
					continue
				}
				f.erase()
				return cur.row, act, true, nil
			}
		case keyCtrlG:
			if !has || cur.row < 0 || l.opts.Editor == nil {
				continue
			}
			f.erase()
			row := cur.row
			err := e.handOverTerminal(&restore, func() error {
				note, err := l.opts.Editor(ctx, row)
				l.notice = note
				return err
			})
			if err != nil {
				l.notice = err.Error()
			}
			l.cache, l.cacheW = nil, 0
		case keyEscape, keyCtrlD:
			f.erase()
			return 0, 0, false, nil
		case keyCtrlC:
			f.erase()
			return 0, 0, false, ErrInputInterrupted
		}
	}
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
