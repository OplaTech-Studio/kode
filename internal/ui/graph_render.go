package ui

import (
	"cmp"
	"math"
	"slices"
	"unicode/utf8"
)

// graphStyle names one look of a frame cell; graphSGR holds its SGR
// parameters. Under NO_COLOR every cell is drawn unstyled and depth shows
// through the marks instead: hollow for far nodes, sparser dots for far
// lines.
type graphStyle uint8

const (
	gsNone graphStyle = iota
	gsEdgeFar
	gsEdgeMid
	gsEdgeNear
	gsEdgeOld
	gsEdgeHi
	gsLabelFar
	gsLabelFocus
	gsLabelSel
	gsEdgeLabel
	gsEdgeLabelOld
	gsNodeDim
	gsFocus
	gsTimeStart
	gsTimeEnd
	gsNode // first of graphGroupStyles x 3 depth levels
)

// graphGroupStyles is how many groups get their own colour and mark before
// they repeat.
const graphGroupStyles = 6

// Mid-tone 256-colour palette entries, readable on dark and light
// backgrounds; depth adds bold (near) or dim (far).
var (
	graphGroupColors = [graphGroupStyles]string{"38;5;32", "38;5;169", "38;5;35", "38;5;172", "38;5;99", "38;5;136"}
	graphGlyphs      = [4]rune{'●', '◆', '■', '▲'}
	graphHollow      = [4]rune{'○', '◇', '□', '△'}
	graphSGR         = buildGraphSGR()
)

const graphFocusGlyph = '◉'

// graphFocusSGR is the style of what the keyboard is on: an edge or a label
// under it, and the focus itself.
const graphFocusSGR = "1;38;5;37"

func buildGraphSGR() []string {
	t := make([]string, int(gsNode)+graphGroupStyles*3)
	t[gsEdgeFar] = "2;38;5;244"
	t[gsEdgeMid] = "38;5;244"
	t[gsEdgeNear] = "1;38;5;244"
	t[gsEdgeOld] = "2;38;5;131"
	t[gsEdgeHi] = graphFocusSGR
	t[gsLabelFar] = "2"
	t[gsLabelFocus] = graphFocusSGR
	t[gsLabelSel] = "1;4;38;5;37"
	t[gsEdgeLabel] = "3;38;5;244"
	t[gsEdgeLabelOld] = "2;9;38;5;244"
	t[gsNodeDim] = "2;38;5;244"
	t[gsFocus] = graphFocusSGR
	t[gsTimeStart] = "38;5;35"
	t[gsTimeEnd] = "38;5;131"
	for g, c := range graphGroupColors {
		t[groupStyle(g, 0)] = "2;" + c
		t[groupStyle(g, 1)] = c
		t[groupStyle(g, 2)] = "1;" + c
	}
	for i, s := range t {
		if s != "" {
			t[i] = "\x1b[" + s + "m"
		}
	}
	return t
}

// groupStyle is the style of a group's node at a depth level (0 far, 2 near).
func groupStyle(group, level int) graphStyle {
	g := ((group % graphGroupStyles) + graphGroupStyles) % graphGroupStyles
	return gsNode + graphStyle(g*3+level)
}

func groupGlyph(group int, hollow bool) rune {
	g := ((group % len(graphGlyphs)) + len(graphGlyphs)) % len(graphGlyphs)
	if hollow {
		return graphHollow[g]
	}
	return graphGlyphs[g]
}

// brailleBit maps a dot's row (0-3) and column (0-1) inside its cell to its
// bit in the U+2800 block.
var brailleBit = [4][2]uint8{{0x01, 0x08}, {0x02, 0x10}, {0x04, 0x20}, {0x40, 0x80}}

// Cell occupancy flags.
const (
	occMark  uint8 = 1 << iota // a node mark or its disc
	occLabel                   // label text
	occCont                    // right half of a wide label cluster
)

// Braille dot colour priorities: a cell takes the colour of the strongest
// thing drawn through it, the nearest among equals.
const (
	prioOld uint8 = (iota + 1) << 2
	prioCurrent
	prioHighlight
	prioNode
)

type graphCell struct {
	text   string // label cluster
	glyph  rune   // node mark
	style  graphStyle
	dots   uint8
	dprio  uint8
	dstyle graphStyle
	occ    uint8
}

