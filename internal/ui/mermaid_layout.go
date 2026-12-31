package ui

import (
	"cmp"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/rivo/uniseg"
)

// The layout works in two directions: from layer to layer ("over"), and along a
// layer. From top to bottom the second is the column, from left to right the row.

const (
	flowSweeps  = 24
	flowMinWrap = 10
	flowMaxWrap = 30
	// maxFlowSpans bounds the pieces that long edges are cut into, one for each layer that they
	// pass. Nobody can follow the lines of a diagram with so many.
	maxFlowSpans = 3000
)

// flowSpan is the part of an edge between two layers next to each other.
type flowSpan struct {
	a, b       *flowNode // b is in the layer after that of a
	edge       *flowEdge
	pa, pb     int // where it leaves a and where it enters b
	head, tail bool
}

type flowLayout struct {
	*flow
	layers [][]*flowNode
	spans  [][]*flowSpan // for each layer, those that begin in it
	starts []int         // where each layer begins, over the layers
	deep   []int         // its size over the layers
	tracks []map[*flowSpan]int
	size   int // along
}

// draw lays the diagram out for width columns: with narrower and narrower texts, and from
// top to bottom when it is too wide from left to right.
func (f *flow) draw(st Styles, width int) ([]string, error) {
	turns := []bool{f.across}
	if f.across {
		turns = append(turns, false)
	}
	l := &flowLayout{flow: f}
	l.rank()
	if !l.split() {
		return nil, errMermaid
	}
	l.order() // it does not ask how large the boxes are, or where the layers go
	for _, across := range turns {
		if f.across = across; l.least() > width {
			continue
		}
		for wrap := flowMaxWrap; wrap >= flowMinWrap; wrap -= 5 {
			l.measure(wrap)
			l.place()
			l.route()
			if w, _ := l.canvas(); w <= width {
				return l.paint(st, width), nil
			}
		}
	}
	return nil, errMermaid
}

// least is the width that the diagram needs at the very least: a cell for each box or line that
// stands beside others, and two between them.
func (l *flowLayout) least() int {
	n := len(l.layers)
	if !l.across {
		n = 0
		for _, layer := range l.layers {
			n = max(n, len(layer))
		}
	}
	return 3*n - 2
}

// measure breaks the texts and finds the sizes of the boxes and of the labels.
func (l *flowLayout) measure(wrap int) {
	for _, layer := range l.layers {
		for _, n := range layer {
			if !n.bend {
				continue
			}
			w := uniseg.StringWidth(n.text)
			switch n.along, n.over = 1, 1; {
			case n.label && l.across:
				n.over = w + 2
			case n.label:
				n.along = w
			}
		}
	}
	for _, n := range l.nodes {
		n.lines = nil
		for part := range strings.SplitSeq(n.text, "\n") {
			n.lines = append(n.lines, evenWrap(part, wrap)...)
		}
		if n.shape == flowDot {
			n.along, n.over = 1, 1
			continue
		}
		w := 0
		for _, line := range n.lines {
			w = max(w, uniseg.StringWidth(strings.TrimSpace(line)))
		}
		w, h := w+4, len(n.lines)+2
		if ports := l.portsOf(n); l.across {
			n.along, n.over = max(h, ports+2), w
		} else {
			n.along, n.over = max(w, 2*ports+3), h
		}
	}
}

// portsOf is how many places n needs on the side with the most lines.
func (l *flowLayout) portsOf(n *flowNode) int {
	type kind struct{ dashed, head bool }
	leave, enter := 0, 0
	kinds := map[kind]bool{} // those that enter and look the same share a place
	for _, e := range l.edges {
		a, b := e.ends()
		switch {
		case a == b:
		case a == n:
			leave++
		case b == n && e.back:
			enter++
		case b == n:
			kinds[kind{e.dashed, e.head}] = true
		}
	}
	return max(leave, enter+len(kinds))
}

// evenWrap breaks s into as few lines as width asks for, none much shorter than the
// others.
func evenWrap(s string, width int) []string {
	clusters := splitGraphemes(s)
	cells := cellsOf(clusters)
	lines := func(w int) int {
		_, end := layOut(cells, 0, 0, w)
		return end.row
	}
	least := max(textWidth(strings.Fields(s)), flowMinWrap) // no word is to be broken
	if most := lines(width); most > 0 && least < width {
		width = least + sort.Search(width-least, func(i int) bool { return lines(least+i) <= most })
	}
	return wrapClusters(clusters, width)
}

