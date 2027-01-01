package ui

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	// maxCopyBytes bounds the text one selection copies.
	maxCopyBytes = 1 << 20
	// multiClickGap is how soon a press on the same cell counts as a double
	// or triple click.
	multiClickGap = 400 * time.Millisecond
	// toastTime is how long "copied N characters" stays, and toastLetterTime what each
	// letter of a longer note adds, which has to be read.
	toastTime       = 1500 * time.Millisecond
	toastLetterTime = 40 * time.Millisecond
)

// selPoint is a cell of the conversation: line counts the lines dropped from
// the top too, so a point stays on its text while output arrives.
type selPoint struct{ line, col int }

func (p selPoint) before(q selPoint) bool {
	return p.line < q.line || p.line == q.line && p.col < q.col
}

// selection is the text the mouse selected in the conversation, from anchor
// to head (both cells included); held while the button is down.
type selection struct {
	held, shown  bool
	anchor, head selPoint
}

// ordered returns the selection's first and last cell.
func (sel selection) ordered() (selPoint, selPoint) {
	if sel.head.before(sel.anchor) {
		return sel.head, sel.anchor
	}
	return sel.anchor, sel.head
}

// SetClipboard registers fn, which puts copied text on the system clipboard
// as well as the OSC 52 sequence does; it runs off the input path and should
// bound its own time.
func (s *Screen) SetClipboard(fn func(text string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.copyText = fn
}

// cellLocked is what stands at p.
func (s *Screen) cellLocked(p selPoint) cell {
	line := p.line - s.vt.dropped
	if line < 0 || line >= len(s.vt.lines) {
		return cell{}
	}
	if cells := s.vt.appendCells(nil, line); p.col < len(cells) {
		return cells[p.col]
	}
	return cell{}
}

// pointAtLocked is the conversation cell under the 1-based screen position
// x, y; ok is false outside the conversation rows.
func (s *Screen) pointAtLocked(x, y int) (selPoint, bool) {
	g := s.layoutLocked()
	row := y - 1
	top := s.viewTopLocked(g)
	if row < 0 || row >= g.v || top+row >= g.c {
		return selPoint{}, false
	}
	return selPoint{line: top + row + s.vt.dropped, col: min(max(0, x-1), s.cols-1)}, true
}

// press starts a selection at x, y: one click a cell, a double click the
// word, a triple click the line. A press on the pill jumps to the bottom,
// one in the input box goes to it (a queued message's send-now action); a
// press anywhere clears the last selection.
func (s *Screen) press(x, y int) {
	s.mu.Lock()
	if !s.on {
		s.mu.Unlock()
		return
	}
	if s.pill.shown && y-1 == s.pill.row && x-1 >= s.pill.c0 && x-1 < s.pill.c1 {
		s.sel = selection{}
		s.mu.Unlock()
		s.jumpToBottom()
		return
	}
	if s.sel.shown {
		s.scheduleLocked()
	}
	s.sel = selection{}
	if row, col, ok := s.dockPointLocked(x, y); ok {
		s.clicks = 0
		fn := s.onDockPress
		s.mu.Unlock()
		if fn != nil {
			fn(row, col)
		}
		return
	}
	defer s.mu.Unlock()
	p, ok := s.pointAtLocked(x, y)
	if !ok {
		s.clicks = 0
		return
	}
	if s.grabPlotLocked(p, x, y) {
		return
	}
	now := s.now()
	if p == s.lastPressAt && now.Sub(s.lastPress) < multiClickGap {
		s.clicks = s.clicks%3 + 1
	} else {
		s.clicks = 1
	}
	s.lastPress, s.lastPressAt = now, p
	s.sel = selection{held: true, anchor: p, head: p}
	switch s.clicks {
	case 2:
		s.sel.anchor, s.sel.head = s.wordAtLocked(p)
		s.sel.shown = true
	case 3:
		s.sel.anchor, s.sel.head = s.lineAtLocked(p)
		s.sel.shown = true
	}
	s.scheduleLocked()
}

// drag moves the selection's end to x, y. Dragging on the top row or below
// the conversation scrolls a line, so the selection can grow past the view.
func (s *Screen) drag(x, y int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on || !s.sel.held {
		return
	}
	g := s.layoutLocked()
	row := y - 1
	switch {
	case row <= 0:
		s.scrollByLocked(-1)
		row = 0
	case row >= g.v:
		s.scrollByLocked(1)
		row = g.v - 1
	}
	g = s.layoutLocked()
	top := s.viewTopLocked(g)
	r := min(top+max(0, row), g.c-1)
	if r < 0 {
		return
	}
	s.sel.head = selPoint{line: r + s.vt.dropped, col: min(max(0, x-1), s.cols-1)}
	s.sel.shown = s.sel.shown || s.sel.head != s.sel.anchor
	s.scheduleLocked()
}

// release ends a drag and copies what it selected.
func (s *Screen) release() {
	s.mu.Lock()
	if !s.on || !s.sel.held {
		s.mu.Unlock()
		return
	}
	s.sel.held = false
	text, link := "", ""
	if s.sel.shown {
		text = s.selectedTextLocked()
	} else if at := s.cellLocked(s.sel.anchor); isFold(s.vt.links[at.link]) {
		link = s.vt.links[at.link]
	}
	open := s.onFold
	s.mu.Unlock()
	if link != "" && open != nil {
		open(link)
	}
	if strings.TrimSpace(text) != "" { // nothing to copy of a picture
		go s.copy(text)
	}
}

// clearSelection drops the selection, as a key press does.
func (s *Screen) clearSelection() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sel != (selection{}) {
		s.sel = selection{}
		if s.on {
			s.scheduleLocked()
		}
	}
}

