package ui

import (
	"bytes"
	"encoding/binary"
	"strconv"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// vt is a small virtual terminal for the fullscreen renderer. It reads kode's
// own output stream (the bytes inline mode sends to the terminal) and keeps
// the result as styled lines with no fixed height: the lines that scroll off
// a real screen stay, up to maxLines, so the compositor can show any part of
// them. It understands what kode writes: CR, LF (as CR LF, like a terminal
// with ONLCR), BS, TAB, CSI A B C D G H f J K m, OSC 8 hyperlinks, autowrap
// and wide graphemes. The terminal modes kode sets (bracketed paste, keyboard
// reporting) are handed to passthrough; every other sequence is dropped.
//
// A row the cursor can no longer reach is frozen into a compact string (see
// freezeCells), which takes about a byte per ASCII column instead of a cell's
// 32. A row that autowrapped into the next one is marked, so a change of width
// can cut the logical line again (reflow).
type vt struct {
	lines    []vtLine
	row, col int
	width    int
	height   int
	// wrapNext is the pending wrap after a cell was written in the last
	// column: the next printed cell starts a new row.
	wrapNext bool
	st       cellStyle
	link     uint16
	links    []string // links[0] is "no link"
	linkIdx  map[string]uint16
	hidden   bool // cursor hidden (CSI ?25l)
	maxLines int
	// dropped counts the lines removed from the top to keep maxLines;
	// prunedAt is its value when the link table was last pruned.
	dropped  int
	prunedAt int
	// upLimit is the highest row a cursor-up or cursor-position may reach.
	upLimit int
	// frozenTo is a row before which every row has been considered for
	// freezing; a thawed row moves it back.
	frozenTo int

	state       vtState
	seq         []byte // parameters of the sequence being read
	text        []byte // printable bytes not yet placed
	passthrough func(seq []byte)

	scratch []cell // a thawed row being rendered
	enc     []byte // a row being frozen
}

// vtLine is one row: its cells, or its frozen form when it is out of the
// cursor's reach.
type vtLine struct {
	cells  []cell
	frozen string // freezeCells' encoding; "" when cells holds the row
	n      int32  // cells in frozen
	// cont marks a row that the row above autowrapped into.
	cont bool
	// art is 1 + the row of the welcome banner's mascot this row shows, 0
	// for every other row. Writing over the row or erasing it clears it.
	art uint8
}

type vtState uint8

const (
	vtGround vtState = iota
	vtEsc
	vtCSI
	vtOSC
	vtOSCEsc
	vtString // DCS, APC, PM, SOS: ignored up to ST
	vtStringEsc
)

const (
	maxVTSeqBytes = 8 << 10
	maxVTLinks    = 1<<16 - 1
	// maxCellBytes bounds one grapheme cell; maxMarkBytes stops combining
	// marks arriving on their own from growing a cell past it.
	maxCellBytes = 64
	maxMarkBytes = 32
)

// cell is one column of a line. A wide grapheme takes its cell (w 2) and a
// continuation cell (w 0) after it.
type cell struct {
	ch   string
	st   cellStyle
	link uint16
	w    uint8
}

// cellStyle is an SGR state. A color is 0 for the default, colorIndexed|n
// for palette color n, or colorRGB|0xRRGGBB.
type cellStyle struct {
	fg, bg uint32
	attrs  uint8
}

const (
	colorIndexed uint32 = 1 << 24
	colorRGB     uint32 = 2 << 24
)

const (
	attrBold uint8 = 1 << iota
	attrDim
	attrItalic
	attrUnderline
	attrInverse
	attrStrike
)

var blankCell = cell{ch: " ", w: 1}

func newVT(width, height, maxLines int) *vt {
	return &vt{
		lines:    []vtLine{{}},
		width:    max(1, width),
		height:   max(1, height),
		maxLines: max(1, maxLines),
		links:    []string{""},
		linkIdx:  map[string]uint16{},
	}
}

// reset empties the vt for a new frame, keeping its size and buffers.
func (t *vt) reset() {
	clear(t.lines)
	t.lines = t.lines[:1]
	t.row, t.col, t.wrapNext, t.st, t.link, t.hidden = 0, 0, false, cellStyle{}, 0, false
	t.links = t.links[:1]
	clear(t.linkIdx)
	t.upLimit, t.frozenTo, t.state = 0, 0, vtGround
	t.seq, t.text = t.seq[:0], t.text[:0]
}

// screenTop is the first row of the bottom height rows, where CSI H goes.
func (t *vt) screenTop() int { return max(0, len(t.lines)-t.height) }

func (t *vt) write(p []byte) {
	for i := 0; i < len(p); i++ {
		b := p[i]
		switch t.state {
		case vtGround:
			switch {
			case b == 0x1b:
				t.flushText(false)
				t.state = vtEsc
			case b < 0x20 || b == 0x7f:
				t.flushText(false)
				t.control(b)
			default:
				t.text = append(t.text, b)
			}
		case vtEsc:
			t.seq = t.seq[:0]
			switch b {
			case '[':
				t.state = vtCSI
			case ']':
				t.state = vtOSC
			case 'P', '_', '^', 'X':
				t.state = vtString
			case 0x1b:
			default:
				t.state = vtGround
			}
		case vtCSI:
			switch {
			case b == 0x1b:
				// ESC aborts the sequence and starts another, as in a terminal.
				t.state = vtEsc
			case b == 0x18 || b == 0x1a: // CAN, SUB
				t.state = vtGround
			case b < 0x20 || b == 0x7f:
				t.control(b)
			case b >= 0x40 && b <= 0x7e:
				t.csi(b)
				t.state = vtGround
			case len(t.seq) < maxVTSeqBytes:
				t.seq = append(t.seq, b)
			}
		case vtOSC:
			switch b {
			case 0x07:
				t.osc()
				t.state = vtGround
			case 0x1b:
				t.state = vtOSCEsc
			case 0x18, 0x1a:
				t.state = vtGround
			default:
				if len(t.seq) < maxVTSeqBytes {
					t.seq = append(t.seq, b)
				}
			}
		case vtOSCEsc:
			t.osc()
			t.state = vtGround
			if b != '\\' {
				t.state = vtEsc
				i-- // the ESC started a new sequence
			}
		case vtString:
			switch b {
			case 0x1b:
				t.state = vtStringEsc
			case 0x18, 0x1a:
				t.state = vtGround
			}
		case vtStringEsc:
			t.state = vtString
			if b == '\\' {
				t.state = vtGround
			}
		}
	}
	t.flushText(true)
}

// flushText places the printable bytes read so far. At the end of a write an
// incomplete UTF-8 sequence waits for the next one.
func (t *vt) flushText(endOfWrite bool) {
	if len(t.text) == 0 {
		return
	}
	s := t.text
	var keep []byte
	if endOfWrite {
		cut := len(s)
		for j := len(s) - 1; j >= 0 && j >= len(s)-utf8.UTFMax; j-- {
			if utf8.RuneStart(s[j]) {
				if !utf8.FullRune(s[j:]) {
					cut = j
				}
				break
			}
		}
		keep = s[cut:]
		s = s[:cut]
	}
	str := string(s)
	state := -1
	for str != "" {
		var cl string
		var w int
		cl, str, w, state = uniseg.FirstGraphemeClusterInString(str, state)
		switch {
		case len(cl) == 1:
			// One byte: ASCII, or a stray byte of invalid UTF-8.
			if cl[0] >= 0x80 {
				cl, w = "�", 1
			}
		case cl == "�" || hasC1(cl):
			// A C1 control stored in a cell would act as one when drawn.
			cl, w = "�", 1
		case len(cl) > maxCellBytes:
			cl = cutRunes(cl, maxCellBytes)
		}
		t.print(cl, w)
	}
	t.text = append(t.text[:0], keep...)
}

// hasC1 reports whether s holds a C1 control (U+0080 to U+009F).
func hasC1(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == 0xc2 && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			return true
		}
	}
	return false
}

