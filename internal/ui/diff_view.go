package ui

import (
	"errors"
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

// layoutDiff is layoutArtifact for a diff: each line is a unit of its own. A
// line that no hunk can hold heads a file.
func layoutDiff(st Styles, text string, width int) (rows []string, rowUnit []int, units []artifactUnit) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	// Line ends of Windows show only where a change is about them.
	windows := !slices.ContainsFunc(lines, func(l string) bool {
		return l != "" && strings.ContainsRune(" +-", rune(l[0])) && !strings.HasPrefix(l, "+++ ") && !strings.HasPrefix(l, "--- ") && !strings.HasSuffix(l, "\r")
	})
	for i, line := range lines {
		if windows {
			line = strings.TrimSuffix(line, "\r")
		}
		style := st.Bold
		switch {
		case line == "" || strings.HasPrefix(line, " "), strings.HasPrefix(line, `\`):
			style = TermSafe
		case line[0] == '+':
			style = st.DiffAdd
		case line[0] == '-':
			style = st.DiffDel
		case line[0] == '@':
			style = st.Dim
		}
		if n := utf8.RuneCountInString(line); n > maxDiffLineRunes {
			line = string([]rune(line)[:maxDiffLineRunes]) + " … " + strconv.Itoa(n-maxDiffLineRunes) + " more characters"
		}
		u := artifactUnit{start: i + 1, end: i + 1, row0: len(rows), blank: line == ""}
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
}

// NewDiffSource shows text, a diff with a heading line for each file, under
// name; summary says how much it changes.
func NewDiffSource(name, summary, text string) *DiffSource {
	return &DiffSource{name: name, summary: summary, text: text}
}

// DiffText is the hunks between two versions of a file as a DiffSource shows
// them, and how many lines they add and remove.
func DiffText(before, after string) (hunks string, added, deleted int) {
	lines, _ := diffLines("", before, after, -1)
	var b strings.Builder
	for _, l := range lines {
		switch {
		case l.kind == diffInsert:
			added++
		case l.kind == diffDelete:
			deleted++
		case l.kind == diffMeta && (strings.HasPrefix(l.text, "--- ") || strings.HasPrefix(l.text, "+++ ")):
			continue // the heading of the file names it
		}
		b.WriteString(l.text + "\n")
	}
	return b.String(), added, deleted
}

func (d *DiffSource) Info() (ArtifactInfo, error) {
	return ArtifactInfo{Name: d.name, Kind: ArtifactDiff, Status: d.summary}, nil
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
