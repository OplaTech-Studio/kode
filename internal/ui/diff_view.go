package ui

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// ArtifactDiff is the kind of an artifact that is a diff. It is laid out line
// by line in the colours of a diff instead of as Markdown, and has no
// revisions.
const ArtifactDiff = "diff"

// maxDiffLineRunes is how much of one line of a diff is shown.
const maxDiffLineRunes = 2000

// hunkStart is where a hunk begins in the old and in the new file, by its header
// "@@ -12,3 +14,5 @@".
func hunkStart(header string) (was, is int) {
	at := func(field, sign string) int {
		n, _, _ := strings.Cut(strings.TrimPrefix(field, sign), ",")
		line, _ := strconv.Atoi(n)
		return line
	}
	if f := strings.Fields(header); len(f) > 2 {
		return at(f[1], "-"), at(f[2], "+")
	}
	return 0, 0
}

// layoutDiff is layoutArtifact for a diff: each line is a unit of its own, with
// the number that it has in the file. A line that no hunk can hold heads a file.
func layoutDiff(st Styles, text string, width int) (rows []string, rowUnit []int, units []artifactUnit) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	// Line ends of Windows show only where a change is about them.
	windows := !slices.ContainsFunc(lines, func(l string) bool {
		return l != "" && strings.ContainsRune(" +-", rune(l[0])) && !strings.HasPrefix(l, "+++ ") && !strings.HasPrefix(l, "--- ") && !strings.HasSuffix(l, "\r")
	})
	was, is := 0, 0 // the next lines of the old and the new file, 0 outside a hunk
	for i, line := range lines {
		if windows {
			line = strings.TrimSuffix(line, "\r")
		}
		style, num := st.Bold, 0
		switch {
		case strings.HasPrefix(line, " "):
			style, num = TermSafe, is
			was, is = was+1, is+1
		case line == "" || line[0] == '\\':
			style = TermSafe
		case line[0] == '+':
			style, num = st.DiffAdd, is
			is++
		case line[0] == '-':
			style, num = st.DiffDel, was
			was++
		case line[0] == '@':
			style = st.Dim
			was, is = hunkStart(line)
		}
		if n := utf8.RuneCountInString(line); n > maxDiffLineRunes {
			line = string([]rune(line)[:maxDiffLineRunes]) + " … " + strconv.Itoa(n-maxDiffLineRunes) + " more characters"
		}
		u := artifactUnit{start: i + 1, end: i + 1, num: num, row0: len(rows), blank: line == ""}
		for _, row := range wrapDiffLine(TermSafe(strings.ReplaceAll(line, "\t", codeTabSpaces)), max(8, width)) {
			rows = append(rows, style(row))
			rowUnit = append(rowUnit, len(units))
		}
		u.row1 = len(rows)
		units = append(units, u)
	}
	return rows, rowUnit, units
}

// lineGoesOn begins each row after the first of a line that is wider than the view: the
// break is none of the file.
const lineGoesOn = "↳ "

// wrapDiffLine lays a line of a diff out in rows of at most width columns, broken after a
// space where there is one.
func wrapDiffLine(line string, width int) []string {
	if uniseg.StringWidth(line) <= width {
		return []string{line}
	}
	var rows []string
	for i, spans := range wrapCodeSpans([]styledSpan{{text: line}}, max(1, width-uniseg.StringWidth(lineGoesOn))) {
		row := spansText(spans, NewStyles(true))
		if i > 0 {
			row = lineGoesOn + row
		}
		rows = append(rows, row)
	}
	return rows
}

// layoutOf lays out the text of an artifact of the given kind.
func layoutOf(st Styles, kind, text string, width int) (rows []string, rowUnit []int, units []artifactUnit) {
	if kind == ArtifactDiff {
		return layoutDiff(st, text, width)
	}
	return layoutArtifact(st, text, width)
}

// DiffSource is a diff for ViewArtifact. The comments the user leaves live as
// long as it does; the caller passes them on.
type DiffSource struct {
	name, summary, text string
	comments            []ArtifactComment
	made                int
	// Applies and Closing are those of ArtifactInfo.
	Applies bool
	Closing string
}

// NewDiffSource shows text, a diff with a heading line for each file, under
// name; summary says how much it changes.
func NewDiffSource(name, summary, text string) *DiffSource {
	return &DiffSource{name: name, summary: summary, text: text}
}

// DiffText is the hunks between two versions of a file as a DiffSource shows
// them, and how many lines they add and remove.
func DiffText(before, after string) (hunks string, added, deleted int) {
	var b strings.Builder
	notes, places := diffOf(before, after)
	for _, note := range notes {
		b.WriteString(note + "\n")
	}
	for _, h := range places {
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", h.oldStart, h.oldCount, h.newStart, h.newCount)
		for _, op := range h.ops {
			sign := " "
			switch op.kind {
			case diffInsert:
				sign = "+"
				added++
			case diffDelete:
				sign = "-"
				deleted++
			}
			b.WriteString(sign + op.text + "\n")
		}
	}
	return b.String(), added, deleted
}

func (d *DiffSource) Info() (ArtifactInfo, error) {
	return ArtifactInfo{Name: d.name, Kind: ArtifactDiff, Status: d.summary, Applies: d.Applies, Closing: d.Closing}, nil
}

func (d *DiffSource) Content(int) (string, error) { return d.text, nil }

func (d *DiffSource) Comments() ([]ArtifactComment, error) { return slices.Clone(d.comments), nil }

// AddComment quotes the lines the comment is on.
func (d *DiffSource) AddComment(c ArtifactComment) error {
	lines := strings.Split(d.text, "\n")
	if c.LineStart < 1 || c.LineEnd > len(lines) || c.LineStart > c.LineEnd {
		return errors.New("the diff has no such lines")
	}
	d.made++
	c.ID = strconv.Itoa(d.made)
	c.Quote = strings.Join(lines[c.LineStart-1:c.LineEnd], "\n")
	d.comments = append(d.comments, c)
	return nil
}

func (d *DiffSource) EditComment(id, body string) error {
	return d.change(id, func(c *ArtifactComment) { c.Body = body })
}

func (d *DiffSource) ResolveComment(id string, resolved bool) error {
	return d.change(id, func(c *ArtifactComment) { c.Resolved = resolved })
}

func (d *DiffSource) DeleteComment(id string) error {
	d.comments = slices.DeleteFunc(d.comments, func(c ArtifactComment) bool { return c.ID == id })
	return nil
}

func (d *DiffSource) change(id string, edit func(*ArtifactComment)) error {
	i := slices.IndexFunc(d.comments, func(c ArtifactComment) bool { return c.ID == id })
	if i < 0 {
		return errors.New("the comment is gone")
	}
	edit(&d.comments[i])
	return nil
}
