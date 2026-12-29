package ui

import (
	"slices"

	"github.com/rivo/uniseg"
)

// escMark is what the refusal says of the key that picks it.
const escMark = " (esc)"

// viewMark stands behind the title when nothing else says that rows are hidden.
const viewMark = " (v to view)"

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
// the cursor in full, what is asked about, the question, the other answers, the
// reasons. Once v was pressed it goes to a page of what is asked about and the reasons.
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
	left := height - len(title) - len(options) - len(under)
	// take gives rows a place of had rows when there is one for all of them.
	take := func(rows []string, had int) bool {
		if n := len(rows) - had; n <= left {
			left -= n
			return true
		}
		return false
	}
	all := slices.Concat(p.body, p.notes)
	if len(p.title) > 1 {
		if t := capRows(slices.Clone(p.title), styles); len(t) == len(p.title) && take(t, 1) {
			title = t
		} else {
			all = append(all, p.title...)
		}
	}
	const leastPage = 2 // a row and what page it is
	if st.viewed && len(all) > 0 && left >= leastPage && (st.typing || st.cursor == d.start) {
		page, next := d.page(all, left, 0, inner, st, styles)
		return slices.Concat(title, page, options, under), max(1, len(all)-len(page)), next // the question is, at least
	}
	var picked []string
	if !st.typing {
		picked = optionRows(d.optionLabel(st.cursor), st.cursor+1, true, inner, styles)
		if !take(picked, 1) {
			picked = append(picked[:max(0, left):max(0, left)], picked[max(0, left)]+styles.Dim("…"))
			left = 0
		}
	}
	body := p.body[:min(len(p.body), dialogMinBody, max(0, left))]
	left -= len(body)
	question := p.question
	if !take(question, 0) {
		question = nil
	}
	var answers []string
	for i := range options {
		row := options[i : i+1]
		if i == st.cursor {
			row = picked
		} else if whole := optionRows(d.optionLabel(i), i+1, false, inner, styles); take(whole, 1) {
			row = whole
		}
		answers = append(answers, row...)
	}
	notes := p.notes
	if !take(notes, 0) {
		notes = nil
	}
	more := p.body[len(body):min(len(p.body), len(body)+max(0, left))]
	body, left = append(body[:len(body):len(body)], more...), left-len(more)

	if hidden = len(all) - len(body) - len(notes); hidden == 0 {
		return slices.Concat(title, body, notes, question, answers, under), 0, 0
	}
	if left <= 0 && len(body) > 1 && len(body) < len(p.body) && !st.typing { // the last of these rows gives up its place
		hidden, left, body = hidden+1, left+1, body[:len(body)-1]
	}
	next = len(body)
	switch last := len(title) - 1; {
	case st.typing: // v is a letter of the note
	case left > 0 && len(body) > 0:
		body = append(body, styles.Dim(pageMark(0, len(body), len(all), inner)))
	case last >= 0 && visibleWidth(title[last]+viewMark) <= inner:
		title[last] += styles.Dim(viewMark)
	}
	return slices.Concat(title, body, notes, question, answers, under), hidden, next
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
