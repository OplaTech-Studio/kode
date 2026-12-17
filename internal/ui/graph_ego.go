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
	maxHops = max(maxHops, 1)
	n := len(d.nodes)
	adj := make([][]int32, n)
	for _, e := range d.refs {
		adj[e.a] = append(adj[e.a], e.b)
		adj[e.b] = append(adj[e.b], e.a)
	}
	e := &EgoLayout{d: d, center: center, hop: make([]int, n), x: make([]float64, n), y: make([]float64, n)}
	for i := range e.hop {
		e.hop[i] = -1
	}
	e.hop[center] = 0
	angle := make([]float64, n)
	parent := make([]int32, n)
	rings := [][]int32{{center}}
	for h := 1; h <= maxHops; h++ {
		var ring []int32
		for _, u := range rings[h-1] {
			for _, v := range adj[u] {
				if e.hop[v] < 0 {
					e.hop[v], parent[v] = h, u
					ring = append(ring, v)
				}
			}
		}
		if len(ring) == 0 {
			break
		}
		// The first ring is ordered by weight; outer rings follow their
		// parents around the circle.
		slices.SortFunc(ring, func(a, b int32) int {
			if h > 1 {
				if c := cmp.Compare(angle[parent[a]], angle[parent[b]]); c != 0 {
					return c
				}
			}
			if c := d.nodes[b].Weight - d.nodes[a].Weight; c != 0 {
				return c
			}
			return strings.Compare(d.nodes[a].ID, d.nodes[b].ID)
		})
		step := 2 * math.Pi / float64(len(ring))
		base := 0.0
		if h > 1 {
			// Turn the ring so its nodes sit, on average, at their parents'
			// angles.
			var sx, sy float64
			for j, v := range ring {
				s, c := math.Sincos(angle[parent[v]] - float64(j)*step)
				sx, sy = sx+c, sy+s
			}
			base = math.Atan2(sy, sx)
		}
		for j, v := range ring {
			angle[v] = base + float64(j)*step
		}
		rings = append(rings, ring)
	}
	outer := float64(len(rings) - 1)
	for h, ring := range rings {
		for _, v := range ring {
			s, c := math.Sincos(angle[v])
			rad := float64(h) / max(outer, 1)
			e.x[v], e.y[v] = rad*c, rad*s
		}
	}
	// Edges among shown nodes, the focus's own facts first.
	for _, ref := range d.refs {
		if e.hop[ref.a] >= 0 && e.hop[ref.b] >= 0 && (ref.a == center || ref.b == center) {
			e.refs = append(e.refs, ref)
		}
	}
	for _, ref := range d.refs {
		if e.hop[ref.a] >= 0 && e.hop[ref.b] >= 0 && ref.a != center && ref.b != center {
			e.refs = append(e.refs, ref)
		}
	}
	e.labels = make([]graphLabel, len(e.refs))
	for k, ref := range e.refs {
		e.labels[k], d.clusters = appendLabel(d.clusters, d.edges[ref.e].Label)
	}
	return e, nil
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