// wrapClusters is wrapWords for a text that is parted already.
func wrapClusters(clusters []string, width int) []string {
	pos, end := wrapRows(clusters, 0, 0, max(1, width))
	rows := make([]strings.Builder, end.row+1)
	for i, cl := range clusters {
		if cl != "\n" {
			rows[pos[i].row].WriteString(cl)
		}
	}
	out := make([]string, len(rows))
	for i := range rows {
		out[i] = strings.TrimRight(rows[i].String(), " \t")
	}
	return out
}

// rank puts each node into a layer below all that lead to it. An edge that closes a
// circle goes against the layers.
func (l *flowLayout) rank() {
	const fresh, open, closed = 0, 1, 2
	mark := map[*flowNode]int{}
	var order []*flowNode
	var visit func(n *flowNode)
	visit = func(n *flowNode) {
		mark[n] = open
		for _, e := range l.edges {
			if e.from != n || e.to == n {
				continue
			}
			e.back = mark[e.to] == open
			if mark[e.to] == fresh {
				visit(e.to)
			}
		}
		mark[n] = closed
		order = append(order, n)
	}
	entered := map[*flowNode]bool{}
	for _, e := range l.edges {
		entered[e.to] = entered[e.to] || e.from != e.to
	}
	for _, first := range []bool{true, false} { // what nothing leads to comes first
		for _, n := range l.nodes {
			if mark[n] == fresh && (!first || !entered[n]) {
				visit(n)
			}
		}
	}
	for _, n := range l.nodes {
		n.layer = 0
	}
	slices.Reverse(order)
	l.lower(nil)
	before := make([]int, len(l.nodes))
	for i, n := range l.nodes {
		before[i] = n.layer
	}
	if !l.lower(l.level()) { // two groups each want to be below the other
		for i, n := range l.nodes {
			n.layer = before[i]
		}
	}
}

// lower moves nodes down until each is below those that lead to it and all of a row are in
// one layer. It reports whether that came to an end.
func (l *flowLayout) lower(rows [][]*flowNode) bool {
	for range len(l.nodes) + 1 { // back edges run the other way, so once is not always enough
		moved := false
		for _, e := range l.edges {
			a, b := e.ends()
			if gap := e.gap(); a != b && b.layer < a.layer+gap {
				b.layer, moved = a.layer+gap, true
			}
		}
		for _, row := range rows {
			lowest := 0
			for _, n := range row {
				lowest = max(lowest, n.layer)
			}
			for _, n := range row {
				moved = moved || n.layer != lowest
				n.layer = lowest
			}
		}
		if !moved {
			return true
		}
	}
	return false
}

// level are the subgraphs without a link inside, such as the layers of a neural network:
// their nodes stand side by side.
func (l *flowLayout) level() [][]*flowNode {
	rows := make([][]*flowNode, len(l.groups)+1)
	for _, n := range l.nodes {
		if n.group > 0 {
			rows[n.group] = append(rows[n.group], n)
		}
	}
	for _, e := range l.edges {
		if e.from.group == e.to.group {
			rows[e.from.group] = nil
		}
	}
	return rows
}

// ends are the nodes of e in the order of the layers.
func (e *flowEdge) ends() (a, b *flowNode) {
	if e.back {
		return e.to, e.from
	}
	return e.from, e.to
}

// gap is how many layers e goes down: a label takes one.
func (e *flowEdge) gap() int {
	if e.label != "" {
		return 2
	}
	return 1
}

// split cuts the edges at each layer that they pass, and reports false when they are too many.
func (l *flowLayout) split() bool {
	pieces := 0
	for _, e := range l.edges {
		a, b := e.ends()
		pieces += b.layer - a.layer
	}
	if pieces > maxFlowSpans {
		return false
	}
	last := 0
	for _, n := range l.nodes {
		last = max(last, n.layer)
	}
	l.layers, l.spans = make([][]*flowNode, last+1), make([][]*flowSpan, last+1)
	for _, n := range l.nodes {
		l.layers[n.layer] = append(l.layers[n.layer], n)
	}
	for _, e := range l.edges {
		a, b := e.ends()
		if a == b {
			continue
		}
		head, tail := e.head, e.tail
		if e.back {
			head, tail = tail, head
		}
		labelAt := a.layer + (b.layer-a.layer)/2
		if e.back {
			labelAt = b.layer - 1
		} else if a.shape == flowChoice {
			labelAt = a.layer + 1 // the answer stands at the question
		}
		from := a
		for at := a.layer + 1; at < b.layer; at++ {
			bend := &flowNode{bend: true, layer: at}
			if e.label != "" && at == labelAt {
				bend.label, bend.text = true, strings.ReplaceAll(e.label, "\n", " ")
			}
			l.layers[at] = append(l.layers[at], bend)
			l.spans[from.layer] = append(l.spans[from.layer], &flowSpan{a: from, b: bend, edge: e, tail: tail && from == a})
			from = bend
		}
		l.spans[from.layer] = append(l.spans[from.layer], &flowSpan{a: from, b: b, edge: e, tail: tail && from == a, head: head})
	}
	for _, layer := range l.layers {
		giveSlots(layer)
	}
	return true
}

