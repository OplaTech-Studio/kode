package ui

// wrapRows lays clusters out in rows of at most width columns, the first row
// starting at column first and later ones at indent. A row breaks at "\n",
// before a word that does not fit the rest of the row, and inside a word wider
// than a whole row; a space that does not fit hangs in the column after the
// last instead of starting the next row. It returns where each cluster is
// drawn (a "\n" sits at the end of its row) and where the cursor goes after
// the last cluster.
func wrapRows(clusters []string, first, indent, width int) ([]cellPos, cellPos) {
	return layOut(cellsOf(clusters), first, indent, width)
}

// textCell is what the layout asks of a cluster, for a text that is tried at many widths.
type textCell struct {
	cols       int
	blank, end bool // end is a "\n"
}

func cellsOf(clusters []string) []textCell {
	cells := make([]textCell, len(clusters))
	for i, cl := range clusters {
		if cells[i].end = cl == "\n"; !cells[i].end {
			cells[i].cols, cells[i].blank = clusterCols(cl), isBlankCluster(cl)
		}
	}
	return cells
}

func layOut(cells []textCell, first, indent, width int) ([]cellPos, cellPos) {
	pos := make([]cellPos, len(cells))
	row, col, rowStart := 0, first, first
	next := func() { row, col, rowStart = row+1, indent, indent }
	for i, cl := range cells {
		if cl.end {
			pos[i] = cellPos{row, col}
			next()
			continue
		}
		w := cl.cols
		if cl.blank {
			if col+w > width && (w > 1 || col != width) {
				next()
			}
			pos[i] = cellPos{row, col}
			col += w
			continue
		}
		if col > rowStart && (i == 0 || cells[i-1].blank) {
			wordW := 0
			for j := i; j < len(cells) && !cells[j].end && !cells[j].blank; j++ {
				wordW += cells[j].cols
			}
			if col+wordW > width && wordW <= width-indent {
				next()
			}
		}
		if col+w > width && col > rowStart {
			next()
		}
		pos[i] = cellPos{row, col}
		col += w
	}
	if col > width {
		return pos, cellPos{row + 1, indent}
	}
	return pos, cellPos{row, col}
}
