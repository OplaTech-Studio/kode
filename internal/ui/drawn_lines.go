package ui

import (
	"errors"
	"strings"
)

// drawsWithBlanks reports whether line belongs to something drawn outside a code block:
// bars or lines whose blanks place them. Markdown drops those blanks, and a chart without
// them shows other numbers. Below such a line the labels keep theirs too.
func (m *markdownStream) drawsWithBlanks(line string) bool {
	text := strings.TrimSpace(line)
	placed := strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t") || strings.Contains(text, "  ")
	strokes := strings.ContainsFunc(line, func(r rune) bool { return r >= 0x2500 && r <= 0x259f }) // box drawing and block elements
	_, _, _, fence := parseOpeningFence(line)
	m.drawn = text != "" && !fence && (strokes && (placed || m.drawn) || m.drawn && placed)
	return m.drawn
}

// emitDrawn prints a line as it is, a wide one wrapped like code.
func (m *markdownStream) emitDrawn(line string) error {
	if err := errors.Join(m.flushPendingTable(), m.beginBlock(blockParagraph)); err != nil {
		return err
	}
	m.codeLang, m.codeIndent = "", 0
	return m.emitCodeLine(strings.ReplaceAll(line, "\t", codeTabSpaces))
}