// cutRunes returns the longest prefix of s of at most n bytes that ends on a
// rune boundary.
func cutRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (t *vt) control(b byte) {
	switch b {
	case '\n', 0x0b, 0x0c:
		t.wrapNext = false
		t.row++
		t.col = 0
		t.ensureRow()
	case '\r':
		t.wrapNext = false
		t.col = 0
	case 0x08:
		t.wrapNext = false
		t.col = max(0, t.col-1)
	case '\t':
		t.col = min(t.width-1, (t.col/8+1)*8)
	}
}

// cur returns the cursor row's cells, thawing the row when it was frozen.
func (t *vt) cur() []cell {
	l := &t.lines[t.row]
	if l.frozen != "" {
		l.cells = thawCells(make([]cell, 0, l.n), l.frozen)
		l.frozen, l.n = "", 0
		t.frozenTo = min(t.frozenTo, t.row)
	}
	return l.cells
}

// print writes one grapheme cluster w columns wide at the cursor.
func (t *vt) print(cl string, w int) {
	if w <= 0 {
		// A combining mark that arrived on its own joins the cell before.
		line := t.cur()
		c := t.col - 1
		if t.wrapNext {
			c = t.col
		}
		for c > 0 && c < len(line) && line[c].w == 0 {
			c--
		}
		if c >= 0 && c < len(line) && len(line[c].ch)+len(cl) <= maxMarkBytes {
			line[c].ch += cl
		}
		return
	}
	w = min(w, 2)
	if t.wrapNext || t.col+w > t.width {
		t.wrapNext = false
		t.row++
		t.col = 0
		t.ensureRow()
		t.lines[t.row].cont = true
	}
	nc := cell{ch: cl, st: t.st, link: t.link, w: uint8(w)}
	t.put(t.col, nc)
	if w == 2 && t.col+1 < t.width {
		t.put(t.col+1, cell{st: t.st, link: t.link})
	}
	t.col += w
	if t.col >= t.width {
		t.col = t.width - 1
		t.wrapNext = true
	}
}

