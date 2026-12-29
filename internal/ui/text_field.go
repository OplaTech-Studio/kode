package ui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// unseenBlanks are blanks that nobody sees. An input method, as for Vietnamese, types
// one to end a completion before it replaces letters, and takes it back with a
// backspace of its own.
const unseenBlanks = "\u00a0\u202f\u200b\u2060\ufeff"

// typedText is the text of a key. An unseen blank at its end becomes a space: an input
// that left the blank out would lose a letter to the backspace that is meant for it.
// One inside a longer text belongs to it, as in the name of a screenshot dragged here.
func typedText(raw string) string {
	text := sanitizeInputText(raw, false)
	if r, n := utf8.DecodeLastRuneInString(text); strings.ContainsRune(unseenBlanks, r) {
		return text[:len(text)-n] + " "
	}
	return text
}

// maxFieldBytes bounds the text of a small input.
const maxFieldBytes = 4 << 10

// textField is the text of a small input and the caret in it. Who owns it decides what
// it takes, and draws it.
type textField struct {
	clusters []string
	cursor   int
}

func (f *textField) String() string { return strings.Join(f.clusters, "") }

func (f *textField) empty() bool { return len(f.clusters) == 0 }

// set replaces the text and puts the caret at its end.
func (f *textField) set(text string) {
	f.clusters = splitGraphemes(text)
	f.cursor = len(f.clusters)
}

// insert puts text at the caret, cut to what the field takes, and reports whether all
// of it went in.
func (f *textField) insert(text string) (whole bool) {
	fits := cutGraphemes(text, max(0, maxFieldBytes-len(f.String())))
	before := strings.Join(f.clusters[:f.cursor], "") + fits
	// An accent joins the letter before it, also when it is typed by itself.
	f.clusters = splitGraphemes(before + strings.Join(f.clusters[f.cursor:], ""))
	f.cursor = min(len(splitGraphemes(before)), len(f.clusters))
	return len(fits) == len(text)
}

// edit applies a key that moves the caret or deletes, as in the input box.
func (f *textField) edit(ev inputEvent) {
	switch ev.kind {
	case keyBackspace:
		f.deleteTo(f.cursor - 1)
	case keyDelete:
		f.deleteTo(f.cursor + 1)
	case keyCtrlU:
		f.deleteTo(0)
	case keyCtrlK:
		f.deleteTo(len(f.clusters))
	case keyCtrlW:
		f.deleteTo(wordBefore(f.clusters, f.cursor, oneCluster))
	case keyWordOut:
		f.deleteTo(wordAfter(f.clusters, f.cursor, oneCluster))
	case keyWordLeft:
		f.cursor = wordBefore(f.clusters, f.cursor, oneCluster)
	case keyWordRight:
		f.cursor = wordAfter(f.clusters, f.cursor, oneCluster)
	case keyLeft:
		f.cursor = max(0, f.cursor-1)
	case keyRight:
		f.cursor = min(len(f.clusters), f.cursor+1)
	case keyHome:
		f.cursor = 0
	case keyEnd:
		f.cursor = len(f.clusters)
	}
}

// typedQuery is query after a key, for what is searched as it is typed and has no caret:
// it takes text, also pasted, and the keys that delete.
func typedQuery(query []rune, ev inputEvent) []rune {
	var f textField
	f.set(string(query))
	switch ev.kind {
	case keyText, keyPaste:
		f.insert(strings.Map(func(r rune) rune {
			switch {
			case unicode.IsSpace(r):
				return ' '
			case unicode.IsPrint(r):
				return r
			}
			return -1
		}, strings.TrimRight(ev.text, "\r\n")))
	case keyBackspace, keyCtrlU, keyCtrlW:
		f.edit(ev)
	}
	return []rune(f.String())
}

// deleteTo removes what is between the caret and cluster to.
func (f *textField) deleteTo(to int) {
	from, to := min(f.cursor, max(0, to)), max(f.cursor, min(to, len(f.clusters)))
	f.clusters = append(f.clusters[:from], f.clusters[to:]...)
	f.cursor = from
}

// oneCluster is what the caret of a small input takes in one step.
func oneCluster(i int) (from, to int) { return i, i + 1 }

// moveRow moves the caret by rows of the text as it is drawn width columns wide.
func (f *textField) moveRow(by, width int) {
	pos, end := wrapRows(f.clusters, 0, 0, width)
	if to, ok := rowAway(append(pos, end), f.cursor, by); ok {
		f.cursor = to
	}
}

// rows draws the text width columns wide, with the caret, and returns the row that
// has the caret.
func (f *textField) rows(width int, styles Styles) (rows []string, caretRow int) {
	pos, end := wrapRows(f.clusters, 0, 0, width)
	pos = append(pos, end)
	rows = make([]string, end.row+1)
	for i, p := range pos {
		cell := ""
		if i < len(f.clusters) && f.clusters[i] != "\n" {
			cell = TermSafe(f.clusters[i])
		}
		if i == f.cursor {
			cell = caretCell(cell, styles)
		}
		rows[p.row] += cell
	}
	return rows, pos[f.cursor].row
}

// commentText is what a comment takes of raw: text with line breaks, each other blank
// as a space, and nothing that hides or reorders what is read.
func commentText(raw string) string {
	raw = strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case unicode.IsSpace(r):
			return ' '
		case unsafeRune(r) || !unicode.IsPrint(r):
			return -1
		}
		return r
	}, raw)
}

// cutGraphemes returns the longest prefix of s that is at most n bytes and
// ends on a grapheme cluster boundary.
func cutGraphemes(s string, n int) string {
	end := 0
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		_, to := g.Positions()
		if to > n {
			break
		}
		end = to
	}
	return s[:end]
}
