package ui

import (
	"bytes"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// bannerArt is where Banner drew the mascot: rows rows starting at column
// col, the last of them below rows above the cursor row. intro, when set, is
// the greeting to play over it.
type bannerArt struct {
	rows, below, col int
	intro            []introStep
}

// introStep is one frame of the banner mascot's greeting.
type introStep struct {
	at   time.Duration
	rows []string // the mascot rows, each exactly as wide as the art
	idle bool
	// cells are rows read into cells, for the fullscreen renderer.
	cells [][]cell
}

// bannerIntro is the greeting while it plays. It only ever draws over the
// mascot's own cells and ends on the idle frame the banner was printed with.
type bannerIntro struct {
	steps []introStep
	start time.Time
	shown int // the step on screen, -1 before the first
	col   int // the mascot's first column
	cols  int // terminal width when the banner was drawn
	timer *time.Timer
}

// markBannerArt tells a Screen behind w where the welcome banner just
// written put its mascot, and starts the greeting when a has one.
func markBannerArt(w io.Writer, a bannerArt) {
	if s, ok := w.(*Screen); ok {
		s.markBannerArt(a)
	}
}

// addScreenRows tells a Screen behind w that n rows were drawn that its
// byte stream does not show, such as the height of an inline image.
func addScreenRows(w io.Writer, n int) {
	s, ok := w.(*Screen)
	if !ok || n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := &s.banner; !s.on && b.on {
		// ponytail: an image's height is the renderer's estimate, so the
		// greeting stops; an image within its first second can keep a frame.
		b.exact = false
		b.row += n
		b.drew(b.row)
	}
}

func (s *Screen) markBannerArt(a bannerArt) {
	if a.rows <= 0 || a.rows > 255 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.onConversationLocked()()
	s.stopIntroLocked()
	cols, rows := s.size()
	if s.on {
		cols = s.cols
		t := s.vt
		last := t.row - a.below
		for k := range a.rows {
			if r := last - a.rows + 1 + k; r >= 0 && r < len(t.lines) {
				t.lines[r].art = uint8(k + 1)
			}
		}
	} else {
		s.banner = classicBanner{
			on: true, exact: true, arts: a.rows, artCol: a.col,
			row: a.below, bottom: a.below, peak: a.below, cols: cols, rows: rows, lineRows: 1,
		}
	}
	if len(a.intro) == 0 {
		return
	}
	in := &bannerIntro{steps: a.intro, start: s.now(), shown: -1, col: a.col, cols: cols}
	if s.on {
		for i := range in.steps {
			in.steps[i].cells = make([][]cell, len(in.steps[i].rows))
			for k, row := range in.steps[i].rows {
				v := newVT(maxSpriteCols+1, 1, 1)
				v.write([]byte(row))
				in.steps[i].cells[k] = v.lines[0].cells
			}
		}
	}
	s.intro = in
	s.introStepLocked()
}

// introStepLocked draws the greeting's frame for now and sets a timer for
// the next one. It stops the greeting, leaving the idle frame, once it is
// over or the mascot can no longer be redrawn where it is.
func (s *Screen) introStepLocked() {
	in := s.intro
	if in == nil {
		return
	}
	el := s.now().Sub(in.start)
	i := 0
	for i+1 < len(in.steps) && in.steps[i+1].at <= el {
		i++
	}
	if s.on {
		if s.cols != in.cols {
			// A reflow moved the mascot; the vt still holds its idle frame.
			s.stopIntroLocked()
			return
		}
		if i != in.shown {
			in.shown = i
			s.scheduleLocked()
		}
	} else {
		b := &s.banner
		b.resize(s.size())
		if !b.exact || !b.fullyVisible() {
			s.stopIntroLocked()
			return
		}
		if i != in.shown {
			in.shown = i
			_, _ = s.out.Write(b.redraw(nil, in.steps[i].rows, 0))
		}
	}
	if i == len(in.steps)-1 {
		s.dropIntroLocked()
		return
	}
	if in.timer != nil {
		in.timer.Stop()
	}
	in.timer = time.AfterFunc(in.steps[i+1].at-el, func() {
		defer crash.Recover()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.intro == in {
			s.introStepLocked()
		}
	})
}

// stopIntroLocked ends the greeting early with the idle frame on screen:
// fullscreen draws it from the vt; classic draws it over the mascot rows
// still on screen, when kode still knows where they are.
func (s *Screen) stopIntroLocked() {
	in := s.intro
	if in == nil {
		return
	}
	s.dropIntroLocked()
	if s.on {
		s.scheduleLocked()
		return
	}
	b := &s.banner
	if in.shown >= 0 && !in.steps[in.shown].idle && b.exact && b.visible() {
		_, _ = s.out.Write(b.redraw(nil, in.steps[len(in.steps)-1].rows, b.firstVisible()))
	}
}

func (s *Screen) dropIntroLocked() {
	if s.intro != nil && s.intro.timer != nil {
		s.intro.timer.Stop()
	}
	s.intro = nil
}

// passLocked writes classic output through to the terminal, following the
// banner. While the greeting shows a frame other than idle, the idle frame
// goes back first, so whatever p does to the screen (scroll the mascot into
// the scrollback, say) never keeps a greeting frame; the frame is drawn
// again after p when the mascot is still fully on screen.
func (s *Screen) passLocked(p []byte) {
	b := &s.banner
	if !b.on {
		_, _ = s.out.Write(p)
		return
	}
	b.resize(s.size())
	in := s.intro
	if in == nil || in.shown < 0 || in.steps[in.shown].idle || !b.exact {
		if in != nil && !b.exact {
			s.stopIntroLocked()
		}
		b.track(p)
		_, _ = s.out.Write(p)
		return
	}
	buf := b.redraw(nil, in.steps[len(in.steps)-1].rows, b.firstVisible())
	b.track(p)
	buf = append(buf, p...)
	if b.on && b.exact && b.fullyVisible() {
		buf = b.redraw(buf, in.steps[in.shown].rows, 0)
	} else {
		s.dropIntroLocked()
	}
	_, _ = s.out.Write(buf)
}

// bannerInView reports whether a row of the welcome banner's mascot may be
// on screen. Fullscreen looks at the conversation rows the view can show at
// most: no live region, and at most the input box's own rows under it, so
// neither the pet appearing nor a spinner coming and going changes the
// answer. Classic follows what kode drew (see classicBanner).
func (s *Screen) bannerInView() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		b := &s.banner
		if b.on {
			b.resize(s.size())
		}
		return b.visible()
	}
	s.syncSizeLocked()
	g := s.layoutLocked()
	box := 0
	if s.dockRows > 0 {
		box = min(inputBoxRows, s.dockRows-s.dockBoxTop)
	}
	v := s.rows - box
	top := max(0, g.c-v)
	if !s.follow {
		top = s.viewTopLocked(g)
	}
	for r := top; r < min(g.c, top+v); r++ {
		if s.vt.lines[r].art != 0 {
			return true
		}
	}
	return false
}

