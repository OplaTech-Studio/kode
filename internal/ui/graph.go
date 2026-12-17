package ui

import (
	"math"
	"math/rand/v2"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// The memory graph view draws a knowledge graph on the terminal: a rotating
// 3D overview (Layout, Camera, GraphRenderer.Render3D), a 2D explorer around
// one node (EgoLayout, GraphRenderer.RenderEgo), a timeline bar
// (RenderTimeline) and a legend (RenderLegend). Everything here is pure: no
// terminal I/O, no clock, no goroutines; the same input gives the same frame.
//
// The force simulation wraps every product that feeds an addition in an
// explicit float64 conversion. Go may otherwise fuse a*b+c into one FMA on
// arm64 but not on amd64, and the layout, which iterates hundreds of times,
// would come out different on each architecture.

// GraphNode is one entity of the memory graph.
type GraphNode struct {
	// ID is unique within the graph; a repeated ID refers to its first node.
	ID    string
	Label string
	// Group indexes Graph.Groups and picks the node's mark and colour.
	Group int
	// Weight is the node's degree: heavier nodes are labelled first and the
	// heaviest are drawn with a disc around their mark.
	Weight int
	// Dim draws the node faded, as context around a filter's matches.
	Dim bool
}

// GraphEdge is one fact between two nodes.
type GraphEdge struct {
	From, To string
	// Label is the relation, shown on the line in the 2D explorer.
	Label string
	// Current is false for a fact that was invalidated or superseded; it is
	// drawn dotted and dim.
	Current bool
	// Highlight draws the edge bright, above every other line.
	Highlight bool
}

// Graph is the input of the graph view. Edges naming an unknown node, and
// self loops, are not drawn.
type Graph struct {
	Groups []string
	Nodes  []GraphNode
	Edges  []GraphEdge
}

// maxGraphNodes caps the nodes laid out; the force simulation is O(n^2) per
// iteration. Callers order nodes by importance, the rest are dropped.
const maxGraphNodes = 500

// maxLabelPrep bounds how many columns of a label are kept; labels are always
// cut far shorter than this when drawn.
const maxLabelPrep = 64

// labelCluster is one grapheme cluster of a prepared label: its byte range
// in the label text and its width in columns (1 or 2).
type labelCluster struct {
	start, end int32
	w          uint8
}

// graphLabel is terminal-safe label text split into clusters, which live in
// a shared slice so a graph's labels cost one allocation, not one each.
type graphLabel struct {
	text   string
	c0, c1 int32
	width  int
}

// appendLabel prepares raw for drawing: line breaks and tabs become spaces,
// control and bidi characters are escaped by TermSafe, and clusters that
// would join the cell before or after them (a leading combining mark, a
// trailing prepended mark) or take no column are dropped, so the drawn row is
// exactly as wide as the sum of its cells.
func appendLabel(clusters []labelCluster, raw string) (graphLabel, []labelCluster) {
	s := TermSafe(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, raw))
	l := graphLabel{text: s, c0: int32(len(clusters))}
	rest, off, state := s, 0, -1
	for rest != "" && l.width < maxLabelPrep {
		var cl string
		var w int
		cl, rest, w, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if w > 0 && w <= 2 && !joinsNeighbour(cl) {
			clusters = append(clusters, labelCluster{start: int32(off), end: int32(off + len(cl)), w: uint8(w)})
			l.width += w
		}
		off += len(cl)
	}
	l.c1 = int32(len(clusters))
	return l, clusters
}

// joinsNeighbour reports a cluster that a terminal could merge with the cell
// next to it.
func joinsNeighbour(cl string) bool {
	first, _ := utf8.DecodeRuneInString(cl)
	last, _ := utf8.DecodeLastRuneInString(cl)
	return unicode.In(first, unicode.M) || first == 0x200d ||
		unicode.Is(unicode.Variation_Selector, first) ||
		unicode.Is(unicode.Prepended_Concatenation_Mark, last)
}

// cutLabel returns how many clusters of l fit in maxCols columns, their
// width, and whether an ellipsis follows them (also counted in the width).
func cutLabel(l graphLabel, clusters []labelCluster, maxCols int) (end int32, w int, ellipsis bool) {
	if l.width <= maxCols {
		return l.c1, l.width, false
	}
	if maxCols < 1 {
		return l.c0, 0, false
	}
	end = l.c0
	for end < l.c1 && w+int(clusters[end].w) <= maxCols-1 {
		w += int(clusters[end].w)
		end++
	}
	return end, w + 1, true
}

