package ui

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// reflow cuts the logical lines in rows [0, keep) again at the current
// width: a row and the rows it autowrapped into become one line, which wraps
// anew. Rows from keep on (the live region, which its owner redraws) stay as
// they are. A cursor in the reflowed rows stays on its text; the returned
// row is where row mark went.
func (t *vt) reflow(keep, mark int) int {
	t.laid++
	keep = min(keep, len(t.lines))
	if keep < len(t.lines) {
		// The live region starts a line of its own.
		t.lines[keep].cont = false
	}
	r := &vtReflow{
		t:       t,
		w:       t.width,
		out:     make([]vtLine, 0, len(t.lines)+len(t.lines)/4),
		curIn:   t.row < keep,
		curRow:  t.row,
		curCol:  t.col,
		curWrap: t.wrapNext,
		mark:    mark,
		newMark: mark,
	}
	for i := 0; i < keep; {
		i = r.refitLine(i, keep)
	}
	return r.finish(keep)
}

// vtReflow holds the rows a reflow builds, and where the cursor and the row
// asked for land among them while the rows of a vt are cut again.
type vtReflow struct {
	t       *vt
	w       int
	out     []vtLine
	buf     []cell // the cells of one logical line, gathered to be cut again
	curIn   bool   // the cursor is in the rows being cut again
	curRow  int    // where the cursor lands
	curCol  int
	curWrap bool
	mark    int  // the row the caller asks about
	newMark int  // where that row lands
	soft    bool // of the line being cut: kode wrapped it, as hangs says
	hangs   int
}

// refitLine cuts the logical line that starts at row i — that row and the rows
// it autowrapped into — at the width, and returns the first row after it.
func (r *vtReflow) refitLine(i, keep int) int {
	if j := r.refitBlock(i, keep); j > i {
		return j
	}
	j := i + 1
	for j < keep && r.t.lines[j].cont {
		j++
	}
	if j == i+1 && (r.t.lineLen(i) <= r.w || r.ofPicture(i)) {
		r.copyRow(i)
	} else {
		r.recut(i, j)
	}
	return j
}

// ofPicture reports whether row i is of a picture or has a frame around it. Cut in two,
// its halves would stand between the other rows; as it is, the window hides its right end.
func (r *vtReflow) ofPicture(i int) bool {
	r.buf = r.t.appendCells(r.buf[:0], i)
	return ofPicture(r.buf) || framed(r.buf)
}

// ofPicture reports whether cells are a row of a picture, in cells of its own or drawn
// with half blocks.
func ofPicture(cells []cell) bool {
	half, other := 0, 0
	for _, c := range cells {
		switch {
		case strings.HasPrefix(c.ch, imageCell):
			return true
		case c.ch == "\u2580" || c.ch == "\u2584":
			half++
		case c.ch != " " && c.ch != "":
			other++
		}
	}
	return half > 4 && half > other || half > 0 && other == 0
}

// framed reports whether cells begin and end with a line of a frame, as the rows of a
// table and of the banner do.
func framed(cells []cell) bool {
	first := slices.IndexFunc(cells, func(c cell) bool { return c.ch != " " })
	if first < 0 {
		return false
	}
	last := len(cells) - 1
	for cells[last].ch == " " {
		last--
	}
	line := func(c cell) bool { r, _ := utf8.DecodeRuneInString(c.ch); return r >= 0x2500 && r <= 0x257f }
	return last > first && line(cells[first]) && line(cells[last])
}

// copyRow keeps row i as it is.
func (r *vtReflow) copyRow(i int) {
	t := r.t
	if i == r.mark {
		r.newMark = len(r.out)
	}
	if r.curIn && t.row == i {
		r.curRow = len(r.out)
		col := t.col
		if t.wrapNext {
			col++
		}
		r.cursorAt(col)
	}
	l := t.lines[i]
	l.cont, l.pad = false, 0
	r.out = append(r.out, l)
}

// recut cuts the logical line of rows [i, j) again at the width.
func (r *vtReflow) recut(i, j int) {
	first := r.t.lines[i]
	r.soft, r.hangs = first.soft, first.hang
	if r.soft {
		r.w = max(1, r.t.width-1) // the last column stays free, as in what kode wraps
		defer func() { r.w = r.t.width }()
	}
	curOff, markOff, art := r.gather(i, j)
	// Blanks at the end of the line would only wrap into empty rows.
	n := len(r.buf)
	for n > 0 && r.buf[n-1] == blankCell {
		n--
	}
	r.buf = r.buf[:n]
	r.cut(curOff, markOff, art)
}

