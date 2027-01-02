package ui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	// shownChangedLines is how many lines of an edit stand under it in the conversation.
	shownChangedLines = 20
	// shownNewLines is how many of a file that is new.
	shownNewLines = 10
	// shownLineBytes is how much of one line: a minified file is a single one of a megabyte.
	shownLineBytes = 600
)

// changedLine is a line of a change as the user reads it. num is its number in the file,
// in the old one when it is removed, and 0 for a note and for a gap between two places.
type changedLine struct {
	kind diffOpKind
	num  int
	text string
}

// diffOf is the places that differ between two versions of a file, each with a few lines
// around it, and notes on what these do not show.
func diffOf(oldContent, newContent string) (notes []string, places []diffHunk) {
	if oldContent == newContent {
		return []string{"(no content changes)"}, nil
	}
	ops := computeDiffOps(textutil.SplitNormalizedLines(oldContent), textutil.SplitNormalizedLines(newContent))
	places = buildDiffHunks(ops, diffContextLines)
	return invisibleChanges(oldContent, newContent, len(places) == 0), places
}

// Place is where two versions of a list differ: the number of its first entry in the old
// one and in the new one, counted from 1, and how many it has there. Where it has none, the
// number is that of the entry before.
type Place struct{ Was, WasCount, Is, IsCount int }

// Places compares two versions of a list, such as the lines of a file.
func Places(was, is []string) []Place {
	var places []Place
	for _, h := range buildDiffHunks(computeDiffOps(was, is), 0) {
		places = append(places, Place{h.oldStart, h.oldCount, h.newStart, h.newCount})
	}
	return places
}

// changedLines is what an edit does to a file, line by line as the user reads it.
func changedLines(oldContent, newContent string) []changedLine {
	if strings.ContainsRune(oldContent, 0) || strings.ContainsRune(newContent, 0) {
		return []changedLine{{kind: diffMeta, text: fmt.Sprintf("binary file, %s, %d after", countOf(len(oldContent), "byte", "bytes"), len(newContent))}}
	}
	notes, places := diffOf(oldContent, newContent)
	var out []changedLine
	for _, note := range notes {
		out = append(out, changedLine{kind: diffMeta, text: note})
	}
	for i, h := range places {
		if i > 0 {
			out = append(out, changedLine{kind: diffMeta, text: "…"})
		}
		was, is := h.oldStart, h.newStart
		for _, op := range h.ops {
			num := is
			if op.kind == diffDelete {
				num = was
			}
			out = append(out, changedLine{kind: op.kind, num: num, text: op.text})
			if op.kind != diffInsert {
				was++
			}
			if op.kind != diffDelete {
				is++
			}
		}
	}
	return out
}

// changedRows lays lines out in rows of at most width columns: the number, the sign and
// the text, removed ones red and added ones green.
func changedRows(lines []changedLine, width int, styles Styles) []string {
	most := 0
	for _, l := range lines {
		most = max(most, l.num)
	}
	digits := len(strconv.Itoa(most))
	lead := strings.Repeat(" ", digits+1)
	var out []string
	for _, l := range lines {
		if l.kind == diffMeta {
			out = append(out, styles.Dim(ellipsize(lead+l.text, width)))
			continue
		}
		number, sign, style := fmt.Sprintf("%*d ", digits, l.num), "  ", styles.Plain
		switch l.kind {
		case diffDelete:
			sign, style = "- ", styles.DiffDel
		case diffInsert:
			sign, style = "+ ", styles.DiffAdd
		}
		for i, seg := range wrapDiffLine(TermSafe(expandTabs(l.text)), max(8, width-len(number)-len(sign))) {
			if i > 0 {
				number, sign = lead, "  "
			}
			out = append(out, styles.Dim(number)+style(sign+seg))
		}
	}
	return out
}

// shownChange is a change as the conversation has it: the first lines of each file, and
// how many more there are, which ctrl+o shows.
type shownChange struct {
	files []changedFile
	more  int
	cut   bool // a line is not there as a whole, which ctrl+o shows too
	link  string
}

type changedFile struct {
	path  string // "" when the call names the only file
	lines []changedLine
}

// cutLongLines leaves of each very long line the part where it differs from the one that it
// was, or became.
func cutLongLines(lines []changedLine) (shown []changedLine, cut bool) {
	shown = slices.Clone(lines)
	for start := 0; start < len(lines); {
		removed := start
		for removed < len(lines) && lines[removed].kind == diffDelete {
			removed++
		}
		end := removed
		for end < len(lines) && lines[end].kind == diffInsert {
			end++
		}
		end = max(end, start+1)
		for i := start; i < end; i++ {
			other := i + removed - start
			if i >= removed {
				other = i - (removed - start)
			}
			if len(lines[i].text) <= shownLineBytes {
				continue
			}
			from := 0
			if other >= start && other < end && lines[other].kind != lines[i].kind {
				from = differsFrom(lines[i].text, lines[other].text)
			}
			shown[i].text, cut = partOf(lines[i].text, from), true
		}
		start = end
	}
	return shown, cut
}

// differsFrom is where a and b begin to be different.
func differsFrom(a, b string) int {
	n := 0
	for n < min(len(a), len(b)) && a[n] == b[n] {
		n++
	}
	return n
}

// partOf is text around the byte at, with a mark for what is left out.
func partOf(text string, at int) string {
	rest := textutil.TailUTF8(text, len(text)-max(0, at-shownLineBytes/4))
	part := textutil.Cut(rest, shownLineBytes, " …")
	if len(rest) < len(text) {
		part = "… " + part
	}
	return part
}

// changeOf lays out what c changed.
func (a *Activity) changeOf(c ToolCall) (out shownChange) {
	var all strings.Builder
	for _, f := range c.Changes {
		file := changedFile{lines: changedLines(f.OldContent, f.NewContent)}
		if len(c.Changes) > 1 {
			file.path = TermSafe(f.Path)
			all.WriteString(file.path + "\n")
		}
		all.WriteString(strings.Join(changedRows(file.lines, 1<<20, NewStyles(true)), "\n") + "\n")
		most := shownChangedLines
		if f.OldContent == "" {
			most = shownNewLines
		}
		if more := len(file.lines) - most; more > 1 { // the note takes a row, too
			file.lines, out.more = file.lines[:most], out.more+more
		}
		var cut bool
		file.lines, cut = cutLongLines(file.lines)
		out.cut = out.cut || cut
		out.files = append(out.files, file)
	}
	if out.more > 0 || out.cut {
		out.link = a.keepThought(passage{toolHead(c.Agent, c.Label), all.String()})
	}
	return out
}

// changeRows are the rows of ch under a call.
func (r *Renderer) changeRows(ch shownChange) []string {
	width := max(12, r.cols()-1-toolResultCols)
	var out []string
	for _, f := range ch.files {
		if f.path != "" {
			out = append(out, r.styles.Bold(ellipsize(f.path, width)))
		}
		out = append(out, changedRows(f.lines, width, r.styles)...)
	}
	note := ""
	switch {
	case ch.more > 0:
		note = "… " + strconv.Itoa(ch.more) + " more lines (ctrl+o to show)"
	case ch.cut:
		note = "… the rest of the long lines (ctrl+o to show)"
	}
	if note != "" {
		out = append(out, r.folded(r.styles.Dim(ellipsize(note, width)), ch.link))
	}
	return out
}