// graphEdgeRef is an edge resolved to node indices; e indexes Graph.Edges.
type graphEdgeRef struct{ a, b, e int32 }

// graphData is a Graph with resolved edges and prepared labels.
type graphData struct {
	nodes     []GraphNode
	edges     []GraphEdge
	refs      []graphEdgeRef
	index     map[string]int32
	labels    []graphLabel
	clusters  []labelCluster
	maxWeight int
}

func newGraphData(g Graph) *graphData {
	nodes := g.Nodes
	if len(nodes) > maxGraphNodes {
		nodes = nodes[:maxGraphNodes]
	}
	d := &graphData{
		nodes:  nodes,
		edges:  g.Edges,
		index:  make(map[string]int32, len(nodes)),
		labels: make([]graphLabel, len(nodes)),
	}
	for i, n := range nodes {
		if _, dup := d.index[n.ID]; !dup {
			d.index[n.ID] = int32(i)
		}
		d.labels[i], d.clusters = appendLabel(d.clusters, n.Label)
		d.maxWeight = max(d.maxWeight, n.Weight)
	}
	for i, e := range g.Edges {
		a, okA := d.index[e.From]
		b, okB := d.index[e.To]
		if okA && okB && a != b {
			d.refs = append(d.refs, graphEdgeRef{a: a, b: b, e: int32(i)})
		}
	}
	return d
}

// nodeIndex returns the index of id, or -1.
func (d *graphData) nodeIndex(id string) int32 {
	if id == "" {
		return -1
	}
	if i, ok := d.index[id]; ok {
		return i
	}
	return -1
}

type vec3 struct{ x, y, z float64 }

// Force simulation tuning. The layout runs until the temperature (the most
// any node may move in one iteration) cools below layoutMinTemp, or for
// layoutMaxIter iterations.
const (
	layoutStartTemp = 0.3
	layoutWarmTemp  = 0.03
	layoutCooling   = 0.96
	layoutMinTemp   = 0.002
	layoutMaxIter   = 300
	layoutGravity   = 0.05
)

// Layout is a seeded 3D force-directed (Fruchterman-Reingold) layout. Step
// advances it a few iterations at a time so the view can animate it
// converging; positions are normalised into the unit sphere after each Step.
type Layout struct {
	d    *graphData
	pos  []vec3 // simulation space
	disp []vec3
	unit []vec3 // centred, inside the unit sphere
	k    float64
	temp float64
	iter int
	rng  *rand.Rand
}

// NewLayout places g's nodes at seeded random positions; the same graph and
// seed always give the same layout.
func NewLayout(g Graph, seed uint64) *Layout {
	d := newGraphData(g)
	n := len(d.nodes)
	l := &Layout{
		d:    d,
		pos:  make([]vec3, n),
		disp: make([]vec3, n),
		unit: make([]vec3, n),
		// The ideal edge length shrinks as the graph grows; the exact
		// exponent hardly matters once positions are normalised.
		k:    1 / math.Sqrt(math.Sqrt(float64(max(n, 1)))),
		temp: layoutStartTemp,
		rng:  rand.New(rand.NewPCG(seed, 0x6b6f64652d677261)),
	}
	for i := range l.pos {
		l.pos[i] = l.randomPoint()
	}
	l.normalize()
	return l
}

func (l *Layout) randomPoint() vec3 {
	return vec3{
		float64(l.rng.Float64()*2) - 1,
		float64(l.rng.Float64()*2) - 1,
		float64(l.rng.Float64()*2) - 1,
	}
}