// put stores c in column col of the cursor row, blanking the other half of a
// wide grapheme it overwrites.
func (t *vt) put(col int, c cell) {
	line := t.cur()
	for len(line) <= col {
		line = append(line, blankCell)
	}
	if old := line[col]; old.w == 0 && col > 0 && line[col-1].w == 2 && c.w != 0 {
		line[col-1] = blankCell
	} else if old.w == 2 && col+1 < len(line) && c.w != 2 {
		line[col+1] = blankCell
	}
	line[col] = c
	t.lines[t.row].cells = line
	t.lines[t.row].art = 0
}

// ensureRow adds lines up to the cursor row and drops the oldest past maxLines.
func (t *vt) ensureRow() {
	for len(t.lines) <= t.row {
		t.lines = append(t.lines, vtLine{})
	}
	if over := len(t.lines) - t.maxLines; over > 0 {
		t.dropTop(over)
	}
}

// dropTop removes the first n lines. Once maxLines lines have gone since the
// last time, the link table loses the targets only they used.
func (t *vt) dropTop(n int) {
	clear(t.lines[:n])
	t.lines = t.lines[n:]
	t.row = max(0, t.row-n)
	t.upLimit = max(0, t.upLimit-n)
	t.frozenTo = max(0, t.frozenTo-n)
	t.dropped += n
	if t.dropped-t.prunedAt >= t.maxLines && len(t.links) > 1 {
		t.pruneLinks()
	}
}

func (t *vt) csi(final byte) {
	params := t.seq
	if len(params) > 0 && params[0] >= '<' && params[0] <= '?' {
		// Private modes: the cursor's visibility is kept, the modes kode
		// sets go on to the terminal, everything else is dropped.
		switch string(params) + string(final) {
		case "?25h", "?25l":
			t.hidden = final == 'l'
		case "?2004h", "?2004l", ">1u", "<u", ">4;1m", ">4m":
			if t.passthrough != nil {
				seq := append([]byte("\x1b["), params...)
				t.passthrough(append(seq, final))
			}
		}
		return
	}
	n := func(i, def int) int {
		v := csiParam(params, i)
		if v <= 0 {
			return def
		}
		return v
	}
	switch final {
	case 'A':
		t.wrapNext = false
		t.row = max(min(t.row, max(t.upLimit, 0)), t.row-n(0, 1))
	case 'B':
		t.wrapNext = false
		t.row = min(t.row+n(0, 1), len(t.lines)+t.height)
		t.ensureRow()
	case 'C':
		t.wrapNext = false
		t.col = min(t.width-1, t.col+n(0, 1))
	case 'D':
		t.wrapNext = false
		t.col = max(0, t.col-n(0, 1))
	case 'G':
		t.wrapNext = false
		t.col = min(t.width-1, n(0, 1)-1)
	case 'H', 'f':
		t.wrapNext = false
		t.row = max(t.upLimit, t.screenTop()+min(n(0, 1), t.height)-1)
		t.col = min(t.width-1, n(1, 1)-1)
		t.ensureRow()
	case 'J':
		t.erase(csiParam(params, 0), true)
	case 'K':
		t.erase(csiParam(params, 0), false)
	case 'm':
		t.sgr(params)
	}
}