// wordAtLocked returns the first and last of the non-blank cells around p, over the rows
// that autowrap continued them on, as those of an address.
func (s *Screen) wordAtLocked(p selPoint) (from, to selPoint) {
	from, to = p, p
	from.col, to.col = s.wordInRowLocked(p)
	if s.blankLocked(p) {
		return from, to
	}
	first, last := s.lineAtLocked(p)
	for from.col == 0 && from.line > first.line {
		before := selPoint{line: from.line - 1, col: s.vt.lineLen(from.line-1-s.vt.dropped) - 1}
		if before.col < 0 || s.blankLocked(before) {
			break
		}
		from.line = before.line
		from.col, _ = s.wordInRowLocked(before)
	}
	for to.line < last.line && to.col == s.vt.lineLen(to.line-s.vt.dropped)-1 {
		next := selPoint{line: to.line + 1}
		if s.blankLocked(next) {
			break
		}
		to.line = next.line
		_, to.col = s.wordInRowLocked(next)
	}
	return from, to
}

// blankLocked reports whether nothing stands at p. The second cell of a wide character
// belongs to the first.
func (s *Screen) blankLocked(p selPoint) bool {
	cells := s.vt.appendCells(nil, p.line-s.vt.dropped)
	return p.col >= len(cells) || cells[p.col].w != 0 && strings.TrimSpace(cells[p.col].ch) == ""
}

// wordInRowLocked returns the columns of the run of non-blank cells around p in its row.
func (s *Screen) wordInRowLocked(p selPoint) (int, int) {
	from, to := p.col, p.col
	if s.blankLocked(p) {
		return from, to
	}
	for from > 0 && !s.blankLocked(selPoint{p.line, from - 1}) {
		from--
	}
	for !s.blankLocked(selPoint{p.line, to + 1}) {
		to++
	}
	return from, to
}

// lineAtLocked returns the first and last cell of the logical line (the row
// and the rows autowrap continued it on) that holds p.
func (s *Screen) lineAtLocked(p selPoint) (selPoint, selPoint) {
	t, d := s.vt, s.vt.dropped
	first, last := p.line-d, p.line-d
	for first > 0 && t.lines[first].cont {
		first--
	}
	for last+1 < len(t.lines) && t.lines[last+1].cont {
		last++
	}
	return selPoint{line: first + d}, selPoint{line: last + d, col: max(0, t.lineLen(last)-1)}
}

