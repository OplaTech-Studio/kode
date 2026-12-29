package ui

import "strings"

// tableDrawing holds the styled cells of one table and the widths its
// columns are drawn in.
type tableDrawing struct {
	m    *markdownStream
	head [][]styledSpan
	body [][][]styledSpan
	colW []int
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
		avail := m.innerWidth()
		if td.tooNarrow(avail) {
			return m.emitTableRows(td.head, td.body)
		}
		td.fitColumns(avail)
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

// tableFrameWidth is the width the "│ " before and " │" after each column
// take.
func tableFrameWidth(numCols int) int { return 3*numCols + 1 }

// tooNarrow reports a table whose columns, each at least minTableCellWidth
// wide inside that frame, do not fit in avail.
func (td *tableDrawing) tooNarrow(avail int) bool {
	numCols := len(td.head)
	return tableFrameWidth(numCols)+minTableCellWidth*numCols > avail
}

// fitColumns measures the columns at least three wide and then narrows the
// widest, no further than minTableCellWidth, until the table fits in avail;
// the cells of a narrowed column wrap.
func (td *tableDrawing) fitColumns(avail int) {
	td.colW = make([]int, len(td.head))
	measureColumns(td.colW, td.head)
	for _, row := range td.body {
		measureColumns(td.colW, row)
	}
	narrowToFit(td.colW, tableFrameWidth(len(td.head)), avail)
}

// measureColumns widens colW to the spans of one row's cells.
func measureColumns(colW []int, row [][]styledSpan) {
	for c, cell := range row {
		colW[c] = max(colW[c], 3, spansWidth(cell))
	}
}

// narrowToFit shrinks the widest column by a column at a time until colW and
// overhead fit in avail.
func narrowToFit(colW []int, overhead, avail int) {
	totalW := overhead
	for _, w := range colW {
		totalW += w
	}
	for totalW > avail {
		widest := widestShrinkable(colW)
		if widest < 0 {
			return
		}
		colW[widest]--
		totalW--
	}
}

// widestShrinkable is the index of the widest column still above
// minTableCellWidth, or -1 when no column can shrink.
func widestShrinkable(colW []int) int {
	widest := -1
	for c, w := range colW {
		if w > minTableCellWidth && (widest < 0 || w > colW[widest]) {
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
		b.WriteString(strings.Repeat("─", w+2))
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
		b.WriteByte(' ')
		b.WriteString(td.m.renderSpans(seg))
		b.WriteString(strings.Repeat(" ", max(0, td.colW[c]-spansWidth(seg))+1))
		b.WriteString(td.m.styles.Dim("│"))
	}
	return b.String()
}