// erase runs ED (screen) or EL (line) with mode 0 (to the end), 1 (to the
// cursor) or 2 (all). ED 2 clears the bottom height rows, as a terminal
// clears its screen. A row erased from its first column no longer continues
// the row above.
func (t *vt) erase(mode int, screen bool) {
	line := t.cur()
	switch mode {
	case 0:
		if t.col < len(line) {
			if t.col > 0 && line[t.col].w == 0 {
				line[t.col-1] = blankCell
			}
			t.lines[t.row].cells = line[:t.col]
		}
		if t.col == 0 {
			t.lines[t.row].cont, t.lines[t.row].art = false, 0
		}
		if screen {
			clear(t.lines[t.row+1:])
			t.lines = t.lines[:t.row+1]
		}
	case 1:
		for c := 0; c <= t.col && c < len(line); c++ {
			line[c] = blankCell
		}
		if screen {
			for r := max(t.upLimit, t.screenTop()); r < t.row; r++ {
				t.lines[r] = vtLine{}
			}
		}
	case 2:
		if !screen {
			t.lines[t.row] = vtLine{}
			return
		}
		top := max(t.upLimit, t.screenTop())
		clear(t.lines[top:])
		t.lines = t.lines[:top]
		if len(t.lines) == 0 {
			t.lines = append(t.lines, vtLine{})
		}
		t.row = min(t.row, len(t.lines)-1)
		t.ensureRow()
	}
}

func (t *vt) osc() {
	// OSC 8 ; params ; URI
	rest, ok := bytes.CutPrefix(t.seq, []byte("8;"))
	if !ok {
		return
	}
	_, uri, ok := bytes.Cut(rest, []byte(";"))
	if !ok || len(uri) == 0 {
		t.link = 0
		return
	}
	if idx, found := t.linkIdx[string(uri)]; found {
		t.link = idx
		return
	}
	if len(t.links) >= maxVTLinks {
		// ponytail: past 65535 distinct targets still on screen new links
		// show as text; pruning on dropped lines keeps the table this small.
		t.link = 0
		return
	}
	t.links = append(t.links, string(uri))
	t.link = uint16(len(t.links) - 1)
	t.linkIdx[string(uri)] = t.link
}

func (t *vt) sgr(params []byte) {
	ps := csiParams(params)
	if len(ps) == 0 {
		ps = []int{0}
	}
	for i := 0; i < len(ps); i++ {
		switch p := ps[i]; {
		case p == 0:
			t.st = cellStyle{}
		case p == 1:
			t.st.attrs |= attrBold
		case p == 2:
			t.st.attrs |= attrDim
		case p == 3:
			t.st.attrs |= attrItalic
		case p == 4:
			t.st.attrs |= attrUnderline
		case p == 7:
			t.st.attrs |= attrInverse
		case p == 9:
			t.st.attrs |= attrStrike
		case p == 21 || p == 22:
			t.st.attrs &^= attrBold | attrDim
		case p == 23:
			t.st.attrs &^= attrItalic
		case p == 24:
			t.st.attrs &^= attrUnderline
		case p == 27:
			t.st.attrs &^= attrInverse
		case p == 29:
			t.st.attrs &^= attrStrike
		case p >= 30 && p <= 37:
			t.st.fg = colorIndexed | uint32(p-30)
		case p >= 90 && p <= 97:
			t.st.fg = colorIndexed | uint32(p-90+8)
		case p == 39:
			t.st.fg = 0
		case p >= 40 && p <= 47:
			t.st.bg = colorIndexed | uint32(p-40)
		case p >= 100 && p <= 107:
			t.st.bg = colorIndexed | uint32(p-100+8)
		case p == 49:
			t.st.bg = 0
		case p == 38 || p == 48:
			var c uint32
			switch {
			case i+2 < len(ps) && ps[i+1] == 5:
				c = colorIndexed | uint32(ps[i+2]&0xff)
				i += 2
			case i+4 < len(ps) && ps[i+1] == 2:
				c = colorRGB | uint32(ps[i+2]&0xff)<<16 | uint32(ps[i+3]&0xff)<<8 | uint32(ps[i+4]&0xff)
				i += 4
			default:
				i = len(ps)
				continue
			}
			if p == 38 {
				t.st.fg = c
			} else {
				t.st.bg = c
			}
		}
	}
}