// selRangeLocked returns the columns [c0, c1) of row r that are selected.
func (s *Screen) selRangeLocked(r int) (int, int) {
	if !s.sel.shown {
		return 0, 0
	}
	a, b := s.sel.ordered()
	line := r + s.vt.dropped
	if line < a.line || line > b.line {
		return 0, 0
	}
	c0, c1 := 0, s.cols
	if line == a.line {
		c0 = a.col
	}
	if line == b.line {
		c1 = b.col + 1
	}
	return c0, c1
}

// selectedTextLocked is the selection as plain text: wide graphemes once,
// trailing blanks of each row dropped, rows autowrap continued joined
// without a line break; at most maxCopyBytes.
func (s *Screen) selectedTextLocked() string {
	t := s.vt
	a, b := s.sel.ordered()
	var out strings.Builder
	for line := max(a.line, t.dropped); line <= b.line && line-t.dropped < len(t.lines); line++ {
		r := line - t.dropped
		t.scratch = t.appendCells(t.scratch[:0], r)
		cells := t.scratch
		c0, c1 := 0, len(cells)
		if line == a.line {
			c0 = min(a.col, len(cells))
		}
		c0 = min(max(c0, t.lines[r].pad), len(cells)) // those blanks are not of the text
		if line == b.line {
			c1 = min(b.col+1, len(cells))
		}
		if ofPicture(cells) {
			continue
		}
		var row strings.Builder
		for _, c := range cells[min(c0, c1):c1] {
			if c.w > 0 {
				row.WriteString(c.ch)
			}
		}
		text := row.String()
		joined := line < b.line && r+1 < len(t.lines) && t.lines[r+1].cont
		if !joined {
			text = strings.TrimRight(text, " ")
			if line < b.line {
				text += "\n"
			}
		}
		if out.Len()+len(text) > maxCopyBytes {
			out.WriteString(textutil.TruncateUTF8(text, maxCopyBytes-out.Len()))
			break
		}
		out.WriteString(text)
	}
	return out.String()
}

// copy puts text on the clipboard: OSC 52 for the terminal, then the system
// clipboard when kode can write it, and says how it went.
func (s *Screen) copy(text string) {
	defer crash.Recover()
	s.mu.Lock()
	ok := false
	if s.on {
		_, err := s.out.Write(osc52(text))
		ok = err == nil
	}
	native := s.copyText
	s.mu.Unlock()
	if native != nil && native(text) == nil {
		ok = true
	}
	if ok {
		n := uniseg.GraphemeClusterCount(text)
		s.showToast("copied " + strconv.Itoa(n) + " " + textutil.Plural(n, "character", "characters"))
		return
	}
	s.showToast("copy failed")
}

// CopyText puts text on the clipboard like a copied selection: the OSC 52
// sequence for the terminal, then the system clipboard when kode can write
// it. It fails only when neither worked; sure is false when it is up to the terminal.
func (s *Screen) CopyText(text string) (sure bool, err error) {
	s.mu.Lock()
	_, err = s.out.Write(osc52(text))
	native := s.copyText
	s.mu.Unlock()
	if native != nil {
		if nerr := native(text); nerr == nil {
			return true, nil
		} else if err != nil {
			return false, errors.Join(err, nerr)
		}
	}
	return false, err
}

// osc52 is the sequence that asks the terminal to put text on the clipboard.
func osc52(text string) []byte {
	return []byte("\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\x07")
}

// showToast shows text dim on the bottom row for a moment.
func (s *Screen) showToast(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	s.toast = text
	if s.toastTimer != nil {
		s.toastTimer.Stop()
	}
	s.toastTimer = time.AfterFunc(max(toastTime, time.Duration(len(text))*toastLetterTime+toastTime/2), func() {
		defer crash.Recover()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.toast, s.toastTimer = "", nil
		if s.on {
			s.scheduleLocked()
		}
	})
	s.scheduleLocked()
}

// renderRowPainted appends row r like renderRow, its cells as paint leaves them.
func (t *vt) renderRowPainted(b *bytes.Buffer, r, cols int, paint func(cells []cell)) int {
	t.scratch = t.appendCells(t.scratch[:0], r)
	cells := t.scratch
	paint(cells)
	t.renderLine(b, cells, cols)
	return min(len(cells), cols)
}