// Warm starts the layout from prev, the layout shown before a filter change:
// nodes in both keep their positions, a new node starts at the centre of its
// already placed neighbours, and the simulation restarts cool so nothing
// jumps.
func (l *Layout) Warm(prev *Layout) {
	if prev == nil || len(l.pos) == 0 {
		return
	}
	scale := l.k / prev.k
	placed := make([]bool, len(l.pos))
	for i, n := range l.d.nodes {
		if j := prev.d.nodeIndex(n.ID); j >= 0 {
			p := prev.pos[j]
			l.pos[i] = vec3{float64(p.x * scale), float64(p.y * scale), float64(p.z * scale)}
			placed[i] = true
		}
	}
	sum := make([]vec3, len(l.pos))
	cnt := make([]int, len(l.pos))
	for _, e := range l.d.refs {
		for _, ab := range [2][2]int32{{e.a, e.b}, {e.b, e.a}} {
			if !placed[ab[0]] && placed[ab[1]] {
				p := l.pos[ab[1]]
				s := &sum[ab[0]]
				s.x, s.y, s.z = s.x+p.x, s.y+p.y, s.z+p.z
				cnt[ab[0]]++
			}
		}
	}
	for i := range l.pos {
		if placed[i] || cnt[i] == 0 {
			continue
		}
		c := float64(cnt[i])
		j := l.randomPoint()
		jit := float64(l.k * 0.1)
		l.pos[i] = vec3{
			sum[i].x/c + float64(j.x*jit),
			sum[i].y/c + float64(j.y*jit),
			sum[i].z/c + float64(j.z*jit),
		}
	}
	l.temp, l.iter = layoutWarmTemp, 0
	l.normalize()
}

// Step runs up to n iterations and reports whether the layout has converged.
func (l *Layout) Step(n int) bool {
	for ; n > 0 && !l.Done(); n-- {
		l.iterate()
	}
	l.normalize()
	return l.Done()
}

// Done reports whether the layout has converged.
func (l *Layout) Done() bool {
	return len(l.pos) < 2 || l.temp < layoutMinTemp || l.iter >= layoutMaxIter
}

func (l *Layout) iterate() {
	pos, disp := l.pos, l.disp
	k2 := float64(l.k * l.k)
	for i := range disp {
		disp[i] = vec3{}
	}
	for i := range pos {
		pi := pos[i]
		for j := i + 1; j < len(pos); j++ {
			dx, dy, dz := pi.x-pos[j].x, pi.y-pos[j].y, pi.z-pos[j].z
			d2 := float64(dx*dx) + float64(dy*dy) + float64(dz*dz)
			if d2 < 1e-12 {
				// Coincident nodes: push them apart along a fixed axis.
				dx, dy, dz, d2 = 1e-3, 0, 0, 1e-6
			}
			f := k2 / d2 // repulsion k^2/d along the unit vector
			fx, fy, fz := float64(dx*f), float64(dy*f), float64(dz*f)
			disp[i].x, disp[i].y, disp[i].z = disp[i].x+fx, disp[i].y+fy, disp[i].z+fz
			disp[j].x, disp[j].y, disp[j].z = disp[j].x-fx, disp[j].y-fy, disp[j].z-fz
		}
	}
	for _, e := range l.d.refs {
		pa, pb := pos[e.a], pos[e.b]
		dx, dy, dz := pa.x-pb.x, pa.y-pb.y, pa.z-pb.z
		f := math.Sqrt(float64(dx*dx)+float64(dy*dy)+float64(dz*dz)) / l.k // attraction d^2/k
		fx, fy, fz := float64(dx*f), float64(dy*f), float64(dz*f)
		a, b := &disp[e.a], &disp[e.b]
		a.x, a.y, a.z = a.x-fx, a.y-fy, a.z-fz
		b.x, b.y, b.z = b.x+fx, b.y+fy, b.z+fz
	}
	for i := range pos {
		p, d := &pos[i], &disp[i]
		// Gravity keeps disconnected parts from drifting apart.
		d.x, d.y, d.z = d.x-float64(p.x*layoutGravity), d.y-float64(p.y*layoutGravity), d.z-float64(p.z*layoutGravity)
		n := math.Sqrt(float64(d.x*d.x) + float64(d.y*d.y) + float64(d.z*d.z))
		if n == 0 {
			continue
		}
		s := min(n, l.temp) / n
		p.x, p.y, p.z = p.x+float64(d.x*s), p.y+float64(d.y*s), p.z+float64(d.z*s)
	}
	l.temp = float64(l.temp * layoutCooling)
	l.iter++
}