// csiParams splits "1;2;;3" into numbers; an empty field is 0.
func csiParams(p []byte) []int {
	if len(p) == 0 {
		return nil
	}
	var out []int
	for f := range bytes.SplitSeq(p, []byte(";")) {
		out = append(out, atoiPrefix(string(f)))
	}
	return out
}

func csiParam(p []byte, i int) int {
	for f := range bytes.SplitSeq(p, []byte(";")) {
		if i == 0 {
			return atoiPrefix(string(f))
		}
		i--
	}
	return 0
}

// The frozen form of a row is a byte string: a printable ASCII byte is a
// one-column cell, and three tags stand for everything else.
const (
	fzStyle = 0x01 // then fg, bg (4 bytes each), attrs, link (2): the cells after it
	fzWide  = 0x02 // then width, length and the grapheme's bytes
	fzCont  = 0x03 // the right half of a wide grapheme
)

// asciiCells holds the printable ASCII bytes, so a thawed cell can take its
// one-byte string without an allocation.
const asciiCells = " !\"#$%&'()*+,-./0123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz{|}~"

// freezeCells appends the frozen form of cells to b.
func freezeCells(b []byte, cells []cell) []byte {
	var st cellStyle
	var link uint16
	for _, c := range cells {
		if c.st != st || c.link != link {
			st, link = c.st, c.link
			b = append(b, fzStyle)
			b = binary.LittleEndian.AppendUint32(b, st.fg)
			b = binary.LittleEndian.AppendUint32(b, st.bg)
			b = append(b, st.attrs)
			b = binary.LittleEndian.AppendUint16(b, link)
		}
		switch {
		case c.w == 0:
			b = append(b, fzCont)
		case c.w == 1 && len(c.ch) == 1 && c.ch[0] >= 0x20 && c.ch[0] < 0x7f:
			b = append(b, c.ch[0])
		default:
			ch := cutRunes(c.ch, 255)
			b = append(b, fzWide, c.w, byte(len(ch)))
			b = append(b, ch...)
		}
	}
	return b
}

// thawCells appends the cells of a frozen row to dst. Their strings share
// the frozen string's memory.
func thawCells(dst []cell, s string) []cell {
	var st cellStyle
	var link uint16
	for i := 0; i < len(s); {
		switch b := s[i]; b {
		case fzStyle:
			st.fg, st.bg = le32(s[i+1:]), le32(s[i+5:])
			st.attrs = s[i+9]
			link = uint16(s[i+10]) | uint16(s[i+11])<<8
			i += 12
		case fzCont:
			dst = append(dst, cell{st: st, link: link})
			i++
		case fzWide:
			n := int(s[i+2])
			dst = append(dst, cell{ch: s[i+3 : i+3+n], st: st, link: link, w: s[i+1]})
			i += 3 + n
		default:
			dst = append(dst, cell{ch: asciiCells[b-0x20 : b-0x1f], st: st, link: link, w: 1})
			i++
		}
	}
	return dst
}

func le32(s string) uint32 {
	return uint32(s[0]) | uint32(s[1])<<8 | uint32(s[2])<<16 | uint32(s[3])<<24
}

