package terminal

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxSequence bounds what is kept of a control sequence.
const maxSequence = 256

type state uint8

const (
	ground state = iota
	escape
	charset // after ESC ( and the like: one byte names the characters
	control // CSI
	text    // OSC, DCS, APC, PM, SOS: up to BEL or ST
	textEscape
)

// parser is where the reading of the program's output stands.
type parser struct {
	state state
	seq   []byte // what is read of a sequence, or of a character of several bytes
	kind  byte   // what began a text, or the set that a charset is for
}

// take reads one byte.
func (s *Screen) take(b byte) {
	switch s.state {
	case ground:
		s.takeGround(b)
	case escape:
		s.takeEscape(b)
	case charset:
		if s.kind == '(' {
			s.pen.graphics = b == '0'
		}
		s.state = ground
	case control:
		s.takeControl(b)
	case text:
		switch {
		case b == 0x07:
			s.endText()
		case b == 0x1b:
			s.state = textEscape
		case len(s.seq) < maxSequence:
			s.seq = append(s.seq, b)
		}
	case textEscape:
		s.endText()
		if b != '\\' { // it was no end of a text but the begin of a sequence
			s.takeEscape(b)
		}
	}
}

func (s *Screen) takeGround(b byte) {
	if b < 0x20 || b == 0x7f {
		s.seq = s.seq[:0]
		s.single(b)
		return
	}
	if b < utf8.RuneSelf && len(s.seq) == 0 {
		s.put(string(rune(b)))
		return
	}
	s.seq = append(s.seq, b)
	if !utf8.FullRune(s.seq) {
		return
	}
	for len(s.seq) > 0 && utf8.FullRune(s.seq) {
		r, n := utf8.DecodeRune(s.seq)
		s.seq = append(s.seq[:0], s.seq[n:]...)
		s.put(string(r))
	}
}

// single is a control character.
func (s *Screen) single(b byte) {
	switch b {
	case '\n', 0x0b, 0x0c:
		s.lineFeed()
	case '\r':
		s.moveTo(s.pen.row, 0)
	case '\b':
		s.moveTo(s.pen.row, s.pen.col-1)
	case '\t':
		s.moveTo(s.pen.row, (s.pen.col/tabStop+1)*tabStop)
	case 0x0e:
		s.pen.graphics = true
	case 0x0f:
		s.pen.graphics = false
	case 0x1b:
		s.state = escape
	}
}

func (s *Screen) takeEscape(b byte) {
	s.state, s.seq = ground, s.seq[:0]
	switch b {
	case '[':
		s.state = control
	case ']', 'P', '_', '^', 'X':
		s.state, s.kind = text, b
	case '(', ')', '*', '+', '#', '%', ' ':
		s.state, s.kind = charset, b
	case '7':
		s.now.saved = s.pen
	case '8':
		s.pen = s.now.saved
	case 'D':
		s.lineFeed()
	case 'E':
		s.moveTo(s.pen.row, 0)
		s.lineFeed()
	case 'M':
		s.reverseLineFeed()
	case 'c':
		s.reset()
	}
}

func (s *Screen) takeControl(b byte) {
	switch {
	case b == 0x1b:
		s.takeGround(b)
	case b < 0x20:
		s.single(b)
	case b < 0x40:
		if len(s.seq) < maxSequence {
			s.seq = append(s.seq, b)
		}
	default:
		s.state = ground
		s.run(b)
		s.seq = s.seq[:0]
	}
}

// endText takes a text that is complete. Of those only the questions about colors matter: a
// program that asks waits for the answer.
func (s *Screen) endText() {
	s.state = ground
	if s.kind == ']' {
		switch string(s.seq) {
		case "10;?":
			s.answer("\x1b]10;rgb:dddd/dddd/dddd\x1b\\")
		case "11;?":
			s.answer("\x1b]11;rgb:0000/0000/0000\x1b\\")
		}
	}
	s.seq = s.seq[:0]
}

