package ui

import (
	"context"
	"errors"
	"io"
	"slices"
)

// CheckItem is a row of a list in which several can be chosen. One with a Heading is no
// choice but the name of those below it.
type CheckItem struct {
	Name, About string
	Heading     bool
	Closed      bool // it cannot be chosen, as About says
	CanMark     bool // tab gives it a mark besides, which MarkedNote names
	Chosen      bool
	Marked      bool
}

// CheckTexts are what the list says: its title for what is chosen now, what tab does, and
// what stands behind a row with that mark.
type CheckTexts struct {
	Title            func(items []CheckItem) string
	Mark, MarkedNote string
}

const ctrlA = 0x01

// checkList is a pickList whose rows can be chosen together.
type checkList struct {
	*pickList
	all   []CheckItem
	texts CheckTexts
}

func newCheckList(items []CheckItem, texts CheckTexts) *checkList {
	l := &checkList{all: items, texts: texts}
	l.pickList = newPickList(l.rows())
	l.narrow()
	l.skipHeadings(1)
	return l
}

// rows are the items as a pickList draws them.
func (l *checkList) rows() []PickItem {
	rows := make([]PickItem, len(l.all))
	for i, it := range l.all {
		box := "[ ] "
		switch {
		case it.Heading:
			rows[i] = PickItem{Detail: it.Name, Label: it.About, heading: true}
			continue
		case it.Closed:
			box = " -  "
		case it.Chosen:
			box = "[x] "
		}
		rows[i] = PickItem{Detail: box + it.Name, Label: it.About}
		if it.Marked {
			rows[i].Label = l.texts.MarkedNote + hintSep + it.About
		}
	}
	return rows
}

// narrow leaves only the headings in view that have a row below them.
func (l *checkList) narrow() {
	var view []int
	for i, it := range l.all {
		below := slices.IndexFunc(l.all[i+1:], func(o CheckItem) bool { return o.Heading })
		if below < 0 {
			below = len(l.all) - i - 1
		}
		if it.Heading && !slices.ContainsFunc(l.view, func(at int) bool { return at > i && at <= i+below }) || !it.Heading && !slices.Contains(l.view, i) {
			continue
		}
		view = append(view, i)
	}
	l.view, l.cursor = view, max(0, min(l.cursor, len(view)-1))
}

// skipHeadings moves the cursor on, in the direction by, while it is on a heading.
func (l *checkList) skipHeadings(by int) {
	for range l.view {
		if !l.all[l.view[l.cursor]].Heading {
			return
		}
		l.move(by)
	}
}

// press does what the user pressed and reports whether the list is done.
func (l *checkList) press(ev inputEvent) (done bool) {
	by := 1
	switch {
	case ev.kind == keyEnter:
		return true
	case ev.kind == keyTab:
		l.change(func(it *CheckItem) {
			it.Marked = it.CanMark && !it.Marked
			it.Chosen = it.Chosen || it.Marked
		})
	case ev.ctrl == ctrlA:
		l.toggleShown()
	case ev.kind == keyText: // keys typed quickly arrive as one text
		for _, key := range splitGraphemes(ev.text) {
			if key == " " {
				l.change(func(it *CheckItem) {
					it.Chosen = !it.Chosen
					it.Marked = it.Marked && it.Chosen
				})
				continue
			}
			l.pickList.press(inputEvent{kind: keyText, text: key})
			l.narrow()
			l.skipHeadings(1)
		}
	default:
		if ev.kind == keyUp || ev.kind == keyEnd {
			by = -1
		}
		query := string(l.query)
		if l.pickList.press(ev); string(l.query) != query {
			l.narrow()
		}
	}
	l.items = l.rows()
	l.skipHeadings(by)
	return false
}

// change has do change the row under the cursor, if that can be chosen.
func (l *checkList) change(do func(it *CheckItem)) {
	if len(l.view) > 0 {
		if it := &l.all[l.view[l.cursor]]; !it.Closed && !it.Heading {
			do(it)
		}
	}
}

// toggleShown chooses all rows in view, or none of them when all are chosen.
func (l *checkList) toggleShown() {
	all := true
	each := func(do func(it *CheckItem)) {
		for _, at := range l.view {
			if it := &l.all[at]; !it.Heading && !it.Closed {
				do(it)
			}
		}
	}
	each(func(it *CheckItem) { all = all && it.Chosen })
	each(func(it *CheckItem) { it.Chosen, it.Marked = !all, it.Marked && !all })
}

// PickMany shows items as a list in which space chooses and letters filter, and returns
// once the user goes on with enter: items then say what is chosen. ok is false when the
// user left it or nobody can answer.
func (p *Prompter) PickMany(ctx context.Context, items []CheckItem, texts CheckTexts) (ok bool, err error) {
	if len(items) == 0 || !p.CanAnswer() {
		return false, nil
	}
	ctx, closeList := p.openList(ctx, false)
	defer closeList(&err)
	return p.editor.runCheckList(ctx, newCheckList(items, texts))
}

func (e *Editor) runCheckList(ctx context.Context, list *checkList) (bool, error) {
	list.keys = []string{"space chooses", "ctrl+a all or none", "tab " + list.texts.Mark, "type to filter", "enter goes on", escCancels}
	done := false
	err := e.runList(ctx, list.pickList, func() string { return list.texts.Title(list.all) }, func(ev inputEvent) bool {
		done = list.press(ev)
		return done
	})
	return done, err
}

// runList draws list under its title until press reports that it is done, or the user leaves.
func (e *Editor) runList(ctx context.Context, list *pickList, title func() string, press func(ev inputEvent) (done bool)) error {
	e.lockInput()
	defer e.unlockInput()

	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return err
	}
	defer restore()
	f, done := e.questionFrame()
	defer done()
	list.leave = e.leaveHint()
	e.keysAtOnce()
	_ = e.discardTypeaheadLocked() // the user opens a list, and every key that comes once it is there is for it
	for shown := false; ; shown = true {
		cols, rows, _ := e.tty.Size()
		cols = drawnCols(cols)
		f.draw(e.withPage(pickerLines(e.styles, title(), list, cols, rows-e.pageRows(cols, rows)), cols, rows), cols)
		if !shown {
			e.screen.paintNow()
		}

		if err := ctx.Err(); err != nil {
			return err
		}
		ev, readErr := e.readInputEvent()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
		switch {
		case ev.kind == keyCtrlC:
			return ErrInputInterrupted
		case !e.isQuiet(): // a terminal has just attached, or the key was for a list that stood here
			continue
		case ev.kind == keyEscape, ev.kind == keyCtrlD:
			return nil
		}
		if press(ev) {
			return nil
		}
	}
}