// introRowLocked draws conversation row r, mascot row k, with the
// greeting's current frame over the mascot's cells, and returns how many
// columns it drew. ok is false when there is nothing to draw over it.
func (s *Screen) introRowLocked(b *bytes.Buffer, r, k int) (drawn int, ok bool) {
	in := s.intro
	if in == nil || in.shown < 0 || s.cols != in.cols || k >= len(in.steps[in.shown].cells) {
		return 0, false
	}
	frame := in.steps[in.shown].cells[k]
	s.introBuf = s.vt.appendCells(s.introBuf[:0], r)
	if len(s.introBuf) < in.col+len(frame) {
		return 0, false
	}
	copy(s.introBuf[in.col:], frame)
	s.vt.renderLine(b, s.introBuf, s.cols)
	return min(len(s.introBuf), s.cols), true
}

// classicBanner follows, in classic mode, where the welcome banner's mascot
// is relative to the cursor, from the bytes kode writes to the terminal: line
// breaks, soft wraps at the terminal width (laid out as the vt does) and
// cursor moves. Rows count down from the mascot's last row, row 0. kode
// cannot see the terminal's scrollback position, so this is the screen as
// kode drew it: the mascot is in view while the lowest row drawn is less than
// a screen height below it. Every doubt (a reflow, an estimated row) leans
// toward the mascot being in view, so the pet never shows beside it.
type classicBanner struct {
	on     bool // a banner is being followed
	exact  bool // row is known to the row, so the mascot can be redrawn in place
	arts   int  // mascot rows
	artCol int  // the mascot's first column

	row, col int // the cursor
	wrapNext bool
	bottom   int // lowest row holding text; an erase below the cursor moves it up
	peak     int // lowest row drawn since the terminal last changed height
	cols     int // width the rows were counted at
	rows     int // terminal height

	lineW, lineRows int           // the line being written: its width and rows
	wraps           []wrappedLine // lines that soft-wrapped
	unwrapped       int           // rows they lost to a wider terminal

	state vtState
	seq   []byte
	text  []byte
}