func (s *Screen) answer(format string, args ...any) {
	if s.reply != nil {
		s.reply(fmt.Appendf(nil, format, args...))
	}
}

// numbers are the parameters of a sequence; one that is not there is 0.
func numbers(seq string) []int {
	var out []int
	for part := range strings.FieldsFuncSeq(seq+";", func(r rune) bool { return r == ';' || r == ':' }) {
		n, _ := strconv.Atoi(part)
		out = append(out, min(n, 1<<15))
	}
	return out
}

// run carries out the control sequence that ends in final.
func (s *Screen) run(final byte) {
	seq := string(s.seq)
	private := ""
	if seq != "" && strings.ContainsRune("?>=<", rune(seq[0])) {
		private, seq = seq[:1], seq[1:]
	}
	args := s.arguments(strings.TrimRight(seq, "$ !\"'"))
	at := func(i, def int) int {
		if i < len(args) && args[i] > 0 {
			return args[i]
		}
		return def
	}
	if private != "" || strings.ContainsAny(seq, "$ !\"'") {
		s.runPrivate(private, seq, final, args)
		return
	}
	if s.runMove(final, at) || s.runEdit(final, at) {
		return
	}
	switch final {
	case 'm':
		s.style(args)
	case 'r':
		if top, bottom := at(0, 1)-1, min(at(1, s.rows), s.rows)-1; top < bottom {
			s.top, s.bottom = top, bottom
			s.moveTo(0, 0)
		}
	case 's':
		s.now.saved = s.pen
	case 'u':
		s.pen = s.now.saved
	case 'h', 'l':
		if at(0, 0) == 4 {
			s.insert = final == 'h'
		}
	case 'n':
		switch at(0, 0) {
		case 5:
			s.answer("\x1b[0n")
		case 6:
			s.answer("\x1b[%d;%dR", s.pen.row+1, s.pen.col+1)
		}
	case 'c':
		s.answer("\x1b[?62;22c") // a VT220 with colors
	case 't':
		if at(0, 0) == 18 {
			s.answer("\x1b[8;%d;%dt", s.rows, s.cols)
		}
	}
}

// arguments keeps the places of parameters that are left out, as in "\x1b[;5H".
func (s *Screen) arguments(seq string) []int {
	if !strings.Contains(seq, ";;") && !strings.HasPrefix(seq, ";") {
		return numbers(seq)
	}
	var out []int
	for part := range strings.SplitSeq(seq, ";") {
		n, _ := strconv.Atoi(part)
		out = append(out, min(n, 1<<15))
	}
	return out
}

// runMove moves the pen, and reports whether final is such a sequence.
func (s *Screen) runMove(final byte, at func(i, def int) int) bool {
	row, col := s.pen.row, s.pen.col
	up, down := max(row-at(0, 1), s.edge(row >= s.top, s.top, 0)), min(row+at(0, 1), s.edge(row <= s.bottom, s.bottom, s.rows-1))
	switch final {
	case 'A':
		row = up
	case 'B', 'e':
		row = down
	case 'C', 'a':
		col += at(0, 1)
	case 'D':
		col -= at(0, 1)
	case 'E':
		row, col = down, 0
	case 'F':
		row, col = up, 0
	case 'G', '`':
		col = at(0, 1) - 1
	case 'd':
		row = at(0, 1) - 1
	case 'H', 'f':
		row, col = at(0, 1)-1, at(1, 1)-1
	case 'I':
		col = (col/tabStop + at(0, 1)) * tabStop
	case 'Z':
		col = max(0, (col+tabStop-1)/tabStop-at(0, 1)) * tabStop
	default:
		return false
	}
	s.moveTo(row, col)
	return true
}

func (*Screen) edge(within bool, inner, outer int) int {
	if within {
		return inner
	}
	return outer
}

