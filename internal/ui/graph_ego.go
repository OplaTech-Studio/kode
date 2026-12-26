package ui

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"strings"
)

// ErrGraphFocus is returned by NewEgoLayout when the focus is not a node of
// the graph.
var ErrGraphFocus = errors.New("graph focus node not found")

// EgoLayout is the 2D explorer around one node: the focus in the centre,
// its neighbours on a ring, their neighbours on the next ring out, and so on
// up to maxHops. A node sits on its ring near the node it was reached from.
type EgoLayout struct {
	d      *graphData
	center int32
	hop    []int
	x, y   []float64 // unit disc
	refs   []graphEdgeRef
	labels []graphLabel // relation per ref
}

// NewEgoLayout lays out g around focus, showing nodes at most maxHops edges
// away (at least 1).
func NewEgoLayout(g Graph, focus string, maxHops int) (*EgoLayout, error) {
	d := newGraphData(g)
	center := d.nodeIndex(focus)
	if center < 0 {
		return nil, ErrGraphFocus
	}
	rings := newEgoRings(d, center)
	rings.grow(neighbourLists(d), max(maxHops, 1))
	n := len(d.nodes)
	e := &EgoLayout{d: d, center: center, hop: rings.hop, x: make([]float64, n), y: make([]float64, n)}
	rings.place(e)
	e.collectEdges()
	e.labelEdges()
	return e, nil
}

// neighbourLists is the nodes each node shares an edge with, both ways.
func neighbourLists(d *graphData) [][]int32 {
	adj := make([][]int32, len(d.nodes))
	for _, ref := range d.refs {
		adj[ref.a] = append(adj[ref.a], ref.b)
		adj[ref.b] = append(adj[ref.b], ref.a)
	}
	return adj
}

// egoRings is the breadth-first spread of a layout: the nodes at each hop out
// from the focus, the angle each sits at on its ring, and the node it was
// reached from. hop is the layout's, -1 for a node no ring holds.
type egoRings struct {
	d      *graphData
	rings  [][]int32
	hop    []int
	angle  []float64
	parent []int32
}

func newEgoRings(d *graphData, center int32) *egoRings {
	n := len(d.nodes)
	r := &egoRings{
		d:      d,
		rings:  [][]int32{{center}},
		hop:    make([]int, n),
		angle:  make([]float64, n),
		parent: make([]int32, n),
	}
	for i := range r.hop {
		r.hop[i] = -1
	}
	r.hop[center] = 0
	return r
}

// grow adds the rings up to maxHops hops from the centre, ending at the first
// hop that reaches no new node.
func (r *egoRings) grow(adj [][]int32, maxHops int) {
	for h := 1; h <= maxHops; h++ {
		ring := r.reach(adj, h)
		if len(ring) == 0 {
			return
		}
		r.angleRing(ring, h)
		r.rings = append(r.rings, ring)
	}
}

// reach collects the neighbours of the ring before that no earlier ring took,
// and remembers which node reached each.
func (r *egoRings) reach(adj [][]int32, h int) []int32 {
	var ring []int32
	for _, u := range r.rings[h-1] {
		for _, v := range adj[u] {
			if r.hop[v] < 0 {
				r.hop[v], r.parent[v] = h, u
				ring = append(ring, v)
			}
		}
	}
	return ring
}

// angleRing orders ring and gives each of its nodes its angle. The first ring
// is ordered by weight; outer rings follow their parents around the circle,
// turned so the ring's nodes sit, on average, at their parents' angles.
func (r *egoRings) angleRing(ring []int32, h int) {
	slices.SortFunc(ring, func(a, b int32) int { return r.before(a, b, h) })
	step := 2 * math.Pi / float64(len(ring))
	base := 0.0
	if h > 1 {
		base = r.parentAngle(ring, step)
	}
	for j, v := range ring {
		r.angle[v] = base + float64(j)*step
	}
}

// before orders the nodes of one ring: an outer ring by their parents'
// angles, then the heavier node first, then by ID.
func (r *egoRings) before(a, b int32, h int) int {
	if h > 1 {
		if c := cmp.Compare(r.angle[r.parent[a]], r.angle[r.parent[b]]); c != 0 {
			return c
		}
	}
	if c := r.d.nodes[b].Weight - r.d.nodes[a].Weight; c != 0 {
		return c
	}
	return strings.Compare(r.d.nodes[a].ID, r.d.nodes[b].ID)
}

// parentAngle is the turn that puts a ring's nodes, on average, at the angles
// of the nodes that reached them.
func (r *egoRings) parentAngle(ring []int32, step float64) float64 {
	var sx, sy float64
	for j, v := range ring {
		s, c := math.Sincos(r.angle[r.parent[v]] - float64(j)*step)
		sx, sy = sx+c, sy+s
	}
	return math.Atan2(sy, sx)
}

// place puts every node of the rings on the unit disc, its ring's radius out.
func (r *egoRings) place(e *EgoLayout) {
	outer := float64(len(r.rings) - 1)
	for h, ring := range r.rings {
		rad := float64(h) / max(outer, 1)
		for _, v := range ring {
			s, c := math.Sincos(r.angle[v])
			e.x[v], e.y[v] = rad*c, rad*s
		}
	}
}

// collectEdges keeps the edges among shown nodes, the focus's own facts first
// so that they are drawn over the others.
func (e *EgoLayout) collectEdges() {
	for _, ref := range e.d.refs {
		if e.shows(ref) && (ref.a == e.center || ref.b == e.center) {
			e.refs = append(e.refs, ref)
		}
	}
	for _, ref := range e.d.refs {
		if e.shows(ref) && ref.a != e.center && ref.b != e.center {
			e.refs = append(e.refs, ref)
		}
	}
}

// shows reports whether both ends of ref are nodes of the layout.
func (e *EgoLayout) shows(ref graphEdgeRef) bool {
	return e.hop[ref.a] >= 0 && e.hop[ref.b] >= 0
}

// labelEdges prepares the label of each edge kept.
func (e *EgoLayout) labelEdges() {
	d := e.d
	e.labels = make([]graphLabel, len(e.refs))
	for k, ref := range e.refs {
		e.labels[k], d.clusters = appendLabel(d.clusters, d.edges[ref.e].Label)
	}
}

// RenderEgo draws the explorer; opt.Focus is the selected neighbour.
func (r *GraphRenderer) RenderEgo(e *EgoLayout, opt GraphFrameOptions) *GraphFrame {
	d := e.d
	if !r.begin(opt, d.nodes) {
		return &r.frame
	}
	dw, dh := float64(r.w*2), float64(r.h*4)
	maxLabel := opt.MaxLabel
	if maxLabel <= 0 {
		maxLabel = defaultGraphLabel
	}
	// Leave room for labels beside the outer ring and a row above and
	// below it.
	rx := max(dw*0.25, dw/2-float64(2*(min(maxLabel, 12)+2)))
	ry := max(dh*0.25, dh/2-6)
	for i, h := range e.hop {
		if h < 0 {
			continue
		}
		level := 2
		switch {
		case h >= 3:
			level = 0
		case h == 2:
			level = 1
		}
		r.pts[i] = graphPoint{
			x:     int(math.Floor(dw/2 + e.x[i]*rx)),
			y:     int(math.Floor(dh/2 - e.y[i]*ry)),
			z:     -float64(h),
			level: level,
			shown: true,
		}
	}
	sel := d.nodeIndex(opt.Focus)
	if sel == e.center || (sel >= 0 && e.hop[sel] < 0) {
		sel = -1
	}
	r.drawScene(d, e.refs, e.labels, e.center, sel, opt)
	return &r.frame
}