// order moves the nodes of each layer beside those that they are linked to, and keeps
// the order with the fewest crossings.
func (l *flowLayout) order() {
	best, fewest := l.saved(), l.crossings()
	for sweep := range flowSweeps {
		if fewest == 0 {
			break
		}
		for i := range l.layers {
			at := i
			if sweep%2 == 1 {
				at = len(l.layers) - 1 - i
			}
			l.sortLayer(at, sweep%2 == 0)
		}
		if n := l.crossings(); n < fewest {
			best, fewest = l.saved(), n
		}
	}
	l.layers = best
	for _, layer := range best {
		giveSlots(layer)
	}
}

func (l *flowLayout) saved() [][]*flowNode {
	out := make([][]*flowNode, len(l.layers))
	for i, layer := range l.layers {
		out[i] = slices.Clone(layer)
	}
	return out
}

func (l *flowLayout) sortLayer(at int, down bool) {
	layer := l.layers[at]
	sum, n := make([]float64, len(layer)), make([]float64, len(layer))
	if down && at > 0 {
		for _, s := range l.spans[at-1] {
			sum[s.b.slot] += float64(s.a.slot)
			n[s.b.slot]++
		}
	} else if !down && at < len(l.layers)-1 {
		for _, s := range l.spans[at] {
			sum[s.a.slot] += float64(s.b.slot)
			n[s.a.slot]++
		}
	}
	for i := range layer {
		if n[i] == 0 {
			sum[i], n[i] = float64(i), 1 // it stays where it is
		}
	}
	slices.SortStableFunc(layer, func(a, b *flowNode) int { return cmp.Compare(sum[a.slot]/n[a.slot], sum[b.slot]/n[b.slot]) })
	giveSlots(layer)
}

func giveSlots(layer []*flowNode) {
	for i, n := range layer {
		n.slot = i
	}
}

// crossings counts the pairs of lines between two layers that cross: the one that begins first
// ends behind the other.
func (l *flowLayout) crossings() (n int) {
	for i, spans := range l.spans[:len(l.spans)-1] {
		ways := slices.Clone(spans)
		slices.SortFunc(ways, func(s, t *flowSpan) int {
			return cmp.Or(cmp.Compare(s.a.slot, t.a.slot), cmp.Compare(s.b.slot, t.b.slot))
		})
		// A tree of sums: how many of those before end at a slot or in front of it. To hold
		// each line against each other one took seconds for a large diagram.
		ended := make([]int, len(l.layers[i+1])+1)
		for before, s := range ways {
			n += before
			for at := s.b.slot + 1; at > 0; at -= at & -at {
				n -= ended[at]
			}
			for at := s.b.slot + 1; at < len(ended); at += at & -at {
				ended[at]++
			}
		}
	}
	return n
}

// place finds where along its layer each node stands: near the middle of those it is
// linked to, with room between neighbours.
func (l *flowLayout) place() {
	for _, layer := range l.layers {
		at := 0
		for i, n := range layer {
			if i > 0 {
				at += l.room(layer[i-1], n)
			}
			n.at = at
			at += n.along
		}
	}
	for sweep := range flowSweeps {
		for i := range l.layers {
			at := i
			if sweep%2 == 1 {
				at = len(l.layers) - 1 - i
			}
			l.align(at, sweep%2 == 0, sweep >= flowSweeps-2)
		}
	}
	l.settle()
	low, high := math.MaxInt, 0
	for _, layer := range l.layers {
		for _, n := range layer {
			low = min(low, n.at)
		}
	}
	for _, layer := range l.layers {
		for _, n := range layer {
			n.at -= low
			high = max(high, n.at+n.along)
		}
	}
	l.size = high
}

// settle takes back the small steps that rounding left in long edges.
func (l *flowLayout) settle() {
	for i, spans := range l.spans {
		for _, s := range spans {
			by := int(s.a.middle()) - int(s.b.middle())
			if !s.a.bend || !s.b.bend || by == 0 || by < -2 || by > 2 {
				continue
			}
			next := l.layers[i+1]
			at := slices.Index(next, s.b)
			if (at == 0 || next[at-1].at+next[at-1].along+l.room(next[at-1], s.b) <= s.b.at+by) &&
				(at == len(next)-1 || s.b.at+by+s.b.along+l.room(s.b, next[at+1]) <= next[at+1].at) {
				s.b.at += by
			}
		}
	}
}