// graphPoint is a node placed on the dot grid.
type graphPoint struct {
	x, y   int
	fx, fy float64 // the same, not rounded
	z      float64 // larger is nearer
	level  int     // 0 far, 1 middle, 2 near
	halo   int     // disc radius in dots, 0 for none
	shown  bool
}

// graphSpan is a placed label, kept for tests.
type graphSpan struct {
	row, col, w int
	node        int32 // -1 for an edge label
}

// GraphFrameOptions sizes a frame and names the node to bring forward.
type GraphFrameOptions struct {
	Width, Height int
	// Focus is always labelled and drawn in the accent colour; in the 2D
	// explorer it is the selected neighbour (the centre is always labelled).
	Focus string
	// MaxLabel caps label width in columns; 0 means 18.
	MaxLabel int
}

const defaultGraphLabel = 18

// GraphFrame is a rendered frame: Lines are exactly Width columns each, and
// NodeAt maps a cell back to the node drawn there.
type GraphFrame struct {
	Lines []string
	// picture is what the terminal has to get before Lines show it.
	picture string
	w, h    int
	hit     []int32
	nodes   []GraphNode
}

// NodeAt returns the ID of the node whose mark, disc or label covers the
// cell at col, row (0-based).
func (f *GraphFrame) NodeAt(col, row int) (string, bool) {
	if col < 0 || row < 0 || col >= f.w || row >= f.h {
		return "", false
	}
	i := f.hit[row*f.w+col]
	if i < 0 {
		return "", false
	}
	return f.nodes[i].ID, true
}

// GraphRenderer draws graph frames, reusing its buffers between frames. The
// returned frame belongs to the renderer and is valid until the next render.
type GraphRenderer struct {
	pictures bool // draw a picture in place of characters
	noColor  bool
	w, h     int
	cells    []graphCell
	pts      []graphPoint
	order    []int32
	spans    []graphSpan
	buf      []byte
	ends     []int
	frame    GraphFrame
}

// NewGraphRenderer returns a renderer that styles with st (plain under
// NO_COLOR).
func NewGraphRenderer(st Styles) *GraphRenderer {
	return &GraphRenderer{noColor: st.NoColor()}
}

// begin sizes and clears the buffers; it reports false for an empty frame.
func (r *GraphRenderer) begin(opt GraphFrameOptions, nodes []GraphNode) bool {
	w, h := max(opt.Width, 0), max(opt.Height, 0)
	if w == 0 || h == 0 {
		w, h = 0, 0
	}
	r.w, r.h = w, h
	r.cells = graphResize(r.cells, w*h)
	clear(r.cells)
	r.frame.hit = graphResize(r.frame.hit, w*h)
	for i := range r.frame.hit {
		r.frame.hit[i] = -1
	}
	r.pts = graphResize(r.pts, len(nodes))
	clear(r.pts)
	r.spans = r.spans[:0]
	r.frame.w, r.frame.h, r.frame.nodes = w, h, nodes
	r.frame.Lines = r.frame.Lines[:0]
	return w > 0
}

func graphResize[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n)
	}
	return s[:n]
}

// Render3D draws the layout through the camera.
func (r *GraphRenderer) Render3D(l *Layout, cam Camera, opt GraphFrameOptions) *GraphFrame {
	d := l.d
	if !r.begin(opt, d.nodes) {
		return &r.frame
	}
	dw, dh := float64(r.w*2), float64(r.h*4)
	sinY, cosY := math.Sincos(cam.yaw)
	sinP, cosP := math.Sincos(cam.pitch)
	if cam.zoom == 0 {
		cam.zoom = 1
	}
	for i, p := range l.unit {
		x, y, z := cam.project(p, dw, dh, sinY, cosY, sinP, cosP)
		level := 1
		switch {
		case z > 1.0/3:
			level = 2
		case z < -1.0/3:
			level = 0
		}
		r.pts[i] = graphPoint{x: int(math.Floor(x)), y: int(math.Floor(y)), fx: x, fy: y, z: z, level: level, shown: true}
	}
	r.drawScene(d, d.refs, nil, d.nodeIndex(opt.Focus), -1, opt)
	return &r.frame
}