type wrappedLine struct{ width, rows int }

// bannerGoneRows ends following once the lowest row is this far below the
// mascot. ponytail: assumes no terminal is 1000 rows tall.
const bannerGoneRows = 1000

// visible reports whether a mascot row may be on screen.
func (b *classicBanner) visible() bool { return b.on && b.peak < b.rows }

// fullyVisible reports whether every mascot row is on screen.
func (b *classicBanner) fullyVisible() bool { return b.on && b.peak+b.arts <= b.rows }

// firstVisible is the first mascot row on screen.
func (b *classicBanner) firstVisible() int { return max(0, b.peak-b.rows+b.arts) }

// redraw appends the bytes that draw mascot rows from row from on in place
// and put the cursor back where it was.
func (b *classicBanner) redraw(dst []byte, rows []string, from int) []byte {
	if from >= len(rows) {
		return dst
	}
	dst = append(dst, "\x1b7"...)
	if up := b.row - (from - (b.arts - 1)); up > 0 {
		dst = fmt.Appendf(dst, "\x1b[%dA", up)
	}
	for k := from; k < len(rows); k++ {
		if k > from {
			dst = append(dst, "\x1b[B"...)
		}
		dst = fmt.Appendf(dst, "\x1b[%dG", b.artCol+1)
		dst = append(dst, rows[k]...)
	}
	return append(dst, "\x1b8"...)
}

// resize takes the terminal's current size. Soft-wrapped lines may unwrap
// on a wider terminal that reflows, so they count at the new width, never as
// more rows than they took when printed; a narrower terminal that reflows
// adds rows kode does not count, which only moves the mascot further up. A
// new height keeps the rows with text: a taller terminal can bring scrolled
// rows back, a shorter one can drop empty rows at the bottom.
func (b *classicBanner) resize(cols, rows int) {
	if cols != b.cols && b.cols > 0 {
		if cols < b.cols || len(b.wraps) > 0 {
			b.exact = false
		}
		lost := 0
		for _, l := range b.wraps {
			lost += l.rows - min(l.rows, (l.width+cols-1)/cols)
		}
		d := lost - b.unwrapped
		b.row, b.bottom, b.peak, b.unwrapped = b.row-d, b.bottom-d, b.peak-d, lost
		b.col, b.wrapNext = min(b.col, cols-1), false
	}
	b.cols = cols
	if rows != b.rows {
		b.peak, b.rows = b.bottom, rows
	}
}

// drew records that row r of the screen holds something now.
func (b *classicBanner) drew(r int) {
	b.bottom, b.peak = max(b.bottom, r), max(b.peak, r)
	if b.peak >= bannerGoneRows {
		b.on = false
	}
}

