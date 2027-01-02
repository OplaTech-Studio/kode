package ui

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// The conversation is laid out for the width that the terminal has when it is printed.
// So that a Screen can lay it out for another one, the stream tells its vt what
// the rows alone do not: which of them only go on with the line above, and which
// belong to a block, such as a table, that has to be drawn anew. It does so with
// an OSC of its own, which a Screen never passes on:
//
//	l;n  the row begins a line that kode wraps, short of the last column; its other
//	     rows stand n columns to the right of this place
//	w    the row goes on with the line above behind a blank, which was left out there
//	c    the row goes on in the middle of a word
//	b;n  the row belongs to block n
//	a;n  the row shows row n of the welcome banner's mascot, counted from 1
const ownOSC = "7717;"

const (
	quoteBar = "│"
	markOpen = "\x1b]" + ownOSC
	markEnd  = "\x1b\\"
	lineMark = markOpen + "l" + markEnd
	wrapMark = markOpen + "w" + markEnd
	cutMark  = markOpen + "c" + markEnd
)

// layBlock draws a block for a terminal of cols columns and rows rows, line breaks
// included.
type layBlock func(cols, rows int) string

// own reads one of the marks above for the cursor's row.
func (t *vt) own(params []byte) {
	kind, arg, _ := bytes.Cut(params, []byte(";"))
	n, _ := strconv.Atoi(string(arg))
	l := &t.lines[t.row]
	switch string(kind) {
	case "l":
		l.soft, l.hang = true, max(0, t.col+n)
	case "w", "c":
		if t.row > 0 {
			l.cont, l.pad, l.soft, l.hang = true, t.col, true, t.col
			if up := &t.lines[t.row-1]; !up.soft {
				up.soft, up.hang = true, t.col
			}
			t.joinTo(t.row-1, string(kind) == "w")
		}
	case "b":
		l.block = uint32(n)
	case "a":
		l.art = uint8(n)
	}
}

// joinTo has row r end the way the line that goes on in the next row does: with a blank,
// or without one.
func (t *vt) joinTo(r int, blank bool) {
	cells := t.thaw(r)
	n := len(cells)
	if n > 0 && cells[n-1].ch == " " {
		if !blank {
			t.lines[r].cells = cells[:n-1]
		}
		return
	}
	if blank {
		t.lines[r].cells = append(cells, blankCell)
	}
}

// refitBlock draws the block that begins in row i anew and returns the first row after
// it, or i when there is no such block to draw.
func (r *vtReflow) refitBlock(i, keep int) int {
	t := r.t
	id := t.lines[i].block
	lay := t.blocks[id]
	if id == 0 || lay == nil {
		return i
	}
	j := i + 1
	for j < keep && t.lines[j].block == id {
		j++
	}
	if r.curIn && t.row >= i && t.row < j {
		return i // it is not printed to its end
	}
	sub := newVT(t.width, t.height, t.maxLines)
	sub.links, sub.linkIdx = t.links, t.linkIdx
	sub.write([]byte(lay(t.width, t.height)))
	t.links = sub.links
	rows := sub.lines
	if sub.col == 0 && len(rows) > 0 {
		rows = rows[:len(rows)-1] // where the next block would begin
	}
	if len(rows) == 0 {
		return i
	}
	if r.mark >= i && r.mark < j {
		r.newMark = len(r.out) + (r.mark-i)*len(rows)/(j-i)
	}
	for k := range rows {
		rows[k].block = id
	}
	r.out = append(r.out, rows...)
	return j
}

// screenOf is the Screen behind w while it keeps the conversation, or nil.
func screenOf(w io.Writer) *Screen {
	if s, ok := w.(*Screen); ok && s.onFlag.Load() {
		return s
	}
	return nil
}

// screen is where the renderer's output is kept to be laid out again, or nil.
func (r *Renderer) screen() *Screen { return screenOf(r.rows.w) }

// tagBlock marks the rows of a block that lay drew, so that s draws it anew for another
// size.
func (s *Screen) tagBlock(text string, lay layBlock) string {
	mark := markOpen + "b;" + strconv.Itoa(int(s.keepBlock(lay))) + markEnd
	var b strings.Builder
	for row := range strings.Lines(text) {
		b.WriteString(mark + row)
	}
	return b.String()
}

// emitBlock prints what draw prints with a stream as wide as the terminal. A Screen that
// keeps it has it drawn again for another width. draw takes nothing from the stream
// but its styles and the place of its code.
func (m *markdownStream) emitBlock(draw func(*markdownStream) error) error {
	s := m.keeper()
	if s == nil {
		return draw(m)
	}
	started, lang, indent, quoteDepth := m.started, m.codeLang, m.codeIndent, m.quoteDepth
	lay := func(cols int) (text string, d *markdownStream, err error) {
		var b strings.Builder
		noImages := 0
		d = newMarkdownStream(&b, m.styles, func() int { return cols }, m.links, &noImages)
		d.started, d.codeLang, d.codeIndent, d.quoteDepth = started, lang, indent, quoteDepth
		err = draw(d)
		return b.String(), d, err
	}
	text, d, err := lay(m.termWidth() + 1)
	if err != nil || text == "" {
		return err
	}
	m.started, m.wroteAnything = true, true
	m.pendingImgs = append(m.pendingImgs, d.pendingImgs...)
	_, err = io.WriteString(m.out, s.tagBlock(text, func(cols, _ int) string {
		again, _, _ := lay(cols)
		return again
	}))
	return err
}