// drawScene draws edges, node marks and labels over the placed points, then
// writes the lines. focus and sel are node indices or -1; edgeLabels, when
// set, holds a label per ref.
func (r *GraphRenderer) drawScene(d *graphData, refs []graphEdgeRef, edgeLabels []graphLabel, focus, sel int32, opt GraphFrameOptions) {
	maxLabel := opt.MaxLabel
	if maxLabel <= 0 {
		maxLabel = defaultGraphLabel
	}
	for _, ref := range refs {
		r.drawEdge(d, ref)
	}
	r.order = r.order[:0]
	for i := range r.pts {
		if r.pts[i].shown {
			r.pts[i].halo = haloRadius(d.nodes[i], d.maxWeight)
			r.order = append(r.order, int32(i))
		}
	}
	// Far to near, so nearer marks cover farther ones.
	slices.SortFunc(r.order, func(a, b int32) int {
		if c := cmp.Compare(r.pts[a].z, r.pts[b].z); c != 0 {
			return c
		}
		return int(a - b)
	})
	for _, i := range r.order {
		r.drawHalo(d, i)
	}
	for _, i := range r.order {
		r.drawMark(d, i, i == focus || i == sel)
	}
	// Labels: the focus first, then by weight, faded nodes last.
	slices.SortFunc(r.order, func(a, b int32) int {
		if c := labelRank(d, a, focus, sel) - labelRank(d, b, focus, sel); c != 0 {
			return c
		}
		if c := d.nodes[b].Weight - d.nodes[a].Weight; c != 0 {
			return c
		}
		return int(a - b)
	})
	named := 0
	for _, i := range r.order {
		// The picture shows by itself where the far ones are.
		if r.asPicture() && i != focus && i != sel && named >= r.w*r.h/cellsPerLabel && d.nodes[i].Weight < 4 {
			continue
		}
		named++
		r.placeNodeLabel(d, i, focus, sel, maxLabel)
	}
	for k, ref := range refs {
		if k < len(edgeLabels) && edgeLabels[k].width > 0 {
			r.placeEdgeLabel(d, ref, edgeLabels[k], min(maxLabel, 16))
		}
	}
	if r.asPicture() {
		r.drawPicture(d, refs, focus)
		r.pictureCells()
		return
	}
	r.emit()
}

func labelRank(d *graphData, i, focus, sel int32) int {
	switch {
	case i == focus:
		return 0
	case i == sel:
		return 1
	case d.nodes[i].Dim:
		return 3
	}
	return 2
}

// haloRadius is the radius in dots of the disc drawn around one of the
// heaviest nodes, or 0.
func haloRadius(n GraphNode, maxWeight int) int {
	switch {
	case n.Dim || maxWeight < 4 || n.Weight*2 < maxWeight:
		return 0
	case n.Weight*4 >= maxWeight*3:
		return 3
	}
	return 2
}

func (r *GraphRenderer) drawEdge(d *graphData, ref graphEdgeRef) {
	pa, pb := r.pts[ref.a], r.pts[ref.b]
	e := d.edges[ref.e]
	level := min(pa.level, pb.level)
	if d.nodes[ref.a].Dim || d.nodes[ref.b].Dim {
		level = 0
	}
	every := 1
	var prio uint8
	var st graphStyle
	switch {
	case e.Highlight:
		prio, st = prioHighlight, gsEdgeHi
	case !e.Current:
		prio, st, every = prioOld, gsEdgeOld, 3
	default:
		prio, st = prioCurrent, gsEdgeFar+graphStyle(level)
		if r.noColor && level == 0 {
			every = 2
		}
	}
	r.line(pa.x, pa.y, pb.x, pb.y, every, prio|uint8(level), st)
}

// line draws a Bresenham line on the dot grid, every n-th dot only.
func (r *GraphRenderer) line(x0, y0, x1, y1, every int, prio uint8, st graphStyle) {
	dw, dh := r.w*2, r.h*4
	if (x0 < 0 && x1 < 0) || (y0 < 0 && y1 < 0) || (x0 >= dw && x1 >= dw) || (y0 >= dh && y1 >= dh) {
		return
	}
	// ponytail: no clipping, an edge leaving the frame is walked to its end;
	// zoom is capped at 8x, which bounds the walk.
	dx, dy := graphAbs(x1-x0), -graphAbs(y1-y0)
	sx, sy := 1, 1
	if x0 > x1 {
		sx = -1
	}
	if y0 > y1 {
		sy = -1
	}
	err := dx + dy
	for i := 0; ; i++ {
		if i%every == 0 {
			r.dot(x0, y0, prio, st)
		}
		if x0 == x1 && y0 == y1 {
			return
		}
		e2 := 2 * err
		if e2 >= dy {
			err += dy
			x0 += sx
		}
		if e2 <= dx {
			err += dx
			y0 += sy
		}
	}
}