// room is the space between two neighbours of a layer.
func (l *flowLayout) room(a, b *flowNode) int {
	switch {
	case l.across && (a.bend || b.bend):
		return 0
	case l.across:
		return 1
	case a.bend && b.bend:
		return 2
	}
	return 3
}

func (n *flowNode) middle() float64 { return float64(n.at) + float64(n.along-1)/2 }

// align moves the nodes of a layer towards the middle of what they are linked to in the
// layer before, or after, or both. Neighbours that would lie on each other share the way.
func (l *flowLayout) align(at int, down, both bool) {
	layer := l.layers[at]
	sum, weight := make([]float64, len(layer)), make([]float64, len(layer))
	pull := func(n, to *flowNode) {
		w := 1.0
		if n.bend && to.bend {
			w = 6 // a long edge is straight first of all
		}
		sum[n.slot] += w * to.middle()
		weight[n.slot] += w
	}
	if at > 0 && (down || both) {
		for _, s := range l.spans[at-1] {
			pull(s.b, s.a)
		}
	}
	if at < len(l.layers)-1 && (!down || both) {
		for _, s := range l.spans[at] {
			pull(s.a, s.b)
		}
	}
	// Neighbours that want the same place form a block, at the mean of their wishes.
	type block struct {
		first, last int
		sum, weight float64 // of the wish for the first node of the layer
	}
	var blocks []block
	offsets := make([]float64, len(layer))
	for i, n := range layer {
		if i > 0 {
			offsets[i] = offsets[i-1] + float64(layer[i-1].along+l.room(layer[i-1], n))
		}
		want, w := float64(n.at), 0.01
		if weight[i] > 0 {
			want, w = sum[i]/weight[i]-float64(n.along-1)/2, weight[i]
		}
		blocks = append(blocks, block{i, i, w * (want - offsets[i]), w})
		for len(blocks) > 1 {
			a, b := blocks[len(blocks)-2], blocks[len(blocks)-1]
			if a.sum/a.weight <= b.sum/b.weight {
				break
			}
			blocks = append(blocks[:len(blocks)-2], block{a.first, b.last, a.sum + b.sum, a.weight + b.weight})
		}
	}
	for _, b := range blocks {
		for i := b.first; i <= b.last; i++ {
			layer[i].at = int(math.Floor(b.sum/b.weight + offsets[i] + 0.5))
		}
	}
}

// route gives each edge its ports, and each bend between two layers a track of its own.
func (l *flowLayout) route() {
	l.starts, l.deep, l.tracks = make([]int, len(l.layers)), make([]int, len(l.layers)), make([]map[*flowSpan]int, len(l.layers))
	at := 0
	for i, layer := range l.layers {
		l.starts[i] = at
		for _, n := range layer {
			l.deep[i] = max(l.deep[i], n.over)
		}
		at += l.deep[i]
		if i < len(l.layers)-1 {
			l.ports(l.spans[i])
			var n int
			l.tracks[i], n = trackSpans(l.spans[i], l.across)
			at += n
		}
	}
}

// ports finds where the edges leave and enter the boxes. Those that go down into a node
// meet in one place if they look the same, those that leave one are a tree when nothing else enters what they
// lead to; all others have a place of their own on the side of the box.
func (l *flowLayout) ports(spans []*flowSpan) {
	out, in := map[*flowNode][]*flowSpan{}, map[*flowNode][]*flowSpan{}
	for _, s := range spans {
		out[s.a] = append(out[s.a], s)
		in[s.b] = append(in[s.b], s)
	}
	for b, own := range in {
		slices.SortStableFunc(own, func(s, t *flowSpan) int { return cmp.Compare(s.a.middle(), t.a.middle()) })
		joined := func(s, t *flowSpan) bool {
			return !s.edge.back && !t.edge.back && s.edge.dashed == t.edge.dashed && s.edge.head == t.edge.head
		}
		spread(b, own, joined, func(s *flowSpan, at int) { s.pb = at })
	}
	for a, own := range out {
		slices.SortStableFunc(own, func(s, t *flowSpan) int { return cmp.Compare(s.b.middle(), t.b.middle()) })
		tree := !slices.ContainsFunc(own, func(s *flowSpan) bool { return len(in[s.b]) > 1 || s.tail || s.edge.back || s.edge.dashed })
		spread(a, own, func(_, _ *flowSpan) bool { return tree }, func(s *flowSpan, at int) { s.pa = at })
	}
	for _, s := range spans { // a line that is alone at one end goes straight if it can
		switch gap := max(s.pa-s.pb, s.pb-s.pa); {
		case gap == 0 || gap > 6:
		case len(in[s.b]) == 1 && s.b.inside(s.pa):
			s.pb = s.pa
		case len(out[s.a]) == 1 && s.a.inside(s.pb):
			s.pa = s.pb
		}
	}
}