// track follows the cursor through p, the bytes written to the terminal.
func (b *classicBanner) track(p []byte) {
	for i := 0; i < len(p) && b.on; i++ {
		c := p[i]
		switch b.state {
		case vtGround:
			switch {
			case c == 0x1b:
				b.flush(false)
				b.state = vtEsc
			case c < 0x20 || c == 0x7f:
				b.flush(false)
				b.control(c)
			default:
				b.text = append(b.text, c)
			}
		case vtEsc:
			b.seq = b.seq[:0]
			switch c {
			case '[':
				b.state = vtCSI
			case ']':
				b.state = vtOSC
			case 'P', '_', '^', 'X':
				b.state = vtString
			case 0x1b:
			default:
				b.state = vtGround
			}
		case vtCSI:
			switch {
			case c == 0x1b:
				b.state = vtEsc
			case c == 0x18 || c == 0x1a:
				b.state = vtGround
			case c < 0x20 || c == 0x7f:
				b.control(c)
			case c >= 0x40 && c <= 0x7e:
				b.csi(c)
				b.state = vtGround
			case len(b.seq) < 64:
				b.seq = append(b.seq, c)
			}
		case vtOSC, vtString:
			switch c {
			case 0x07:
				if b.state == vtOSC {
					b.state = vtGround
				}
			case 0x1b:
				b.state = vtStringEsc
			case 0x18, 0x1a:
				b.state = vtGround
			}
		case vtStringEsc:
			b.state = vtGround
			if c != '\\' {
				b.state = vtEsc
				i--
			}
		}
	}
	b.flush(true)
}

// flush places the printable bytes read so far; at the end of a write an
// incomplete UTF-8 sequence waits for the next one.
func (b *classicBanner) flush(endOfWrite bool) {
	s := b.text
	cut := len(s)
	if endOfWrite {
		for j := len(s) - 1; j >= 0 && j >= len(s)-utf8.UTFMax; j-- {
			if utf8.RuneStart(s[j]) {
				if !utf8.FullRune(s[j:]) {
					cut = j
				}
				break
			}
		}
	}
	str := string(s[:cut])
	state := -1
	for str != "" && b.on {
		var cl string
		var w int
		cl, str, w, state = uniseg.FirstGraphemeClusterInString(str, state)
		if (len(cl) == 1 && cl[0] >= 0x80) || cl == "�" || hasC1(cl) {
			w = 1
		}
		b.print(w)
	}
	b.text = append(b.text[:0], s[cut:]...)
}

func (b *classicBanner) print(w int) {
	if w <= 0 {
		return
	}
	w = min(w, 2)
	if b.wrapNext || b.col+w > b.cols {
		b.row, b.col, b.wrapNext = b.row+1, 0, false
		b.lineRows++
	}
	b.col += w
	b.lineW = max(b.lineW, (b.lineRows-1)*b.cols+b.col)
	if b.col >= b.cols {
		b.col, b.wrapNext = b.cols-1, true
	}
	b.drew(b.row)
}

func (b *classicBanner) control(c byte) {
	switch c {
	case '\n', 0x0b, 0x0c:
		if b.lineRows > 1 {
			b.wraps = append(b.wraps, wrappedLine{b.lineW, b.lineRows})
		}
		b.row, b.col, b.wrapNext = b.row+1, 0, false
		b.lineW, b.lineRows = 0, 1
		b.drew(b.row)
	case '\r':
		b.col, b.wrapNext = 0, false
	case 0x08:
		b.col, b.wrapNext = max(0, b.col-1), false
	case '\t':
		b.col = min(b.cols-1, (b.col/8+1)*8)
	}
}

func (b *classicBanner) csi(final byte) {
	if len(b.seq) > 0 && b.seq[0] >= '<' && b.seq[0] <= '?' {
		return
	}
	n := max(1, csiParam(b.seq, 0))
	switch final {
	case 'A', 'B':
		if final == 'A' {
			n = -n
		}
		b.row, b.wrapNext = b.row+n, false
		b.lineW, b.lineRows = 0, 1
	case 'C':
		b.col, b.wrapNext = min(b.cols-1, b.col+n), false
	case 'D':
		b.col, b.wrapNext = max(0, b.col-n), false
	case 'G':
		b.col, b.wrapNext = min(b.cols-1, n-1), false
	case 'H', 'f':
		// An absolute move lands on a row kode cannot place.
		b.exact = false
	case 'J':
		switch csiParam(b.seq, 0) {
		case 0:
			b.bottom = b.row
		case 2, 3:
			// The screen was cleared: the mascot is gone from it.
			b.on = false
		}
	}
}