func graphAbs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func (r *GraphRenderer) dot(x, y int, prio uint8, st graphStyle) {
	if x < 0 || y < 0 || x >= r.w*2 || y >= r.h*4 {
		return
	}
	c := &r.cells[(y>>2)*r.w+x>>1]
	c.dots |= brailleBit[y&3][x&1]
	if prio >= c.dprio {
		c.dprio, c.dstyle = prio, st
	}
}

// nodeStyle is the colour of node i's mark.
func (r *GraphRenderer) nodeStyle(d *graphData, i int32, focused bool) graphStyle {
	switch {
	case focused:
		return gsFocus
	case d.nodes[i].Dim:
		return gsNodeDim
	}
	return groupStyle(d.nodes[i].Group, r.pts[i].level)
}

func (r *GraphRenderer) drawHalo(d *graphData, i int32) {
	p := r.pts[i]
	rad := p.halo
	if rad == 0 {
		return
	}
	st := r.nodeStyle(d, i, false)
	for dy := -rad; dy <= rad; dy++ {
		for dx := -rad; dx <= rad; dx++ {
			if dx*dx+dy*dy > rad*rad+rad/2 {
				continue
			}
			x, y := p.x+dx, p.y+dy
			if x < 0 || y < 0 || x >= r.w*2 || y >= r.h*4 {
				continue
			}
			r.dot(x, y, prioNode|uint8(p.level), st)
			ci := (y>>2)*r.w + x>>1
			r.cells[ci].occ |= occMark
			r.frame.hit[ci] = i
		}
	}
}

func (r *GraphRenderer) drawMark(d *graphData, i int32, focused bool) {
	p := r.pts[i]
	col, row := p.x>>1, p.y>>2
	if p.x < 0 || p.y < 0 || col >= r.w || row >= r.h {
		return
	}
	n := d.nodes[i]
	g := groupGlyph(n.Group, n.Dim || (r.noColor && p.level == 0))
	if focused {
		g = graphFocusGlyph
	}
	c := &r.cells[row*r.w+col]
	c.glyph, c.style = g, r.nodeStyle(d, i, focused)
	c.occ |= occMark
	r.frame.hit[row*r.w+col] = i
}

// markExtent is how many cells a node's disc reaches past its mark cell,
// sideways and up or down.
func markExtent(halo int) (ex, ey int) {
	if halo == 0 {
		return 0, 0
	}
	return (halo + 1) / 2, (halo + 3) / 4
}

func (r *GraphRenderer) placeNodeLabel(d *graphData, i, focus, sel int32, maxLabel int) {
	p := r.pts[i]
	col, row := p.x>>1, p.y>>2
	if p.x < 0 || p.y < 0 || col >= r.w || row >= r.h {
		return
	}
	lab := d.labels[i]
	st := gsNone
	switch {
	case i == focus:
		st = gsLabelFocus
	case i == sel:
		st = gsLabelSel
	case d.nodes[i].Dim || p.level == 0:
		st = gsLabelFar
	}
	ex, ey := markExtent(p.halo)
	forced := i == focus || i == sel
	for cols := maxLabel; cols >= 2; cols-- {
		end, w, ell := cutLabel(lab, d.clusters, cols)
		if w == 0 {
			return
		}
		cands := [8][2]int{
			{col + ex + 2, row},
			{col - ex - 1 - w, row},
			{col + 1, row - ey - 1},
			{col + 1, row + ey + 1},
			{col - w, row - ey - 1},
			{col - w, row + ey + 1},
			{col - w/2, row - ey - 1},
			{col - w/2, row + ey + 1},
		}
		for _, c := range cands {
			if r.fits(c[1], c[0], w) {
				r.putLabel(d, lab, end, ell, graphSpan{row: c[1], col: c[0], w: w, node: i}, st)
				return
			}
		}
		if !forced {
			return
		}
		if cols > w {
			cols = w // the next try is one column shorter than this one
		}
	}
}

