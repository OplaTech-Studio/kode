package ui

// minTermWidth is the least that kode can draw in.
const minTermWidth = 20

// drawnCols is the width to draw in where the terminal says that it has cols: the default
// when it does not know.
func drawnCols(cols int) int {
	if cols <= 0 {
		return defaultTermWidth
	}
	return max(cols, minTermWidth)
}

// narrowRows is what stands in place of kode in a window that is too narrow for it, and nil
// for any other.
func narrowRows(cols int) []string {
	if cols <= 0 || cols >= minTermWidth {
		return nil
	}
	return wrapWords("Widen this window: kode needs 20 columns.", cols)
}