// normalize centres the positions and scales them into the unit sphere.
func (l *Layout) normalize() {
	n := len(l.pos)
	if n == 0 {
		return
	}
	var c vec3
	for _, p := range l.pos {
		c.x, c.y, c.z = c.x+p.x, c.y+p.y, c.z+p.z
	}
	c = vec3{c.x / float64(n), c.y / float64(n), c.z / float64(n)}
	r := 0.0
	for _, p := range l.pos {
		dx, dy, dz := p.x-c.x, p.y-c.y, p.z-c.z
		r = max(r, float64(dx*dx)+float64(dy*dy)+float64(dz*dz))
	}
	r = math.Sqrt(r)
	if r == 0 {
		r = 1
	}
	for i, p := range l.pos {
		l.unit[i] = vec3{(p.x - c.x) / r, (p.y - c.y) / r, (p.z - c.z) / r}
	}
}

// Camera views the unit sphere from outside it. Zoom 1 fits the whole
// sphere in the frame.
type Camera struct {
	yaw, pitch float64
	zoom       float64
	panX, panY float64 // frame cells
}

const (
	camDefaultYaw   = 0.6
	camDefaultPitch = 0.35
	camDist         = 3.5 // eye distance from the sphere's centre, in radii
	camMinZoom      = 0.25
	camMaxZoom      = 8
	camMaxPitch     = 1.5
)

// NewCamera returns the default view: slightly turned and tilted, unzoomed.
func NewCamera() Camera {
	return Camera{yaw: camDefaultYaw, pitch: camDefaultPitch, zoom: 1}
}

// Rotate turns the view by dyaw around the vertical axis and tilts it by
// dpitch, in radians; the tilt stops short of straight up or down.
func (c *Camera) Rotate(dyaw, dpitch float64) {
	c.yaw = math.Remainder(c.yaw+dyaw, 2*math.Pi)
	c.pitch = min(camMaxPitch, max(-camMaxPitch, c.pitch+dpitch))
}

// Zoom multiplies the magnification by f, within 0.25x to 8x.
func (c *Camera) Zoom(f float64) {
	if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return
	}
	c.zoom = min(camMaxZoom, max(camMinZoom, c.zoom*f))
}

// Pan moves the picture by dx columns and dy rows.
func (c *Camera) Pan(dx, dy float64) {
	c.panX += dx
	c.panY += dy
}

// Reset returns to the default view.
func (c *Camera) Reset() { *c = NewCamera() }

// Fit recentres the view and zooms so the layout, seen from the current
// angle, fills a width x height frame, leaving room for labels at the sides.
// Zoom 1 fits the whole unit sphere at any angle, so it never moves while
// rotating; call Fit when the layout settles or the user asks for it.
func (c *Camera) Fit(l *Layout, width, height int) {
	if width <= 0 || height <= 0 || len(l.unit) == 0 {
		return
	}
	dw, dh := float64(width*2), float64(height*4)
	sinY, cosY := math.Sincos(c.yaw)
	sinP, cosP := math.Sincos(c.pitch)
	probe := Camera{yaw: c.yaw, pitch: c.pitch, zoom: 1}
	ex, ey := 0.0, 0.0
	for _, p := range l.unit {
		x, y, _ := probe.project(p, dw, dh, sinY, cosY, sinP, cosP)
		ex, ey = max(ex, math.Abs(x-dw/2)), max(ey, math.Abs(y-dh/2))
	}
	z := float64(camMaxZoom)
	if ex > 0 {
		z = min(z, (dw/2-float64(2*(defaultGraphLabel/2+2)))/ex)
	}
	if ey > 0 {
		z = min(z, (dh/2-4)/ey)
	}
	c.zoom, c.panX, c.panY = max(camMinZoom, z), 0, 0
}

// project maps a point of the unit sphere to dot coordinates in a dw x dh
// dot grid and returns its depth (positive is nearer the eye).
func (c Camera) project(p vec3, dw, dh float64, sinY, cosY, sinP, cosP float64) (x, y, z float64) {
	x1 := float64(p.x*cosY) + float64(p.z*sinY)
	z1 := float64(p.z*cosY) - float64(p.x*sinY)
	y2 := float64(p.y*cosP) - float64(z1*sinP)
	z2 := float64(p.y*sinP) + float64(z1*cosP)
	// Auto-fit: the sphere's nearest point lands inside the frame at zoom 1.
	fit := float64(min(dw, dh)*0.46) * (camDist - 1) / camDist
	s := float64(camDist/(camDist-z2)) * float64(fit*c.zoom)
	return dw/2 + float64(c.panX*2) + float64(x1*s), dh/2 + float64(c.panY*4) - float64(y2*s), z2
}
