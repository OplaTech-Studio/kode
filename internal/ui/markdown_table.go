package ui

import (
	"slices"
	"strings"

	"github.com/rivo/uniseg"
)

// tableDrawing holds the styled cells of one table and the widths its
// columns are drawn in.
type tableDrawing struct {
	m    *markdownStream
	head [][]styledSpan
	body [][][]styledSpan
	colW []int
	pad  int // the blanks on each side of a cell
	side []cellSide
}

// cellSide is where the text of a column stands.
type cellSide uint8

const (
	sideLeft cellSide = iota
	sideMiddle
	sideRight
)

// columnSides reads the sides from the row under the header: ":-:" is the middle and
// "-:" the right.
func columnSides(separator string) []cellSide {
	cells := splitTableRow(separator)
	out := make([]cellSide, len(cells))
	for i, cell := range cells {
		cell = strings.TrimSpace(cell)
		switch {
		case !strings.HasSuffix(cell, ":"):
		case strings.HasPrefix(cell, ":"):
			out[i] = sideMiddle
		default:
			out[i] = sideRight
		}
	}
	return out
}

// flushTable draws the table collected in tableRaw: a bordered table when the
// second line is a separator row, and the lines as paragraphs otherwise.
func (m *markdownStream) flushTable() error {
	raw := m.tableRaw
	m.tableRaw = nil
	if len(raw) < 2 || !isTableSeparatorRow(raw[1]) {
		return m.emitTableParagraphs(raw)
	}
	headers := splitTableRow(raw[0])
	if len(headers) == 0 {
		return nil
	}
	if err := m.beginBlock(blockTable); err != nil {
		return err
	}
	err := m.emitBlock(func(m *markdownStream) error {
		td := m.newTableDrawing(headers, raw[2:])
		td.side = columnSides(raw[1])
		if !td.fitColumns(m.innerWidth()) {
			return m.emitTableRows(td.head, td.body)
		}
		return td.draw()
	})
	if err != nil {
		return err
	}
	return m.drawImages()
}

// emitTableParagraphs prints the lines collected as a table that has no
// separator row, as ordinary paragraph text.
func (m *markdownStream) emitTableParagraphs(raw []string) error {
	for _, line := range raw {
		if err := m.beginBlock(blockParagraph); err != nil {
			return err
		}
		spans := m.inline(strings.TrimSpace(line))
		if m.quoteDepth > 0 {
			for i := range spans {
				spans[i].style |= spanItalic | spanDim
			}
		}
		if err := m.emitWrappedSpans(spans, "", 0, "", 0); err != nil {
			return err
		}
		if err := m.drawImages(); err != nil {
			return err
		}
	}
	return nil
}

// newTableDrawing wraps the header cells and the body lines in the inline
// styles of their block: bold headers, plain body cells, every row padded to
// the header's columns. Cells keep their inline styles and links; their
// images draw below the table.
func (m *markdownStream) newTableDrawing(headers, lines []string) *tableDrawing {
	td := &tableDrawing{m: m, head: m.styledCells(headers, spanBold)}
	td.body = make([][][]styledSpan, 0, len(lines))
	for _, line := range lines {
		cells := splitTableRow(line)
		for len(cells) < len(headers) {
			cells = append(cells, "")
		}
		if last := len(headers) - 1; len(cells) > len(headers) {
			// Nobody sees the source here: what is too much stays in the last column.
			cells[last] = strings.Join(cells[last:], " | ")
		}
		td.body = append(td.body, m.styledCells(cells[:len(headers)], spanPlain))
	}
	return td
}

// styledCells lays out one row's cells, each in its own inline styles under
// st.
func (m *markdownStream) styledCells(cells []string, st spanStyle) [][]styledSpan {
	out := make([][]styledSpan, len(cells))
	for c, cell := range cells {
		out[c] = m.inline(cell)
		for i := range out[c] {
			out[c][i].style |= st
		}
	}
	return out
}

// frameWidth is the width that the lines and the blanks between the columns take.
func (td *tableDrawing) frameWidth() int { return (2*td.pad+1)*len(td.head) + 1 }

// fitColumns measures the columns at least three wide and then narrows the widest
// until the table fits in avail; the cells of a narrowed column wrap. A word of up to
// minTableCellWidth columns, such as a number, stays whole: where there is no room for
// that the blanks around the cells go, and then fitColumns reports false.
func (td *tableDrawing) fitColumns(avail int) bool {
	td.colW = make([]int, len(td.head))
	least := make([]int, len(td.head))
	for _, row := range slices.Concat([][][]styledSpan{td.head}, td.body) {
		measureColumns(td.colW, row)
		for c, cell := range row {
			for word := range strings.FieldsSeq(spansPlain(cell)) {
				least[c] = max(least[c], min(minTableCellWidth, uniseg.StringWidth(word)))
			}
		}
	}
	total := 0
	for _, w := range least {
		total += max(w, 3)
	}
	for td.pad = 1; td.frameWidth()+total > avail; td.pad-- {
		if td.pad == 0 {
			return false
		}
	}
	narrowToFit(td.colW, least, td.frameWidth(), avail)
	return true
}

