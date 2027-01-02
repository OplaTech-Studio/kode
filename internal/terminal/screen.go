// Package terminal is the screen of a program that draws in a terminal, for an agent
// that cannot look at one: it reads what the program writes and says what stands where.
package terminal

import (
	"strings"
	"sync"

	"github.com/rivo/uniseg"
)

const (
	// maxScrolled is how many of the lines that left the screen are kept.
	maxScrolled = 500
	// maxCellBytes bounds what combining marks may add to one cell.
	maxCellBytes = 32
	tabStop      = 8
)

// cell is one column. A wide character has the next cell, too, whose text is "".
type cell struct {
	text   string
	marked bool // drawn in reverse, as programs show what is chosen
}

var blank = cell{text: " "}

type position struct{ row, col int }

// pen is where and how the next character is drawn, which programs save and restore.
type pen struct {
	position
	marked   bool
	graphics bool // the characters of the charset for lines
	// wrap says that the last column is full: the next character begins a line.
	wrap bool
}

// grid is one of the two screens that a terminal has.
type grid struct {
	lines [][]cell
	saved pen
}

// Screen is safe for use by the program's output and by who looks at it.
type Screen struct {
	mu    sync.Mutex
	reply func([]byte) // answers what the program asks its terminal

	cols, rows  int
	main, other grid
	now         *grid
	pen         pen
	top, bottom int // the rows that scroll, bottom included
	last        string

	hidden, keypad, paste, noWrap, insert bool

	scrolled []string // what left the main screen, the newest last
	gone     int      // how many left it before those

	parser
}

// New is an empty screen. reply gets what the program is to read as an answer; it is
// called while the program's output is taken and must not wait for more of it.
func New(cols, rows int, reply func([]byte)) *Screen {
	s := &Screen{cols: max(2, cols), rows: max(2, rows), reply: reply}
	s.reset()
	return s
}

func (s *Screen) reset() {
	s.main, s.other = grid{lines: s.empty(s.rows)}, grid{lines: s.empty(s.rows)}
	s.now, s.pen, s.top, s.bottom = &s.main, pen{}, 0, s.rows-1
	s.hidden, s.keypad, s.paste, s.noWrap, s.insert = false, false, false, false, false
}

func (s *Screen) empty(rows int) [][]cell {
	lines := make([][]cell, rows)
	for i := range lines {
		lines[i] = s.emptyLine()
	}
	return lines
}

func (s *Screen) emptyLine() []cell {
	line := make([]cell, s.cols)
	for i := range line {
		line[i] = blank
	}
	return line
}

// View is what somebody in front of the screen sees.
type View struct {
	Lines []string // each row without the blanks at its end
	// Row and Col are where the cursor stands, from 1; Row is 0 while it is hidden.
	Row, Col int
	// Other says that this is the second screen, which editors and viewers draw on.
	Other bool
	// Marked are the rows, from 1, that have something in reverse, and what that is.
	Marked map[int]string
	// Scrolled are lines that left the screen at its top, and From is the number of the first.
	Scrolled []string
	From     int
}

// View returns the screen, with the lines that left it since the one of number since.
func (s *Screen) View(since int) View {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := View{Lines: make([]string, s.rows), Other: s.now == &s.other, Marked: map[int]string{}}
	for i, line := range s.now.lines {
		v.Lines[i] = lineText(line, func(cell) bool { return true })
		// A whole row in reverse is a bar and no choice, but for that the reader has the text.
		if marked := strings.TrimSpace(lineText(line, func(c cell) bool { return c.marked })); marked != "" {
			v.Marked[i+1] = marked
		}
	}
	if !s.hidden {
		v.Row, v.Col = s.pen.row+1, s.pen.col+1
	}
	v.From = max(since, s.gone)
	if skip := v.From - s.gone; skip < len(s.scrolled) {
		v.Scrolled = append(v.Scrolled, s.scrolled[skip:]...)
	}
	return v
}

// Pastes reports whether the program tells pasted text from typed.
func (s *Screen) Pastes() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paste
}

func lineText(line []cell, take func(cell) bool) string {
	var b strings.Builder
	for _, c := range line {
		if take(c) {
			b.WriteString(c.text)
		}
	}
	return strings.TrimRight(b.String(), " ")
}

// Draw takes what the program writes.
func (s *Screen) Draw(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range p {
		s.take(b)
	}
}

