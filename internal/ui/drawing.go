package ui

import (
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// Models draw boxes in code blocks and miscount the columns: a border that
// should be one line steps in and out, and whatever stands to the right of a
// short row slips with it. straighten puts such borders back in line.

// The ends a line character has.
const (
	endUp = 1 << iota
	endDown
	endLeft
	endRight
)

// lineEnds maps each line character to its ends.
var lineEnds = func() map[string]int {
	ends := map[string]int{}
	for chars, e := range map[string]int{
		"│┃║┆┇┊┋╎╏|": endUp | endDown,
		"─━═┄┅┈┉╌╍":  endLeft | endRight,
		"┌┏╔╭╒╓":     endDown | endRight,
		"┐┓╗╮╕╖":     endDown | endLeft,
		"└┗╚╰╘╙":     endUp | endRight,
		"┘┛╝╯╛╜":     endUp | endLeft,
		"├┣╠╞╟┝┠":    endUp | endDown | endRight,
		"┤┫╣╡╢┥┨":    endUp | endDown | endLeft,
		"┬┳╦╤╥┯┰":    endDown | endLeft | endRight,
		"┴┻╩╧╨┷┸":    endUp | endLeft | endRight,
		"┼╋╬╪╫┿╂+":   endUp | endDown | endLeft | endRight,
	} {
		for _, c := range chars {
			ends[string(c)] = e
		}
	}
	return ends
}()

const (
	arrowsDown = "▼▽↓v"
	arrowsUp   = "▲△↑^"

	// A border further than this from where its box has it is another line.
	maxBorderSlip = 8
	maxDrawingRow = 400
	maxDrawing    = 200
)

// glyph is one column of a drawing. The second column of a wide character is
// a glyph with no text. Glyphs are pointers, so a border can be followed while
// the row around it changes.
type glyph struct{ text string }

func (c *glyph) ends() int            { return lineEnds[c.text] }
func (c *glyph) in(chars string) bool { return c.text != "" && strings.Contains(chars, c.text) }
func (c *glyph) blank() bool          { return c.text == " " }

// pointsAside reports whether c is the head of an arrow to the left or right.
func (c *glyph) pointsAside() bool {
	r, _ := utf8.DecodeRuneInString(c.text)
	return r >= 0x25B6 && r <= 0x25BB || r >= 0x25C0 && r <= 0x25C5 || c.in("→>←<")
}

// flat reports whether c is a stretch of a horizontal line. ASCII drawings
// use characters for it that text uses too, so they count only between posts.
func (c *glyph) flat(ascii bool) bool {
	if ascii {
		return c.text == "-" || c.text == "="
	}
	return c.ends() == endLeft|endRight
}

type drawing struct {
	rows [][]*glyph
	// settled is, for each row, the column up to which it is in line.
	settled []int
}

// post is a vertical line of a box: its corner or junction in the box's top
// row, and the rows it goes through.
type post struct {
	top         int
	at          *glyph
	ascii, left bool
	inner       bool // a junction between the corners
	box         *box
}

type box struct {
	bottom int // 0 until its left side is in line
	lost   bool
}

// opensDrawing reports whether a code line has the top left corner of a box.
func opensDrawing(line string) bool {
	return strings.ContainsAny(line, "┌┏╔╭╒╓") || strings.Contains(line, "+--") || strings.Contains(line, "+==")
}

// drawingDepth is how many boxes a line opens less how many it closes.
func drawingDepth(line string) (n int) {
	for _, c := range line {
		switch lineEnds[string(c)] {
		case endDown | endRight:
			n++
		case endUp | endRight:
			n--
		}
	}
	return n
}

// straighten returns lines with the borders of their boxes in line, or lines
// itself when nothing gets better: a drawing is changed only when fewer of
// its lines end in nothing afterwards.
func straighten(lines []string) []string {
	if len(lines) < 3 || len(lines) > maxDrawing {
		return lines
	}
	d := drawing{settled: make([]int, len(lines))}
	for i, line := range lines {
		row := glyphsOf(line)
		if len(row) > maxDrawingRow {
			return lines
		}
		d.rows = append(d.rows, row)
		d.settled[i] = -1
	}
	before := d.looseEnds()
	if before == 0 {
		return lines
	}
	d.align()
	d.joinArrows()
	if d.looseEnds() >= before {
		return lines
	}
	out := make([]string, len(d.rows))
	for i, row := range d.rows {
		var b strings.Builder
		for _, c := range row {
			b.WriteString(c.text)
		}
		out[i] = strings.TrimRight(b.String(), " ")
	}
	return out
}

func glyphsOf(line string) []*glyph {
	var row []*glyph
	g := uniseg.NewGraphemes(line)
	for g.Next() {
		row = append(row, &glyph{text: g.Str()})
		for range uniseg.StringWidth(g.Str()) - 1 {
			row = append(row, &glyph{})
		}
	}
	return row
}

func (d *drawing) glyph(r, x int) *glyph {
	if r < 0 || r >= len(d.rows) || x < 0 || x >= len(d.rows[r]) {
		return &glyph{text: " "}
	}
	return d.rows[r][x]
}

func (d *drawing) column(r int, at *glyph) int {
	for x, c := range d.rows[r] {
		if c == at {
			return x
		}
	}
	return -1
}

// looseEnds counts the vertical ends of lines and arrows that meet nothing.
func (d *drawing) looseEnds() (n int) {
	for r, row := range d.rows {
		for x, c := range row {
			if c.text == "+" {
				continue
			}
			above, below := d.glyph(r-1, x), d.glyph(r+1, x)
			if (c.ends()&endUp != 0 || isArrow(c, arrowsDown)) && above.ends()&endDown == 0 && !above.in(arrowsUp) {
				n++
			}
			if (c.ends()&endDown != 0 || isArrow(c, arrowsUp)) && below.ends()&endUp == 0 && !below.in(arrowsDown) {
				n++
			}
		}
	}
	return n
}

// isArrow leaves out the arrows that are letters and signs in text.
func isArrow(c *glyph, arrows string) bool {
	return c.in(arrows) && c.text != "v" && c.text != "^" && c.text != "↓" && c.text != "↑"
}

// align goes through the posts from left to right, since a border that moves
// takes the rest of its row along.
func (d *drawing) align() {
	posts := d.posts()
	for len(posts) > 0 {
		first, firstX := -1, 0
		var where map[int]int
		for i, p := range posts {
			w := d.trace(p)
			if w == nil {
				continue
			}
			x := w[p.top]
			for _, at := range w {
				x = min(x, at)
			}
			if first < 0 || x < firstX {
				first, firstX, where = i, x, w
			}
		}
		if first < 0 {
			return
		}
		d.line(posts[first], where)
		posts = append(posts[:first], posts[first+1:]...)
	}
}

// posts finds the top edges of boxes and the vertical lines that hang on them.
func (d *drawing) posts() []*post {
	var all []*post
	for r, row := range d.rows {
		for x := 0; x < len(row); x++ {
			ascii := row[x].text == "+"
			if !ascii && row[x].ends() != endDown|endRight {
				continue
			}
			tops := topEdge(row[x:], ascii)
			if tops == nil {
				continue
			}
			b := &box{}
			for i, at := range tops {
				all = append(all, &post{top: r, at: at, ascii: ascii, left: i == 0, inner: i > 0 && i < len(tops)-1, box: b})
			}
			x = d.column(r, tops[len(tops)-1])
		}
	}
	return all
}

// topEdge returns the corners and junctions of the top edge that row starts
// with, nil when it is none. A title may interrupt the edge.
func topEdge(row []*glyph, ascii bool) []*glyph {
	if len(row) < 3 || !row[1].flat(ascii) {
		return nil
	}
	tops := row[:1:1]
	for _, c := range row[1:] {
		switch e := c.ends(); {
		case ascii && c.text == "+":
			tops = append(tops, c)
		case ascii && !c.flat(true):
			return closedEdge(tops)
		case ascii:
		case e == endDown|endLeft:
			return append(tops, c)
		case e&(endDown|endLeft|endRight) == endDown|endLeft|endRight: // also where a line comes in from above
			tops = append(tops, c)
		case e&endUp != 0 && e&endDown != 0, e == endDown|endRight:
			return nil
		}
	}
	if ascii {
		return closedEdge(tops)
	}
	return nil
}

func closedEdge(tops []*glyph) []*glyph {
	if len(tops) < 2 {
		return nil
	}
	return tops
}

// trace finds the column of p in each row it goes through; rows where it is
// not to be found are left out. It is nil while p cannot be followed yet.
func (d *drawing) trace(p *post) map[int]int {
	x := d.column(p.top, p.at)
	if p.box.lost || x < 0 || !p.left && p.box.bottom == 0 {
		return nil
	}
	where := map[int]int{p.top: x}
	if !p.left {
		for r := p.top + 1; r <= p.box.bottom; r++ {
			if at := d.near(r, x, p, r == p.box.bottom); at >= 0 {
				where[r] = at
			} else if p.inner { // no column of a table, but where a line meets the frame
				return map[int]int{p.top: x}
			}
		}
		return where
	}
	last := 0
	for r := p.top + 1; r < len(d.rows); r++ {
		at := d.near(r, x, p, false)
		if at >= 0 {
			where[r] = at
			last = r
			continue
		}
		if !p.ascii {
			if at = d.near(r, x, p, true); at >= 0 {
				where[r] = at
				p.box.bottom = r
				return where
			}
		}
		break
	}
	if p.ascii && last > p.top+1 {
		p.box.bottom = last
		return where
	}
	p.box.lost = true
	return nil
}

// near returns the column of the vertical line in row r closest to x, or of
// the end of one when last is set; -1 when there is none.
func (d *drawing) near(r, x int, p *post, last bool) int {
	best, slip := -1, maxBorderSlip+1
	if p.left || p.inner {
		slip = maxBorderSlip/2 + 1
	}
	for at := max(d.settled[r]+1, x-slip+1); at < x+slip && at < len(d.rows[r]); at++ {
		c := d.rows[r][at]
		e := c.ends()
		ok := e&endUp != 0 && e&endDown != 0
		if p.ascii {
			ok = c.text == "|" || c.text == "+"
		} else if c.text == "|" || c.text == "+" {
			ok = false
		} else if last {
			ok = e&endUp != 0 && e&endDown == 0
		}
		if away := max(at-x, x-at); ok && away < slip {
			best, slip = at, away
		}
	}
	return best
}

// line moves post p to one column in all its rows: the one most rows have, or
// the first one with room for the text of every row.
func (d *drawing) line(p *post, where map[int]int) {
	votes := map[int]int{}
	for _, x := range where {
		votes[x]++
	}
	to := where[p.top]
	for x, n := range votes {
		if n > votes[to] || n == votes[to] && x > to && to != where[p.top] {
			to = x
		}
	}
	for r, x := range where {
		to = max(to, x-d.room(r, x, p.ascii))
	}
	for r, x := range where {
		d.move(r, x, to, p.ascii)
		d.settled[r] = to
	}
}

// joint returns the column before which the row gives or takes room for the
// line at x: before the head of an arrow that points at it.
func (d *drawing) joint(r, x int, ascii bool) int {
	if x >= 2 && d.rows[r][x-1].pointsAside() && d.rows[r][x-2].flat(ascii) {
		return x - 1
	}
	return x
}

// room is how far the line at x can go to the left without taking text away.
func (d *drawing) room(r, x int, ascii bool) int {
	x = d.joint(r, x, ascii)
	n := 0
	for at := x - 1; at > d.settled[r]; at-- {
		c := d.rows[r][at]
		if c.text != d.rows[r][x-1].text || !c.blank() && !c.flat(ascii) {
			break
		}
		n++
	}
	return max(0, n-1)
}

func (d *drawing) move(r, from, to int, ascii bool) {
	x, row := d.joint(r, from, ascii), d.rows[r]
	if to < from {
		d.rows[r] = append(row[:x-(from-to):x-(from-to)], row[x:]...)
		return
	}
	fill := " "
	if x > 0 && row[x-1].flat(ascii) {
		fill = row[x-1].text
	}
	wider := append([]*glyph{}, row[:x]...)
	for range to - from {
		wider = append(wider, &glyph{text: fill})
	}
	d.rows[r] = append(wider, row[x:]...)
}

// joinArrows puts an arrow or a free line that misses the line above it by a
// column or two under it, and leaves the rest of the row where it is.
func (d *drawing) joinArrows() {
	for r := 1; r < len(d.rows); r++ {
		for x := 0; x < len(d.rows[r]); x++ {
			c := d.rows[r][x]
			if !isArrow(c, arrowsDown) && c.ends() != endUp|endDown || d.glyph(r-1, x).ends()&endDown != 0 {
				continue
			}
			for _, by := range []int{1, -1, 2, -2} {
				if d.glyph(r-1, x+by).ends()&endDown != 0 && d.slide(r, x, by) {
					x = max(x, x+by)
					break
				}
			}
		}
	}
}

// slide moves the cell at x by some columns over blank ones.
func (d *drawing) slide(r, x, by int) bool {
	step := 1
	if by < 0 {
		step = -1
	}
	for at := x + step; at != x+by+step; at += step {
		if at < 0 || !d.glyph(r, at).blank() {
			return false
		}
	}
	for len(d.rows[r]) <= x+by {
		d.rows[r] = append(d.rows[r], &glyph{text: " "})
	}
	row := d.rows[r]
	row[x], row[x+by] = row[x+by], row[x]
	if by > 0 && x > 0 && row[x-1].flat(false) { // it was the end of an arrow
		for at := x; at < x+by; at++ {
			row[at].text = row[x-1].text
		}
	}
	return true
}

// flushDrawing prints what the code block has held back: as what it describes when it can be
// drawn, else as it was written.
func (m *markdownStream) flushDrawing() error {
	lines := m.drawing
	m.drawing, m.drawingOpen = nil, 0
	if m.codeLang == chartLang {
		if c, err := parseChart(lines); err == nil {
			return m.emitPlot(func(m *markdownStream) error { return m.drawChart(c) })
		}
	}
	if m.codeLang == mermaidLang {
		return m.emitBlock(func(m *markdownStream) error {
			if rows, err := drawMermaid(lines, m.styles, m.graphicWidth()); err == nil {
				return m.emitRows(rows)
			}
			return m.emitCodeLines(lines) // the source, which has no boxes to make straight
		})
	}
	if m.codeLang == plotLang && m.plots() {
		if p, err := parsePlot(lines); err == nil {
			return m.emitPlot(func(m *markdownStream) error { return m.drawPlot(p) })
		}
	}
	return m.emitCodeLines(straighten(lines)) // a drawing of the model itself
}

func (m *markdownStream) emitCodeLines(lines []string) error {
	for _, line := range lines {
		if err := m.emitCodeLine(line); err != nil {
			return err
		}
	}
	return nil
}

// emitRows prints rows that are ready to be shown.
func (m *markdownStream) emitRows(rows []string) error {
	for _, row := range rows {
		if err := m.emitCodeRow(row); err != nil {
			return err
		}
	}
	return nil
}