// freeze turns the rows before upTo, except the cursor's, into their frozen
// form and drops their cells.
func (t *vt) freeze(upTo int) {
	upTo = min(upTo, len(t.lines), max(t.row, 0))
	for r := t.frozenTo; r < upTo; r++ {
		l := &t.lines[r]
		if len(l.cells) == 0 {
			l.cells = nil
			continue
		}
		t.enc = freezeCells(t.enc[:0], l.cells)
		l.frozen, l.n, l.cells = string(t.enc), int32(len(l.cells)), nil
	}
	t.frozenTo = max(t.frozenTo, upTo)
}

// lineLen is how many cells row r holds.
func (t *vt) lineLen(r int) int {
	if l := t.lines[r]; l.frozen != "" {
		return int(l.n)
	}
	return len(t.lines[r].cells)
}

// appendCells appends row r's cells to dst.
func (t *vt) appendCells(dst []cell, r int) []cell {
	if l := t.lines[r]; l.frozen != "" {
		return thawCells(dst, l.frozen)
	}
	return append(dst, t.lines[r].cells...)
}

// reflow cuts the logical lines in rows [0, keep) again at the current
// width: a row and the rows it autowrapped into become one line, which wraps
// anew. Rows from keep on (the live region, which its owner redraws) stay as
// they are. A cursor in the reflowed rows stays on its text; the returned
// row is where row mark went.
func (t *vt) reflow(keep, mark int) int {
	w := t.width
	keep = min(keep, len(t.lines))
	if keep < len(t.lines) {
		// The live region starts a line of its own.
		t.lines[keep].cont = false
	}
	curIn := t.row < keep
	newRow, newCol, newWrap := t.row, t.col, t.wrapNext
	newMark := mark
	out := make([]vtLine, 0, len(t.lines)+len(t.lines)/4)
	var buf []cell
	for i := 0; i < keep; {
		j := i + 1
		for j < keep && t.lines[j].cont {
			j++
		}
		if j == i+1 && t.lineLen(i) <= w {
			if i == mark {
				newMark = len(out)
			}
			if curIn && t.row == i {
				newRow, newCol, newWrap = len(out), t.col, false
				if t.wrapNext {
					newCol++
				}
				if newCol >= w {
					newCol, newWrap = w-1, true
				}
			}
			l := t.lines[i]
			l.cont = false
			out = append(out, l)
			i = j
			continue
		}
		buf = buf[:0]
		curOff, markOff := -1, -1
		var art uint8
		for r := i; r < j; r++ {
			art = max(art, t.lines[r].art)
			if r == mark {
				markOff = len(buf)
			}
			if curIn && r == t.row {
				curOff = len(buf) + t.col
				if t.wrapNext {
					curOff++
				}
			}
			buf = t.appendCells(buf, r)
		}
		// Blanks at the end of the line would only wrap into empty rows.
		n := len(buf)
		for n > 0 && buf[n-1] == blankCell {
			n--
		}
		buf = buf[:n]
		first := len(out)
		var row []cell
		col := 0
		for k, c := range buf {
			if c.w != 0 && col+int(c.w) > w && col > 0 {
				out = append(out, vtLine{cells: row, cont: len(out) > first, art: art})
				row, col = nil, 0
			}
			if k == curOff {
				newRow, newCol, newWrap = len(out), col, false
			}
			if k == markOff {
				newMark = len(out)
			}
			if c.w == 0 {
				// The right half of a wide grapheme goes with its left.
				continue
			}
			row = append(row, c)
			if c.w == 2 {
				row = append(row, cell{st: c.st, link: c.link})
			}
			col += int(c.w)
		}
		out = append(out, vtLine{cells: row, cont: len(out) > first, art: art})
		if markOff >= len(buf) {
			newMark = len(out) - 1
		}
		if curOff >= len(buf) {
			newRow = len(out) - 1
			newCol, newWrap = col+curOff-len(buf), false
			if newCol >= w {
				newCol, newWrap = w-1, true
			}
		}
		i = j
	}
	shift := len(out) - keep
	if !curIn {
		newRow = t.row + shift
	}
	if mark >= keep {
		newMark = mark + shift
	}
	t.upLimit = max(0, t.upLimit+shift)
	out = append(out, t.lines[keep:]...)
	t.lines = out
	t.row, t.col, t.wrapNext = newRow, newCol, newWrap
	t.frozenTo = 0
	if over := len(t.lines) - t.maxLines; over > 0 {
		t.dropTop(over)
		newMark -= over
	}
	return max(0, newMark)
}