// gather puts the cells of rows [i, j) in r.buf and reports where the cursor
// and the marked row sit in them, as cell offsets, and the banner row the
// logical line shows.
func (r *vtReflow) gather(i, j int) (curOff, markOff int, art uint8) {
	t := r.t
	r.buf = r.buf[:0]
	curOff, markOff = -1, -1
	for row := i; row < j; row++ {
		art = max(art, t.lines[row].art)
		if row == r.mark {
			markOff = len(r.buf)
		}
		if r.curIn && row == t.row {
			curOff = len(r.buf) + t.col
			if t.wrapNext {
				curOff++
			}
		}
		start, pad := len(r.buf), t.lines[row].pad
		r.buf = t.appendCells(r.buf, row)
		if pad = min(pad, len(r.buf)-start); row > i && pad > 0 {
			r.buf = slices.Delete(r.buf, start, start+pad)
			if r.curIn && row == t.row {
				curOff = max(start, curOff-pad)
			}
		}
	}
	return curOff, markOff, art
}

// maxHang bounds the blanks before the rows after the first of a line.
const maxHang = 40

// hang is what the rows after the first of a line begin with, so that they stand
// under its text: a blank for each cell before that, the mark of an answer, a list or
// a prompt included, and the bar of a quote again.
func (r *vtReflow) hang() []cell {
	n := 0
	if r.soft && r.hangs > 0 && r.hangs < len(r.buf) && r.hangs <= r.w/2 {
		return r.lead(r.hangs)
	}
	blanks := func() {
		for n < len(r.buf) && r.buf[n].ch == " " {
			n++
		}
	}
	blanks()
	mark := markerCells(r.buf[n:])
	if n < len(r.buf) && r.buf[n].ch == quoteBar {
		mark = 1
	}
	if mark > 0 && n+mark < len(r.buf) && r.buf[n+mark].ch == " " {
		n += mark
		blanks()
	}
	if n > min(maxHang, r.w/3) || n == len(r.buf) {
		return nil
	}
	return r.lead(n)
}

// lead is what stands for the first n cells of the line in its other rows.
func (r *vtReflow) lead(n int) []cell {
	blank := blankCell
	if len(r.buf) > 0 {
		blank.st.bg = r.buf[0].st.bg // a prompt is shaded as a whole
	}
	out := slices.Repeat([]cell{blank}, n)
	for i, c := range r.buf[:n] {
		if c.ch == quoteBar {
			out[i] = c
		}
	}
	return out
}

// breakAt is how many cells of a full row stay in it: up to its last blank, for the word
// after that goes to the next row, or all when the row is hardly more than that word. The
// first pad cells are not of the text.
func (r *vtReflow) breakAt(row []cell, pad int) int {
	least := max(1, r.w/2)
	if r.soft {
		least = pad + 1
	}
	for n := len(row); n > least; n-- {
		if row[n-1].ch == " " {
			return n
		}
	}
	return len(row)
}

// cut splits the gathered cells into rows of the width, between words where it can,
// noting where the cursor and the marked row land.
func (r *vtReflow) cut(curOff, markOff int, art uint8) {
	first, before := len(r.out), r.hang()
	hang := len(before)
	var row []cell
	pad, cur, mark := 0, -1, -1 // of the row; the cursor and the mark by their columns in it
	end := func(keep, next int) {
		if cur >= 0 && cur < keep {
			r.curRow, r.curCol, r.curWrap, cur = len(r.out), cur, false, -1
		}
		if mark >= 0 && mark < keep {
			r.newMark, mark = len(r.out), -1
		}
		rest := slices.Clone(row[min(keep, len(row)):])
		r.out = append(r.out, vtLine{cells: row[:min(keep, len(row)):min(keep, len(row))], cont: len(r.out) > first, pad: pad, art: art, soft: r.soft, hang: r.hangs})
		if cur >= 0 {
			cur += next - keep
		}
		if mark >= 0 {
			mark += next - keep
		}
		row, pad = append(slices.Clone(before[:next]), rest...), next
	}
	for k, c := range r.buf {
		if c.w != 0 && len(row)+int(c.w) > r.w && len(row) > pad {
			if c.ch == " " {
				end(len(row), max(0, hang-1)) // the blank is one of those before the next word
			} else {
				end(r.breakAt(row, pad), hang)
			}
		}
		if k == curOff {
			cur = len(row)
		}
		if k == markOff {
			mark = len(row)
		}
		if c.w == 0 {
			// The right half of a wide grapheme goes with its left.
			continue
		}
		row = append(row, c)
		if c.w == 2 {
			row = append(row, cell{st: c.st, link: c.link})
		}
	}
	col := len(row)
	end(len(row)+1, 0)
	r.placeLineEnd(col, curOff, markOff)
}

// placeLineEnd puts the cursor and the marked row that sat past the cells of
// the line on its last row, col being the column that row ends at.
func (r *vtReflow) placeLineEnd(col, curOff, markOff int) {
	if markOff >= len(r.buf) {
		r.newMark = len(r.out) - 1
	}
	if curOff >= len(r.buf) {
		r.curRow = len(r.out) - 1
		r.cursorAt(col + curOff - len(r.buf))
	}
}

// cursorAt puts the cursor at column col, wrapped when it is past the last one.
func (r *vtReflow) cursorAt(col int) {
	r.curCol, r.curWrap = col, false
	if r.curCol >= r.t.width {
		r.curCol, r.curWrap = r.t.width-1, true
	}
}
