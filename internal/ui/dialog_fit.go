package ui

import (
	"slices"

	"github.com/rivo/uniseg"
)

// escMark is what the refusal says of the key that picks it.
const escMark = " (esc)"

// viewMark stands behind the title when nothing else says that rows are hidden, and
// viewedMark once v has shown them all. restMark is the row under what is asked about when
// only the reasons are hidden.
const (
	viewMark   = " (v to view)"
	viewedMark = " (v to go back)"
	restMark   = "… (v to view the rest)"
)

// optionLabel is what answer i says.
func (d *approvalDialog) optionLabel(i int) string {
	if i == d.noOption() && i > 0 {
		return d.options[i].label + escMark
	}
	return d.options[i].label
}

// shortLabel is optionLabel in at most width columns; the key stays.
func (d *approvalDialog) shortLabel(i, width int) string {
	if i == d.noOption() && i > 0 {
		return shorten(SingleLineTermSafe(d.options[i].label), width-uniseg.StringWidth(escMark)) + escMark
	}
	return shorten(SingleLineTermSafe(d.options[i].label), width)
}

// dialogParts are the rows of a dialog, each part whole.
type dialogParts struct {
	title, body, notes, question []string
	answers                      []string // the options, and what stands under them
}

// tightRows is the inside of a box for a terminal too short for all of it: no blank
// rows, and always the title and every answer, one row each at first. What is left
// of the height goes to what the user needs most to decide: the answer under
// the cursor in full, what is asked about, the other answers that let something run, as
// their end says what, the question, the refusal, the reasons. Once v was pressed it goes to a page of what is asked about and the reasons.
// It also returns how many rows are hidden and where v goes on.
func (d *approvalDialog) tightRows(styles Styles, inner, height int, st *dialogState, p dialogParts) (rows []string, hidden, next int) {
	options := d.shortOptions(styles, inner, st)
	under := p.answers // under the options, or all while a note is typed
	if !st.typing {
		full := 0
		for i := range d.options {
			full += len(optionRows(d.optionLabel(i), i+1, false, inner, styles))
		}
		under = p.answers[full:]
	}
	under = slices.DeleteFunc(slices.Clone(under), func(row string) bool { return row == "" })
	title := slices.Clone(p.title[:min(1, len(p.title))])
	room := &tightRoom{left: height - len(title) - len(options) - len(under)}
	answers := tightAnswers{d: d, styles: styles, inner: inner, cursor: st.cursor, room: room, rows: make([][]string, len(options))}
	for i := range options {
		answers.rows[i] = options[i : i+1]
	}
	all := slices.Concat(p.body, p.notes)
	if len(p.title) > 1 {
		if t := capRows(slices.Clone(p.title), styles); len(t) == len(p.title) && room.take(t, 1) {
			title = t
		} else {
			all = append(all, p.title...)
		}
	}
	const leastPage = 2 // a row and what page it is
	if st.viewed && len(all) > 0 && room.left >= leastPage && (st.typing || st.cursor == d.start) {
		page, next := d.page(all, room.left, 0, inner, st, styles)
		room.left -= len(page)
		answers.grants()
		if len(page) == len(all) {
			markTitle(title, viewedMark, inner, styles)
		}
		return slices.Concat(title, page, slices.Concat(answers.rows...), under), max(1, len(all)-len(page)), next // the question is, at least
	}
	if !st.typing {
		answers.pick()
	}
	body := p.body[:min(len(p.body), dialogMinBody, max(0, room.left))]
	room.left -= len(body)
	answers.grants()
	question := p.question
	if !room.take(question, 0) {
		question = nil
	}
	answers.whole(d.noOption())
	said := slices.Concat(answers.rows...)
	notes := p.notes
	if !room.take(notes, 0) {
		notes = nil
	}
	more := p.body[len(body):min(len(p.body), len(body)+max(0, room.left))]
	body, room.left = append(body[:len(body):len(body)], more...), room.left-len(more)

	if hidden = len(all) - len(body) - len(notes); hidden == 0 {
		return slices.Concat(title, body, notes, question, said, under), 0, 0
	}
	if room.left <= 0 && len(body) > 1 && len(body) < len(p.body) && !st.typing { // the last of these rows gives up its place
		hidden, room.left, body = hidden+1, room.left+1, body[:len(body)-1]
	}
	next = len(body)
	switch {
	case st.typing: // v is a letter of the note
	case room.left > 0 && len(body) > 0:
		mark := pageMark(0, len(body), len(all), inner)
		if len(body) == len(p.body) {
			mark = shorten(restMark, inner)
		}
		body = append(body[:len(body):len(body)], styles.Dim(mark))
	default:
		markTitle(title, viewMark, inner, styles)
	}
	return slices.Concat(title, body, notes, question, said, under), hidden, next
}

// markTitle puts mark behind the title where there is room for it.
func markTitle(title []string, mark string, inner int, styles Styles) {
	if last := len(title) - 1; last >= 0 && visibleWidth(title[last]+mark) <= inner {
		title[last] += styles.Dim(mark)
	}
}

// tightRoom is how many rows of a box are still free.
type tightRoom struct{ left int }

// take gives rows a place of had rows when there is one for all of them.
func (r *tightRoom) take(rows []string, had int) bool {
	n := len(rows) - had
	if n > r.left {
		return false
	}
	r.left -= n
	return true
}

// tightAnswers are the rows of each answer, one at first and more while there is room.
type tightAnswers struct {
	d             *approvalDialog
	styles        Styles
	inner, cursor int
	room          *tightRoom
	rows          [][]string
}

// pick gives the answer under the cursor its rows, or as many as there are.
func (a *tightAnswers) pick() {
	picked := optionRows(a.d.optionLabel(a.cursor), a.cursor+1, true, a.inner, a.styles)
	if !a.room.take(picked, 1) {
		most := max(0, a.room.left)
		picked = append(picked[:most:most], picked[most]+a.styles.Dim("…"))
		a.room.left = 0
	}
	a.rows[a.cursor] = picked
}

// whole gives another answer all of its rows when there is room.
func (a *tightAnswers) whole(i int) {
	if i >= len(a.rows) || i == a.cursor {
		return
	}
	if rows := optionRows(a.d.optionLabel(i), i+1, false, a.inner, a.styles); a.room.take(rows, 1) {
		a.rows[i] = rows
	}
}

// grants is whole for all but the refusal.
func (a *tightAnswers) grants() {
	for i := range a.rows {
		if i != a.d.noOption() {
			a.whole(i)
		}
	}
}

// shortOptions are the answers in one row each, none while a note is typed.
func (d *approvalDialog) shortOptions(styles Styles, inner int, st *dialogState) []string {
	if st.typing {
		return nil
	}
	var rows []string
	for i := range d.options {
		rows = append(rows, optionRows(d.shortLabel(i, inner-len("  1. ")), i+1, i == st.cursor, inner, styles)...)
	}
	return rows
}