// pruneLinks drops the link targets no row uses any more.
func (t *vt) pruneLinks() {
	t.prunedAt = t.dropped
	used := make([]bool, len(t.links))
	used[0], used[t.link] = true, true
	for r := range t.lines {
		t.scratch = t.appendCells(t.scratch[:0], r)
		for _, c := range t.scratch {
			used[c.link] = true
		}
	}
	remap := make([]uint16, len(t.links))
	links := t.links[:0:0]
	for id, ok := range used {
		if ok {
			remap[id] = uint16(len(links))
			links = append(links, t.links[id])
		}
	}
	if len(links) == len(t.links) {
		return
	}
	for r := range t.lines {
		l := &t.lines[r]
		cells := l.cells
		if l.frozen != "" {
			cells = thawCells(t.scratch[:0], l.frozen)
			t.scratch = cells
		}
		changed := false
		for k := range cells {
			if cells[k].link != 0 {
				cells[k].link = remap[cells[k].link]
				changed = true
			}
		}
		if changed && l.frozen != "" {
			t.enc = freezeCells(t.enc[:0], cells)
			l.frozen = string(t.enc)
		}
	}
	t.link = remap[t.link]
	t.links = links
	clear(t.linkIdx)
	for id, uri := range links[1:] {
		t.linkIdx[uri] = uint16(id + 1)
	}
}

// appendSGR writes the escape that sets st from a reset state.
func appendSGR(b *bytes.Buffer, st cellStyle) {
	b.WriteString("\x1b[0")
	for _, a := range []struct {
		bit  uint8
		code string
	}{{attrBold, ";1"}, {attrDim, ";2"}, {attrItalic, ";3"}, {attrUnderline, ";4"}, {attrInverse, ";7"}, {attrStrike, ";9"}} {
		if st.attrs&a.bit != 0 {
			b.WriteString(a.code)
		}
	}
	appendColor(b, st.fg, 30)
	appendColor(b, st.bg, 40)
	b.WriteByte('m')
}

func appendColor(b *bytes.Buffer, c uint32, base int) {
	switch {
	case c == 0:
	case c&colorRGB != 0:
		b.WriteString(";" + strconv.Itoa(base+8) + ";2;" + strconv.Itoa(int(c>>16&0xff)) + ";" +
			strconv.Itoa(int(c>>8&0xff)) + ";" + strconv.Itoa(int(c&0xff)))
	default:
		n := int(c & 0xff)
		switch {
		case n < 8:
			b.WriteString(";" + strconv.Itoa(base+n))
		case n < 16:
			b.WriteString(";" + strconv.Itoa(base+60+n-8))
		default:
			b.WriteString(";" + strconv.Itoa(base+8) + ";5;" + strconv.Itoa(n))
		}
	}
}

// renderRow appends row r's first cols columns, like renderLine, and returns
// how many columns it drew.
func (t *vt) renderRow(b *bytes.Buffer, r, cols int) int {
	line := t.lines[r].cells
	if f := t.lines[r].frozen; f != "" {
		t.scratch = thawCells(t.scratch[:0], f)
		line = t.scratch
	}
	t.renderLine(b, line, cols)
	return min(len(line), cols)
}

// renderLine appends line's first cols columns with their styles and links,
// ending with styles and links reset. A wide grapheme cut by the edge shows
// as a space.
func (t *vt) renderLine(b *bytes.Buffer, line []cell, cols int) {
	var st cellStyle
	var link uint16
	for c := 0; c < len(line) && c < cols; c++ {
		cl := line[c]
		if cl.w == 0 {
			continue
		}
		if cl.st != st {
			appendSGR(b, cl.st)
			st = cl.st
		}
		if cl.link != link {
			b.WriteString(osc8Open(t.links[cl.link]))
			link = cl.link
		}
		if cl.w == 2 && c+1 >= cols {
			b.WriteByte(' ')
			continue
		}
		b.WriteString(cl.ch)
	}
	if link != 0 {
		b.WriteString(osc8Close)
	}
	if st != (cellStyle{}) {
		b.WriteString(sgrReset)
	}
}