// keepIn has s keep what m prints.
func (m *markdownStream) keepIn(s *Screen) { m.scr, m.scrOut = s, m.out }

// keeper is the Screen that keeps what m prints now, or nil: a copy of a stream that
// prints elsewhere has none.
func (m *markdownStream) keeper() *Screen {
	if m.scr == nil || m.out != m.scrOut || !m.scr.onFlag.Load() {
		return nil
	}
	return m.scr
}

// emitPlot is emitBlock for what may be a picture, which the terminal has at one size.
func (m *markdownStream) emitPlot(draw func(*markdownStream) error) error {
	if m.links.imagesOn() {
		return draw(m)
	}
	return m.emitBlock(draw)
}

// goesOn is the mark of a row that goes on with the one above, cut within a word or not.
func goesOn(cut bool) string {
	if cut {
		return cutMark
	}
	return wrapMark
}

// keptMark is mark where a Screen keeps the rows, or nothing.
func (m *markdownStream) keptMark(mark string) string {
	if m.keeper() == nil {
		return ""
	}
	return mark
}

// block prints what lay draws for the terminal, and has a Screen that keeps it draw it
// again for another size.
func (r *Renderer) block(lay layBlock) { _, _ = io.WriteString(r.out, r.blockText(lay)) }

// blockText is what block prints.
func (r *Renderer) blockText(lay layBlock) string {
	s := r.screen()
	if s == nil {
		return lay(r.cols(), 0)
	}
	cols, rows := s.size()
	return s.tagBlock(lay(cols, rows), lay)
}

// at is r for a terminal of cols columns. A block is drawn with it while its Screen holds
// its lock, so that nothing it draws with may ask the Screen.
func (r *Renderer) at(cols int) *Renderer {
	other := *r
	other.widthFn = func() int { return cols }
	return &other
}

// keepBlock numbers a block that the conversation is about to show.
func (s *Screen) keepBlock(lay layBlock) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastBlock++
	if s.blocks != nil { // else fullscreen was left meanwhile
		s.blocks[s.lastBlock] = lay
	}
	return s.lastBlock
}

// dropBlocks forgets the blocks before the first that a row still shows.
func (t *vt) dropBlocks() {
	first := uint32(0)
	for i := range t.lines {
		if first = t.lines[i].block; first != 0 {
			break
		}
	}
	for id := range t.blocks {
		if id < first {
			delete(t.blocks, id)
		}
	}
}

// relay lays the conversation out again at the width it has: what was printed while the
// window changed may be cut for the width before.
func (s *Screen) relay() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	defer s.onConversationLocked()()
	s.syncSizeLocked()
	s.sel = selection{}
	s.lay()
	s.scheduleLocked()
}

// wrapMarks tells for each of the rows that text was wrapped into that it begins a line, or
// how it goes on with the row before. Blanks at the ends of the rows do not matter.
func wrapMarks(text string, rows []string) []string {
	marks := make([]string, len(rows))
	rest := expandTabs(text)
	for i, row := range rows {
		blank := strings.HasPrefix(rest, " ")
		rest = strings.TrimLeft(rest, " ")
		switch {
		case i == 0:
			marks[i] = lineMark
		case strings.HasPrefix(rest, "\n"):
			marks[i], rest = lineMark, strings.TrimLeft(rest[1:], " ")
		case blank:
			marks[i] = wrapMark
		default:
			marks[i] = cutMark
		}
		rest = strings.TrimPrefix(rest, strings.TrimSpace(row))
	}
	return marks
}

// behindMark cuts a wrapped row behind its blanks and its mark, which only a Screen wants to see.
func behindMark(row string) (lead, text string) {
	text = row[leadingSpaces(row):]
	if strings.HasPrefix(text, markOpen) {
		_, text, _ = strings.Cut(text, markEnd)
	}
	return row[:len(row)-len(text)], text
}

// styledRow styles the text of a wrapped row, and not its mark, which a style would show as text.
func styledRow(row string, style func(string) string) string {
	lead, text := behindMark(row)
	return lead + style(text)
}

// wrapPlain is WrapPlainWords for text that goes to the conversation: a Screen can wrap it
// anew for another width.
func (r *Renderer) wrapPlain(text string, width int) string {
	if r.screen() == nil {
		return WrapPlainWords(text, width)
	}
	return wrapPlainText(text, width, func(line string, hang int, rows []string) {
		for i, mark := range wrapMarks(line, rows) {
			pad := leadingSpaces(rows[i])
			if i == 0 {
				mark = markOpen + "l;" + strconv.Itoa(hang-pad) + markEnd
			}
			rows[i] = rows[i][:pad] + mark + rows[i][pad:]
		}
	})
}

// markerCells is how many cells the mark of a list, an answer or a prompt takes at the
// begin of cells, 0 when there is none.
func markerCells(cells []cell) int {
	n := 0
	for n < len(cells) && n < 4 && len(cells[n].ch) == 1 && cells[n].ch[0] >= '0' && cells[n].ch[0] <= '9' {
		n++
	}
	if n > 0 && n < len(cells) && (cells[n].ch == "." || cells[n].ch == ")") {
		return n + 1
	}
	if n == 0 && len(cells) > 0 {
		if r, _ := utf8.DecodeRuneInString(cells[0].ch); strings.ContainsRune("⏺•-*>!└⎿✓✗", r) && uniseg.StringWidth(cells[0].ch) == 1 {
			return 1
		}
	}
	return 0
}
