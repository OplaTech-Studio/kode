package textutil

import (
	"errors"
	"slices"
	"strings"
)

// Errors of CutFrontmatter.
var (
	ErrNoFrontmatter       = errors.New("missing opening --- YAML frontmatter fence")
	ErrFrontmatterNotEnded = errors.New("frontmatter opens with --- but has no closing --- line")
)

// CutFrontmatter splits a Markdown document into the YAML between its two ---
// lines and the text below them. A byte order mark, blank lines above the first
// fence and spaces or a CR after a fence are ignored. The YAML starts with a
// newline for every line of the document above it, so a parser's line numbers
// are those of the document.
func CutFrontmatter(raw string) (block, body string, err error) {
	text := strings.ReplaceAll(strings.TrimPrefix(raw, "\ufeff"), "\r\n", "\n")
	lines := strings.SplitAfter(text, "\n")
	start, end := fences(lines)
	switch {
	case start < 0:
		return "", text, ErrNoFrontmatter
	case end < 0:
		return "", "", ErrFrontmatterNotEnded
	}
	return strings.Repeat("\n", start+1) + strings.Join(lines[start+1:end], ""), strings.Join(lines[end+1:], ""), nil
}

// FrontmatterLines is how many of the lines a document begins with CutFrontmatter
// cuts off, or 0.
func FrontmatterLines(lines []string) int {
	_, end := fences(lines)
	return end + 1
}

// fences are the lines of the two fences, each -1 when there is none.
func fences(lines []string) (start, end int) {
	start = slices.IndexFunc(lines, func(line string) bool { return strings.Trim(line, "\ufeff \t\r\n") != "" })
	if start < 0 || !isFence(strings.TrimPrefix(lines[start], "\ufeff")) {
		return -1, -1
	}
	if end = slices.IndexFunc(lines[start+1:], isFence); end >= 0 {
		end += start + 1
	}
	return start, end
}

func isFence(line string) bool { return strings.TrimRight(line, " \t\r\n") == "---" }