// spansPlain is the text of spans without their styles.
func spansPlain(spans []styledSpan) string {
	var b strings.Builder
	for _, sp := range spans {
		b.WriteString(sp.text)
	}
	return b.String()
}

// measureColumns widens colW to the spans of one row's cells.
func measureColumns(colW []int, row [][]styledSpan) {
	for c, cell := range row {
		colW[c] = max(colW[c], 3, spansWidth(cell))
	}
}

// narrowToFit shrinks the widest column by a column at a time until colW and
// overhead fit in avail, none below its least.
func narrowToFit(colW, least []int, overhead, avail int) {
	totalW := overhead
	for _, w := range colW {
		totalW += w
	}
	for totalW > avail {
		widest := widestShrinkable(colW, least)
		if widest < 0 {
			return
		}
		colW[widest]--
		totalW--
	}
}

// widestShrinkable is the index of the widest column still above its least, or -1 when
// no column can shrink.
func widestShrinkable(colW, least []int) int {
	widest := -1
	for c, w := range colW {
		if w > max(3, least[c]) && (widest < 0 || w > colW[widest]) {
			widest = c
		}
	}
	return widest
}

// draw prints the table between its borders: the header, a rule, then the
// body rows.
func (td *tableDrawing) draw() error {
	if err := td.border("┌", "┬", "┐"); err != nil {
		return err
	}
	if err := td.row(td.head); err != nil {
		return err
	}
	if err := td.border("├", "┼", "┤"); err != nil {
		return err
	}
	for _, row := range td.body {
		if err := td.row(row); err != nil {
			return err
		}
	}
	return td.border("└", "┴", "┘")
}

// border prints one rule of the frame: left, then each column over a run of
// mid, then right.
func (td *tableDrawing) border(left, mid, right string) error {
	var b strings.Builder
	b.WriteString(left)
	for c, w := range td.colW {
		if c > 0 {
			b.WriteString(mid)
		}
		b.WriteString(strings.Repeat("─", w+2*td.pad))
	}
	b.WriteString(right)
	return td.m.emitPrefixed(td.m.styles.Dim(b.String()))
}

// row prints one table row over as many lines as its tallest cell.
func (td *tableDrawing) row(cells [][]styledSpan) error {
	wrapped := make([][][]styledSpan, len(cells))
	height := 1
	for c, cell := range cells {
		wrapped[c] = wrapStyledWords(cell, td.colW[c], td.colW[c])
		height = max(height, len(wrapped[c]))
	}
	for line := range height {
		if err := td.m.emitPrefixed(td.rowLine(cells, wrapped, line)); err != nil {
			return err
		}
	}
	return nil
}

// rowLine is one line of a row: every cell, most times wrapped over several
// lines of its own, with the space around it inside its column.
func (td *tableDrawing) rowLine(cells [][]styledSpan, wrapped [][][]styledSpan, line int) string {
	var b strings.Builder
	b.WriteString(td.m.styles.Dim("│"))
	for c := range cells {
		var seg []styledSpan
		if line < len(wrapped[c]) {
			seg = wrapped[c][line]
		}
		free, before := max(0, td.colW[c]-spansWidth(seg)), 0
		if c < len(td.side) {
			before = []int{sideLeft: 0, sideMiddle: free / 2, sideRight: free}[td.side[c]]
		}
		b.WriteString(strings.Repeat(" ", td.pad+before))
		b.WriteString(td.m.renderSpans(seg))
		b.WriteString(strings.Repeat(" ", free-before+td.pad))
		b.WriteString(td.m.styles.Dim("│"))
	}
	return b.String()
}

func isTableCandidateLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "|") && strings.Contains(trimmed[1:], "|")
}

func isTableSeparatorRow(line string) bool {
	cells := splitTableRow(line)
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		c := strings.TrimSpace(cell)
		if c == "" {
			return false
		}
		c = strings.TrimPrefix(c, ":")
		c = strings.TrimSuffix(c, ":")
		if len(c) < 1 {
			return false
		}
		for i := 0; i < len(c); i++ {
			if c[i] != '-' {
				return false
			}
		}
	}
	return true
}

func splitTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	var cells []string
	var cur strings.Builder
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if trimmed[i] == '`' { // a pipe in a code span is text
			ticks := len(trimmed[i:]) - len(strings.TrimLeft(trimmed[i:], "`"))
			if end := strings.Index(trimmed[i+ticks:], trimmed[i:i+ticks]); end >= 0 {
				ticks += end + ticks
			}
			cur.WriteString(strings.ReplaceAll(trimmed[i:i+ticks], `\|`, "|"))
			i += ticks - 1
			continue
		}
		if formula, n, ok := mathSpan(trimmed[i:]); ok && strings.Contains(formula, "|") { // |x| is an absolute value
			cur.WriteString(trimmed[i : i+n])
			i += n - 1
			continue
		}
		if trimmed[i] == '|' {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(trimmed[i])
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	return cells
}