// put draws one character where the pen is.
func (s *Screen) put(text string) {
	if s.pen.graphics && len(text) == 1 {
		if drawn, ok := lineGraphics[text[0]]; ok {
			text = drawn
		}
	}
	width := uniseg.StringWidth(text)
	if width == 0 {
		s.join(text)
		return
	}
	if s.pen.wrap && !s.noWrap || s.pen.col+width > s.cols {
		s.pen.col, s.pen.wrap = 0, false
		s.lineFeed()
	}
	if s.insert {
		s.shift(width)
	}
	line := s.now.lines[s.pen.row]
	s.split(line, s.pen.col)
	s.split(line, s.pen.col+width)
	line[s.pen.col] = cell{text: text, marked: s.pen.marked}
	if width == 2 {
		line[s.pen.col+1] = cell{marked: s.pen.marked}
	}
	s.last = text
	if s.pen.col+width >= s.cols {
		s.pen.col, s.pen.wrap = s.cols-1, true
		return
	}
	s.pen.col += width
}

// join adds a combining mark to the character before the pen.
func (s *Screen) join(mark string) {
	line, col := s.now.lines[s.pen.row], s.pen.col
	if !s.pen.wrap {
		col--
	}
	if col > 0 && line[col].text == "" {
		col--
	}
	if col >= 0 && len(line[col].text)+len(mark) <= maxCellBytes {
		line[col].text += mark
	}
}

// split blanks a wide character of which only the half before col would stay.
func (s *Screen) split(line []cell, col int) {
	if col > 0 && col < len(line) && line[col].text == "" {
		line[col-1], line[col] = blank, blank
	}
}

func (s *Screen) lineFeed() {
	s.pen.wrap = false
	switch {
	case s.pen.row == s.bottom:
		s.scroll(s.top, s.bottom, 1)
	case s.pen.row < s.rows-1:
		s.pen.row++
	}
}

func (s *Screen) reverseLineFeed() {
	s.pen.wrap = false
	switch {
	case s.pen.row == s.top:
		s.scroll(s.top, s.bottom, -1)
	case s.pen.row > 0:
		s.pen.row--
	}
}

// scroll moves the rows from top to bottom up by n, or down when n is negative.
func (s *Screen) scroll(top, bottom, n int) {
	lines := s.now.lines[top : bottom+1]
	switch n = min(max(n, -len(lines)), len(lines)); {
	case n > 0:
		if s.now == &s.main && top == 0 {
			s.keep(lines[:n])
		}
		copy(lines, lines[n:])
		copy(lines[len(lines)-n:], s.empty(n))
	case n < 0:
		copy(lines[-n:], lines[:len(lines)+n])
		copy(lines[:-n], s.empty(-n))
	}
}

// keep remembers lines that leave the screen.
func (s *Screen) keep(lines [][]cell) {
	for _, line := range lines {
		s.scrolled = append(s.scrolled, lineText(line, func(cell) bool { return true }))
	}
	if over := len(s.scrolled) - maxScrolled; over > 0 {
		s.gone += over
		s.scrolled = append(s.scrolled[:0:0], s.scrolled[over:]...)
	}
}

// moveTo sets the pen, within the screen.
func (s *Screen) moveTo(row, col int) {
	s.pen.position = position{min(max(row, 0), s.rows-1), min(max(col, 0), s.cols-1)}
	s.pen.wrap = false
}

// clear blanks the columns from one to before another of a row.
func (s *Screen) clear(row, from, to int) {
	line := s.now.lines[row]
	from, to = min(max(from, 0), s.cols), min(max(to, 0), s.cols)
	s.split(line, from)
	s.split(line, to)
	for i := from; i < to; i++ {
		line[i] = blank
	}
}

// shift moves what is right of the pen by n columns, to the left when n is negative.
func (s *Screen) shift(n int) {
	line := s.now.lines[s.pen.row]
	rest := line[s.pen.col:]
	n = min(max(n, -len(rest)), len(rest))
	if n > 0 {
		s.split(line, s.cols-n) // half of it would leave at the edge
		copy(rest[n:], rest)
		s.clear(s.pen.row, s.pen.col, s.pen.col+n)
		return
	}
	copy(rest, rest[-n:])
	for i := s.cols + n; i < s.cols; i++ { // not with clear, which would take what has just moved there for half a character
		line[i] = blank
	}
}

// lineGraphics are the characters for lines and boxes that programs draw with letters.
var lineGraphics = map[byte]string{
	'`': "◆", 'a': "▒", 'f': "°", 'g': "±", 'j': "┘", 'k': "┐", 'l': "┌", 'm': "└", 'n': "┼", 'o': "⎺", 'p': "⎻", 'q': "─",
	'r': "⎼", 's': "⎽", 't': "├", 'u': "┤", 'v': "┴", 'w': "┬", 'x': "│", 'y': "≤", 'z': "≥", '{': "π", '|': "≠", '}': "£", '~': "·",
}