// inside reports whether a line can enter n at a place: not on its corners.
func (n *flowNode) inside(at int) bool {
	return !n.bend && n.shape != flowDot && at > n.at && at < n.at+n.along-1
}

// spread gives the edges at one side of n their places, the joined ones the same.
func spread(n *flowNode, own []*flowSpan, joined func(s, t *flowSpan) bool, set func(s *flowSpan, at int)) {
	var groups [][]*flowSpan
	for _, s := range own {
		i := slices.IndexFunc(groups, func(g []*flowSpan) bool { return joined(g[0], s) })
		if i < 0 {
			groups = append(groups, nil)
			i = len(groups) - 1
		}
		groups[i] = append(groups[i], s)
	}
	for i, g := range groups {
		at := int(n.middle())
		if len(groups) > 1 {
			at = n.at + (i+1)*(n.along-1)/(len(groups)+1)
		}
		for _, s := range g {
			set(s, at)
		}
	}
}

// flowNet is what is drawn as one line: edges with one end in common.
type flowNet struct {
	spans    []*flowSpan
	from, to int // the reach along the layers
	track    int
}

// netsOf joins the spans that share a port and look the same, the shorter ones first.
func netsOf(spans []*flowSpan) []*flowNet {
	var nets []*flowNet
	for _, s := range spans {
		i := slices.IndexFunc(nets, func(n *flowNet) bool {
			t := n.spans[0]
			return (t.b == s.b && t.pb == s.pb || t.a == s.a && t.pa == s.pa) && t.tail == s.tail && t.edge.dashed == s.edge.dashed
		})
		if i < 0 {
			nets = append(nets, &flowNet{from: s.pa, to: s.pa})
			i = len(nets) - 1
		}
		n := nets[i]
		n.spans = append(n.spans, s)
		n.from, n.to = min(n.from, s.pa, s.pb), max(n.to, s.pa, s.pb)
	}
	slices.SortStableFunc(nets, func(a, b *flowNet) int { return cmp.Compare(a.to-a.from, b.to-b.from) })
	return nets
}

// trackSpans puts the lines between two layers on tracks, so that no two lie on each
// other, and returns how many cells the tracks and the arrows need.
func trackSpans(spans []*flowSpan, across bool) (map[*flowSpan]int, int) {
	first := 0
	if across || slices.ContainsFunc(spans, func(s *flowSpan) bool { return s.tail }) {
		first = 1 // for the arrows that point back, and so that no line lies at a box
	}
	nets := netsOf(spans)
	most := first
	var set []*flowNet
	for range 2 { // the second time all others are known
		for _, n := range nets {
			if n.from == n.to {
				continue
			}
			n.findTrack(set, first, len(nets))
			most = max(most, n.track+1)
			if !slices.Contains(set, n) {
				set = append(set, n)
			}
		}
	}
	out := map[*flowSpan]int{}
	for _, n := range nets {
		for _, s := range n.spans {
			out[s] = n.track
		}
	}
	return out, max(most+1, 2)
}

func (n *flowNet) findTrack(others []*flowNet, first, most int) {
	n.track = first
	for !n.fits(others, true) && n.track < first+most {
		n.track++
	}
	if n.fits(others, true) {
		return
	}
	for n.track = first; !n.fits(others, false); { // two that each want to be above the other
		n.track++
	}
}

// fits reports whether n can be on its track: nothing else is there, and if it is to be
// clear, no line that comes from above on one of its columns ends below one that goes
// down on it.
func (n *flowNet) fits(others []*flowNet, clear bool) bool {
	for _, o := range others {
		if o == n {
			continue
		}
		if o.track == n.track && n.from <= o.to && o.from <= n.to {
			return false
		}
		if !clear {
			continue
		}
		for _, s := range n.spans {
			for _, t := range o.spans {
				if s.pa == t.pb && s.pa != s.pb && n.track >= o.track || s.pb == t.pa && t.pa != t.pb && o.track >= n.track {
					return false
				}
			}
		}
	}
	return true
}
