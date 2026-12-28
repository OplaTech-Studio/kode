package ui

import (
	"strings"

	"github.com/rivo/uniseg"
)

// diagramCell is a cell of a diagram: text, or the ends of the lines through it.
type diagramCell struct {
	text   string
	ends   int
	dashed bool
	tint   int  // a series color, from 1; 0 for a line
	taken  bool // the second cell of a wide character
}

type diagramCanvas struct {
	w, h  int
	cells []diagramCell
}

func newDiagram(w, h int) *diagramCanvas {
	return &diagramCanvas{w: w, h: h, cells: make([]diagramCell, w*h)}
}

func (c *diagramCanvas) at(x, y int) *diagramCell {
	if x < 0 || y < 0 || x >= c.w || y >= c.h {
		return &diagramCell{}
	}
	return &c.cells[y*c.w+x]
}

// line draws from one cell to another in the same row or column.
func (c *diagramCanvas) line(x0, y0, x1, y1 int, dashed bool) {
	dx, dy := sign(x1-x0), sign(y1-y0)
	for x, y := x0, y0; x != x1 || y != y1; x, y = x+dx, y+dy {
		a, b := c.at(x, y), c.at(x+dx, y+dy)
		switch {
		case dx > 0:
			a.ends, b.ends = a.ends|endRight, b.ends|endLeft
		case dx < 0:
			a.ends, b.ends = a.ends|endLeft, b.ends|endRight
		case dy > 0:
			a.ends, b.ends = a.ends|endDown, b.ends|endUp
		default:
			a.ends, b.ends = a.ends|endUp, b.ends|endDown
		}
		a.dashed, b.dashed = dashed, dashed
	}
}

func sign(v int) int { return min(1, max(-1, v)) }

// text writes s from x on, over what is there.
func (c *diagramCanvas) text(x, y int, s string, tint int) {
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		*c.at(x, y) = diagramCell{text: g.Str(), tint: tint}
		for range uniseg.StringWidth(g.Str()) - 1 {
			x++
			*c.at(x, y) = diagramCell{taken: true}
		}
		x++
	}
}

// box draws a frame with its corners and sides as in "┌─┐│└┘".
func (c *diagramCanvas) box(x, y, w, h int, frame string, tint int) {
	f := []rune(frame)
	side := strings.Repeat(string(f[1]), w-2)
	c.text(x, y, string(f[0])+side+string(f[2]), tint)
	for r := y + 1; r < y+h-1; r++ {
		c.text(x, r, string(f[3])+strings.Repeat(" ", w-2)+string(f[3]), tint)
	}
	c.text(x, y+h-1, string(f[4])+side+string(f[5]), tint)
}

// linePieces are the characters for the ends of a line, with round corners.
var linePieces = func() (out [16]string) {
	for _, s := range []string{"│", "─", "╭", "╮", "╰", "╯", "├", "┤", "┬", "┴", "┼"} {
		out[lineEnds[s]] = s
	}
	out[endUp], out[endDown], out[endLeft], out[endRight] = "│", "│", "─", "─"
	return out
}()

// rows writes the diagram as text.
func (c *diagramCanvas) rows(st Styles) []string {
	var out []string
	for y := range c.h {
		var b, run strings.Builder
		tint := 0
		flush := func() {
			switch {
			case run.Len() == 0:
			case tint == 0:
				b.WriteString(st.Dim(run.String()))
			case tint < 0:
				b.WriteString(run.String())
			default:
				b.WriteString(chartTint(st, tint-1, run.String()))
			}
			run.Reset()
		}
		for x := range c.w {
			cell := c.at(x, y)
			if cell.taken {
				continue
			}
			s, t := cell.text, cell.tint
			if s == "" {
				if s, t = linePieces[cell.ends], 0; cell.dashed && s == "│" {
					s = "┊"
				} else if cell.dashed && s == "─" {
					s = "┄"
				}
			}
			if s == "" {
				s, t = " ", tint // a blank has no color of its own
			}
			if t != tint {
				flush()
				tint = t
			}
			run.WriteString(s)
		}
		line := strings.TrimRight(run.String(), " ")
		run.Reset()
		run.WriteString(line)
		flush()
		out = append(out, b.String())
	}
	return out
}

// canvas is the size of the diagram in cells.
func (l *flowLayout) canvas() (w, h int) {
	last := len(l.layers) - 1
	w, h = l.size, l.starts[last]+l.deep[last]
	if l.across {
		w, h = h, w
	}
	return w, h
}

// tint is the color of a node: that of its subgraph, or of its shape.
func (l *flowLayout) tint(n *flowNode) int {
	switch {
	case len(l.groups) > 0 && n.group > 0:
		return (n.group-1)%maxChartSeries + 1
	case len(l.groups) > 0:
		return 0
	}
	return map[flowShape]int{flowBox: 1, flowRound: 3, flowDot: 3, flowChoice: 2}[n.shape]
}