// fits reports whether w cells from col on row are free of marks and
// labels, with a blank cell between this label and any other.
func (r *GraphRenderer) fits(row, col, w int) bool {
	if row < 0 || row >= r.h || col < 0 || col+w > r.w {
		return false
	}
	base := row * r.w
	for x := col; x < col+w; x++ {
		if r.cells[base+x].occ != 0 {
			return false
		}
	}
	if col > 0 && r.cells[base+col-1].occ&occLabel != 0 {
		return false
	}
	return col+w >= r.w || r.cells[base+col+w].occ&occLabel == 0
}

func (r *GraphRenderer) putLabel(d *graphData, lab graphLabel, end int32, ellipsis bool, at graphSpan, st graphStyle) {
	base := at.row * r.w
	x := at.col
	node := at.node
	for k := lab.c0; k < end; k++ {
		cl := d.clusters[k]
		c := &r.cells[base+x]
		c.text, c.glyph, c.style = lab.text[cl.start:cl.end], 0, st
		c.occ |= occLabel
		if node >= 0 {
			r.frame.hit[base+x] = node
		}
		x++
		if cl.w == 2 {
			r.cells[base+x].occ |= occLabel | occCont
			if node >= 0 {
				r.frame.hit[base+x] = node
			}
			x++
		}
	}
	if ellipsis {
		c := &r.cells[base+x]
		c.text, c.glyph, c.style = "…", 0, st
		c.occ |= occLabel
		if node >= 0 {
			r.frame.hit[base+x] = node
		}
	}
	r.spans = append(r.spans, at)
}

// placeEdgeLabel writes an edge's relation centred on the middle of its
// line, or just above or below it, when there is room.
func (r *GraphRenderer) placeEdgeLabel(d *graphData, ref graphEdgeRef, lab graphLabel, maxCols int) {
	pa, pb := r.pts[ref.a], r.pts[ref.b]
	col, row := ((pa.x+pb.x)/2)>>1, ((pa.y+pb.y)/2)>>2
	end, w, ell := cutLabel(lab, d.clusters, maxCols)
	if w == 0 {
		return
	}
	st := gsEdgeLabel
	if !d.edges[ref.e].Current {
		st = gsEdgeLabelOld
	}
	for _, dy := range [3]int{0, -1, 1} {
		if r.fits(row+dy, col-w/2, w) {
			r.putLabel(d, lab, end, ell, graphSpan{row: row + dy, col: col - w/2, w: w, node: -1}, st)
			return
		}
	}
}

// emit writes the cells as lines, switching SGR only where the style
// changes; the lines share one string, the frame's only allocation.
func (r *GraphRenderer) emit() {
	buf := r.buf[:0]
	ends := r.ends[:0]
	cur := gsNone
	for row := 0; row < r.h; row++ {
		for col := 0; col < r.w; col++ {
			c := &r.cells[row*r.w+col]
			if c.occ&occCont != 0 {
				continue
			}
			st := c.style
			if c.text == "" && c.glyph == 0 {
				st = gsNone
				if c.dots != 0 {
					st = c.dstyle
				}
			}
			if r.noColor {
				st = gsNone
			}
			if st != cur {
				if cur != gsNone {
					buf = append(buf, sgrReset...)
				}
				buf = append(buf, graphSGR[st]...)
				cur = st
			}
			switch {
			case c.text != "":
				buf = append(buf, c.text...)
			case c.glyph != 0:
				buf = utf8.AppendRune(buf, c.glyph)
			case c.dots != 0:
				buf = utf8.AppendRune(buf, 0x2800+rune(c.dots))
			default:
				buf = append(buf, ' ')
			}
		}
		if cur != gsNone {
			buf = append(buf, sgrReset...)
			cur = gsNone
		}
		ends = append(ends, len(buf))
	}
	s := string(buf)
	r.buf, r.ends = buf, ends
	from := 0
	for _, end := range ends {
		r.frame.Lines = append(r.frame.Lines, s[from:end])
		from = end
	}
}