// runEdit changes what stands on the screen, and reports whether final is such a sequence.
func (s *Screen) runEdit(final byte, at func(i, def int) int) bool {
	row, col, n := s.pen.row, s.pen.col, at(0, 1)
	switch final {
	case 'J':
		s.clearScreen(at(0, 0))
	case 'K':
		switch at(0, 0) {
		case 0:
			s.clearRest()
		case 1:
			s.clear(row, 0, col+1)
		case 2:
			s.clear(row, 0, s.cols)
		}
	case 'X':
		s.clear(row, col, col+n)
	case '@':
		s.shift(n)
	case 'P':
		s.shift(-n)
	case 'L', 'M':
		if final == 'L' {
			n = -n
		}
		if row >= s.top && row <= s.bottom {
			s.scrollBelow(row, n)
		}
	case 'S':
		s.scroll(s.top, s.bottom, n)
	case 'T':
		s.scroll(s.top, s.bottom, -n)
	case 'b':
		for range min(n, s.cols*s.rows) {
			s.put(s.last)
		}
	default:
		return false
	}
	return true
}

// scrollBelow takes lines out at row or puts empty ones in; none of them counts as gone.
func (s *Screen) scrollBelow(row, n int) {
	kept := len(s.scrolled)
	gone := s.gone
	s.scroll(row, s.bottom, n)
	if s.gone == gone {
		s.scrolled = s.scrolled[:kept]
	}
}

// clearRest blanks the row from the pen on. Behind a full row there is nothing: compilers and
// grep clear after each color, and would take the last character of a long line with it.
func (s *Screen) clearRest() {
	if !s.pen.wrap {
		s.clear(s.pen.row, s.pen.col, s.cols)
	}
}

func (s *Screen) clearScreen(what int) {
	from, to := 0, s.rows
	switch what {
	case 0:
		s.clearRest()
		from = s.pen.row + 1
	case 1:
		s.clear(s.pen.row, 0, s.pen.col+1)
		to = s.pen.row
	case 3:
		return // the lines that left the screen, which stay for who did not see them yet
	}
	for r := from; r < to; r++ {
		s.clear(r, 0, s.cols)
	}
}

// style follows only what tells one part of the screen from another without colors.
func (s *Screen) style(args []int) {
	if len(args) == 0 {
		s.pen.marked = false
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case 0, 27:
			s.pen.marked = false
		case 7:
			s.pen.marked = true
		case 38, 48, 58: // a color of its own, whose numbers are no styles
			if i+1 < len(args) && args[i+1] == 5 {
				i += 2
			} else {
				i += 4
			}
		}
	}
}

func (s *Screen) runPrivate(private, seq string, final byte, args []int) {
	switch {
	case private == "?" && (final == 'h' || final == 'l'):
		for _, mode := range args {
			s.setMode(mode, final == 'h')
		}
	case private == "?" && final == 'n' && len(args) > 0 && args[0] == 6:
		s.answer("\x1b[?%d;%dR", s.pen.row+1, s.pen.col+1)
	case private == "?" && final == 'p' && len(args) > 0: // is that mode known here?
		s.answer("\x1b[?%d;0$y", args[0])
	case private == ">" && final == 'c':
		s.answer("\x1b[>0;0;0c")
	case private == "" && strings.HasSuffix(seq, "!") && final == 'p':
		s.pen, s.top, s.bottom = pen{position: s.pen.position}, 0, s.rows-1
	}
}

func (s *Screen) setMode(mode int, on bool) {
	switch mode {
	case 1:
		s.keypad = on
	case 7:
		s.noWrap = !on
	case 25:
		s.hidden = !on
	case 2004:
		s.paste = on
	case 1048:
		if on {
			s.now.saved = s.pen
		} else {
			s.pen = s.now.saved
		}
	case 47, 1047, 1049:
		s.switchTo(on, mode == 1049)
	}
}

// switchTo shows the other screen, which editors and viewers draw on, or goes back.
func (s *Screen) switchTo(other, withPen bool) {
	if other == (s.now == &s.other) {
		return
	}
	if other {
		if withPen {
			s.main.saved = s.pen
		}
		s.other.lines, s.now = s.empty(s.rows), &s.other
		return
	}
	s.now = &s.main
	if withPen {
		s.pen = s.main.saved
	}
}