func (l *flowLayout) paint(st Styles, width int) []string {
	c := newDiagram(l.canvas())
	for i, spans := range l.spans {
		for _, s := range spans {
			l.paintSpan(c, i, s)
		}
	}
	for i, layer := range l.layers {
		for _, n := range layer {
			l.paintNode(c, i, n)
		}
	}
	for i, spans := range l.spans {
		for _, s := range spans {
			l.paintEnds(c, i, s)
		}
	}
	rows := c.rows(st)
	if len(l.groups) > 0 {
		var names []string
		for i, name := range l.groups {
			names = append(names, chartTint(st, i%maxChartSeries, "■")+" "+name)
		}
		rows = append(rows, "")
		rows = append(rows, clipStyled(strings.Join(names, "   "), width))
	}
	return rows
}

// cell turns a place along and over the layers into a column and a row.
func (l *flowLayout) cell(along, over int) (x, y int) {
	if l.across {
		return over, along
	}
	return along, over
}

func (l *flowLayout) paintSpan(c *diagramCanvas, i int, s *flowSpan) {
	from, turn, to := l.starts[i], l.starts[i]+l.deep[i]+l.tracks[i][s], l.starts[i+1]-1
	if !s.a.bend {
		from += s.a.over
	}
	leg := func(a0, o0, a1, o1 int) {
		x0, y0 := l.cell(a0, o0)
		x1, y1 := l.cell(a1, o1)
		c.line(x0, y0, x1, y1, s.edge.dashed)
	}
	if s.pa == s.pb {
		leg(s.pa, from, s.pb, to)
	} else {
		leg(s.pa, from, s.pa, turn)
		leg(s.pa, turn, s.pb, turn)
		leg(s.pb, turn, s.pb, to)
	}
	if s.b.bend { // on to where the next part begins
		leg(s.pb, to, s.pb, l.starts[i+1])
	}
	if !s.a.bend { // it touches the box also where it turns at once
		x, y := l.cell(s.pa, from)
		c.at(x, y).ends |= map[bool]int{false: endUp, true: endLeft}[l.across]
	}
}

func (l *flowLayout) paintNode(c *diagramCanvas, i int, n *flowNode) {
	x, y := l.cell(n.at, l.starts[i])
	w, h := n.along, n.over
	if l.across {
		w, h = h, w
	}
	switch {
	case n.label && l.across:
		c.text(x+1+(l.deep[i]-n.over)/2, y, n.text, -1)
		return
	case n.label:
		c.text(x, y+(l.deep[i]-1)/2, n.text, -1)
		return
	case n.bend:
		return
	case n.shape == flowDot:
		c.text(x, y, n.text, l.tint(n))
		return
	}
	frame := map[flowShape]string{flowBox: "┌─┐│└┘", flowRound: "╭─╮│╰╯", flowChoice: "╔═╗║╚╝"}[n.shape]
	c.box(x, y, w, h, frame, l.tint(n))
	for j, line := range n.lines {
		line = strings.TrimSpace(line)
		c.text(x+(w-uniseg.StringWidth(line)+1)/2, y+1+(h-2-len(n.lines))/2+j, line, -1)
	}
}

// paintEnds draws the arrows, and the joints on the boxes that lines leave.
func (l *flowLayout) paintEnds(c *diagramCanvas, i int, s *flowSpan) {
	down, up := "▼", "▲"
	if l.across {
		down, up = "►", "◄"
	}
	if s.head && !s.b.bend {
		x, y := l.cell(s.pb, l.starts[i+1]-1)
		c.text(x, y, down, 0)
	} else if !s.b.bend && s.b.shape != flowDot { // without an arrow the line goes to the box
		x, y := l.cell(s.pb, l.starts[i+1])
		c.text(x, y, l.joint(s.b, "┴╧┤╢"), l.tint(s.b))
	}
	if s.a.bend || s.a.shape == flowDot {
		return
	}
	x, y := l.cell(s.pa, l.starts[i]+s.a.over)
	if s.tail {
		c.text(x, y, up, 0)
		return
	}
	x, y = l.cell(s.pa, l.starts[i]+s.a.over-1)
	c.text(x, y, l.joint(s.a, "┬╤├╟"), l.tint(s.a))
}

// joint picks the character for a line on the side of n: for a single and for a double
// frame from top to bottom, then both from left to right.
func (l *flowLayout) joint(n *flowNode, all string) string {
	i := 0
	if n.shape == flowChoice {
		i++
	}
	if l.across {
		i += 2
	}
	return string([]rune(all)[i])
}
