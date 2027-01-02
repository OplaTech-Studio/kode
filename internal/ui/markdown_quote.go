package ui

import (
	"io"
	"strings"
)

const maxQuoteDepth = 8

// parseQuotePrefix strips up to limit leading ">" block-quote markers from
// line, each preceded by optional spaces or tabs and followed by at most one
// space so indentation inside quoted code or nested lists stays intact.
func parseQuotePrefix(line string, limit int) (depth int, rest string, offset int) {
	i := 0
	for depth < limit {
		j := i
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j >= len(line) || line[j] != '>' {
			break
		}
		j++
		if j < len(line) && line[j] == ' ' {
			j++
		}
		depth++
		i = j
	}
	return depth, line[i:], i
}

// innerWidthAt is the content width inside depth levels of block quote.
func (m *markdownStream) innerWidthAt(depth int) int {
	return max(8, m.termWidth()-2-2*depth)
}

// graphicWidth is the width left for a chart, plot, diagram or inline image.
func (m *markdownStream) graphicWidth() int {
	return max(8, m.innerWidth()-2)
}

// quoteBars returns the dimmed vertical bar prefix for depth levels of
// block quote, with a trailing space when content follows on the same row.
func (m *markdownStream) quoteBars(depth int, trailingSpace bool) string {
	if depth <= 0 {
		return ""
	}
	bars := strings.Repeat("│ ", depth)
	if !trailingSpace {
		bars = strings.TrimRight(bars, " ")
	}
	return m.styles.Dim(bars)
}

// emitBlank writes an empty separator row at the given quote depth, keeping
// the quote bars unbroken inside a quote without leaving trailing spaces.
func (m *markdownStream) emitBlank(depth int) error {
	if depth <= 0 {
		_, err := io.WriteString(m.out, "\n")
		return err
	}
	_, err := io.WriteString(m.out, "  "+m.quoteBars(depth, false)+"\n")
	return err
}

// setQuoteDepth transitions the stream from its current quote depth to depth,
// flushing any open table, formula or code block at the old depth first.
func (m *markdownStream) setQuoteDepth(depth int) error {
	if depth == m.quoteDepth {
		return nil
	}
	if err := m.flushPendingTable(); err != nil {
		return err
	}
	if err := m.flushMath(); err != nil {
		return err
	}
	if m.inCode {
		if err := m.closeCodeBlock(); err != nil {
			return err
		}
	}
	m.drawn = false
	if depth < m.quoteDepth && m.lastDepth > depth {
		m.lastDepth = depth
		m.lastBlock = blockQuote
	}
	m.quoteDepth = depth
	return nil
}

// processLongLine handles a source line longer than maxMarkdownLineBytes in
// linear time while keeping block-quote prefixes intact.
func (m *markdownStream) processLongLine(line string) error {
	if _, _, ok := m.progressiveLayout(line); ok {
		if err := m.progressLine(line); err != nil {
			return err
		}
		if m.progActive {
			return m.finishProgressLine(line)
		}
	}
	depth, inner, _ := parseQuotePrefix(line, maxQuoteDepth)
	if err := m.setQuoteDepth(depth); err != nil {
		return err
	}
	if err := m.flushPendingTable(); err != nil {
		return err
	}
	if err := m.beginBlock(blockParagraph); err != nil {
		return err
	}
	spans := []styledSpan{{text: strings.TrimSpace(inner)}}
	if depth > 0 {
		spans[0].style |= spanItalic | spanDim
	}
	return m.emitWrappedSpans(spans, "", 0, "", 0)
}
