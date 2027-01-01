package ui

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// The memory graph view: /memory graph opens it over the whole screen in the
// fullscreen renderer (a 3D overview, a node explorer and a timeline), and
// prints one still frame in the classic renderer. ui cannot import memory,
// so the slash command adapts memory.GraphReader to MemoryGraphSource.

// MemoryGraphQuery is what the view asks the memory graph for; it mirrors
// the fields of memory.GraphQuery the view sets.
type MemoryGraphQuery struct {
	AsOf               time.Time
	IncludeInvalidated bool
	// Origin is "", "local" or "server".
	Origin string
	Search string
	// FocusID or FocusName selects an ego network of Depth hops.
	FocusID, FocusName string
	Depth              int
}

// MemoryGraphNode is one entity, ranked by the source (most important first).
type MemoryGraphNode struct {
	ID, Name string
	Degree   int
	// Local and Server report the origins of the entity's facts.
	Local, Server bool
}

// MemoryGraphFact is one fact between two nodes of the snapshot.
type MemoryGraphFact struct {
	ID, From, To   string
	Relation, Text string
	ValidFrom      time.Time
	InvalidatedAt  *time.Time
	Server         bool
}

// MemoryGraph is one snapshot of the memory graph.
type MemoryGraph struct {
	Nodes []MemoryGraphNode
	Facts []MemoryGraphFact
	// HiddenFacts counts the facts the source left out with the nodes it cut.
	HiddenFacts int
	// From and To span every fact of the selected origin, for the timeline.
	From, To time.Time
}

// MemoryGraphSource answers the view's queries. A focus that names no entity
// returns ErrGraphFocus.
type MemoryGraphSource func(ctx context.Context, q MemoryGraphQuery) (MemoryGraph, error)

// MemoryGraphKeys are the keys of the interactive memory graph, listed by
// "?" inside it and under /help.
var MemoryGraphKeys = []HelpKey{
	{Keys: "←/→/↑/↓", Does: "rotate the 3D view; move between neighbours in the explorer"},
	{Keys: "drag", Does: "rotate the 3D view"},
	{Keys: "+/- · wheel", Does: "zoom"},
	{Keys: "r", Does: "reset the view"},
	{Keys: "tab", Does: "switch between the 3D overview and the node explorer"},
	{Keys: "click · enter", Does: "select a node · open the selected node in the explorer"},
	{Keys: "backspace", Does: "back to the previous node"},
	{Keys: "/", Does: "search names and facts (an empty search clears it)"},
	{Keys: "t", Does: "timeline: every fact, superseded ones dotted"},
	{Keys: "[ ]  { }", Does: "move the time cursor a step, or a big step"},
	{Keys: "o", Does: "origin filter: all, local, server"},
	{Keys: "?", Does: "show or hide these keys"},
	{Keys: "q · esc", Does: "close"},
}

// memoryGraphGroups name the node groups: the origins of an entity's facts.
var memoryGraphGroups = []string{"local", "server", "both"}

// memoryGraphOrigins is the origin filter cycle; "" keeps both.
var memoryGraphOrigins = [...]string{"", "local", "server"}

const (
	memoryGraphHops = 2
	memoryGraphSeed = 1
	// memoryGraphEdgesPerNode caps the edges drawn; more turn the picture
	// into a hairball and slow the layout.
	memoryGraphEdgesPerNode = 4
	// memoryGraphFrame paces the layout animation (about 30 fps); it runs
	// only until the layout converges.
	memoryGraphFrame = 33 * time.Millisecond
	memoryGraphSteps = 6
	// memoryGraphDebounce waits for the time cursor to rest before asking
	// again; memoryGraphLoading is how long a query runs before the status
	// says so.
	memoryGraphDebounce = 150 * time.Millisecond
	memoryGraphLoading  = 150 * time.Millisecond
	memoryGraphFactRows = 3
	minGraphRows        = 3 // of the picture, or there is none
	maxGraphSearchRunes = 120
	timelineSteps       = 40
	timelineBigSteps    = 8
	stillHeightPercent  = 80
)

func memoryNodeGroup(n MemoryGraphNode) int {
	switch {
	case n.Local && n.Server:
		return 2
	case n.Server:
		return 1
	}
	return 0
}

// mapMemoryGraph turns a snapshot into the engine's graph. In timeline mode
// only the facts that had started by cursor are kept, and a fact
// invalidated by then is superseded (drawn dotted); a node left without
// facts is dropped unless it is keep (the explorer's centre), and a node
// whose facts are all superseded is dim. Edges are capped at
// memoryGraphEdgesPerNode per node, the selected node's facts first, then
// current ones; hidden counts the facts not drawn.
func mapMemoryGraph(m MemoryGraph, timeline bool, cursor time.Time, sel, keep string) (g Graph, hidden int) {
	at := timeline && !cursor.IsZero()
	const touched, hasCurrent = 1, 2
	use := make(map[string]uint8, len(m.Nodes))
	shown := make([]int, 0, len(m.Facts))
	current := make([]bool, len(m.Facts))
	for i, f := range m.Facts {
		if at && f.ValidFrom.After(cursor) {
			continue
		}
		cur := f.InvalidatedAt == nil || (at && f.InvalidatedAt.After(cursor))
		current[i] = cur
		mark := uint8(touched)
		if cur {
			mark |= hasCurrent
		}
		use[f.From] |= mark
		use[f.To] |= mark
		shown = append(shown, i)
	}
	g = Graph{Groups: memoryGraphGroups, Nodes: make([]GraphNode, 0, len(m.Nodes))}
	for _, n := range m.Nodes {
		u, ok := use[n.ID]
		if timeline && !ok && n.ID != keep {
			continue
		}
		g.Nodes = append(g.Nodes, GraphNode{ID: n.ID, Label: n.Name, Group: memoryNodeGroup(n), Weight: n.Degree, Dim: ok && u&hasCurrent == 0})
	}
	limit := memoryGraphEdgesPerNode * len(g.Nodes)
	g.Edges = make([]GraphEdge, 0, min(limit, len(shown)))
	// Three passes keep the selected node's facts, then current ones, then
	// superseded ones, each in the source's order.
	for pass := range 3 {
		for _, i := range shown {
			if len(g.Edges) >= limit {
				break
			}
			f := m.Facts[i]
			hi := sel != "" && (f.From == sel || f.To == sel)
			p := 2
			switch {
			case hi:
				p = 0
			case current[i]:
				p = 1
			}
			if p == pass {
				g.Edges = append(g.Edges, GraphEdge{From: f.From, To: f.To, Label: f.Relation, Current: current[i], Highlight: hi})
			}
		}
	}
	return g, len(shown) - len(g.Edges) + m.HiddenFacts
}

// sameShape reports whether a and b draw the same nodes and lines, apart
// from which edges are highlighted.
func sameShape(a, b Graph) bool {
	if len(a.Nodes) != len(b.Nodes) || len(a.Edges) != len(b.Edges) {
		return false
	}
	for i := range a.Nodes {
		if a.Nodes[i] != b.Nodes[i] {
			return false
		}
	}
	for i, e := range a.Edges {
		f := b.Edges[i]
		if e.From != f.From || e.To != f.To || e.Label != f.Label || e.Current != f.Current {
			return false
		}
	}
	return true
}

type memoryGraphMode uint8

const (
	graphOverview memoryGraphMode = iota
	graphExplorer
)

// memoryGraphView is the state of the interactive view. Its methods are
// called from one goroutine (runMemoryGraph's loop); queries run elsewhere
// and come back through apply.
type memoryGraphView struct {
	st Styles
	r  *GraphRenderer

	// What is asked for.
	mode      memoryGraphMode
	focus     string // explorer centre (a node ID)
	focusName string // the centre asked for by name, until its ID is known
	history   []string
	search    string
	origin    int
	timeline  bool
	cursor    time.Time
	sel       string
	// selectFirst selects the first node of the next snapshot (a search's
	// best match).
	selectFirst bool

	// The last snapshot.
	data  MemoryGraph
	names map[string]string
	marks []TimelineMark

	// What is drawn. The layouts keep their graph's edge slice, so flipping
	// Highlight in g3 or gEgo shows in the next frame without a relayout.
	g3       Graph
	layout   *Layout
	cam      Camera
	zoomed   bool
	gEgo     Graph
	ego      *EgoLayout
	egoFocus string
	ring     []string // the explorer centre's neighbours, in ring order
	hidden   int
	frame    *GraphFrame
	frameTop int // screen row of the frame's first line

	// Input and status.
	searching bool
	typed     []rune
	help      bool
	loading   bool
	loaded    bool
	notice    string
	// want asks the loop for a query now, debounce for one once the time
	// cursor rests.
	want, debounce bool
	drag           struct {
		on, moved bool
		x, y      int
	}

	w, h   int
	rows   []string
	title  string
	chrome []string
	dirty  bool
}

func newMemoryGraphView(st Styles, q MemoryGraphQuery) *memoryGraphView {
	v := &memoryGraphView{st: st, r: NewGraphRenderer(st), cam: NewCamera(), dirty: true, want: true}
	switch {
	case q.FocusID != "":
		v.mode, v.focus, v.sel = graphExplorer, q.FocusID, q.FocusID
	case q.FocusName != "":
		v.mode, v.focusName = graphExplorer, q.FocusName
	default:
		v.search = q.Search
		v.selectFirst = q.Search != ""
	}
	return v
}

// query is the snapshot the current state shows.
func (v *memoryGraphView) query() MemoryGraphQuery {
	q := MemoryGraphQuery{Origin: memoryGraphOrigins[v.origin]}
	if v.timeline {
		q.IncludeInvalidated, q.AsOf = true, v.cursor
	}
	if v.mode == graphExplorer {
		q.FocusID, q.Depth = v.focus, memoryGraphHops
		if q.FocusID == "" {
			q.FocusName = v.focusName
		}
		return q
	}
	q.Search = v.search
	return q
}

// apply installs a query's answer.
func (v *memoryGraphView) apply(m MemoryGraph, err error) {
	v.loading, v.loaded, v.dirty = false, true, true
	if err != nil {
		if errors.Is(err, ErrGraphFocus) && v.mode == graphExplorer {
			v.notice = "that entity is no longer in memory"
			if v.focusName != "" {
				v.notice = "no memory entity named " + strconv.Quote(v.focusName)
			}
			v.mode, v.focus, v.focusName, v.ego = graphOverview, "", "", nil
			v.want = true
			return
		}
		v.notice = "memory graph: " + oneLine(err.Error())
		return
	}
	v.data = m
	v.names = make(map[string]string, len(m.Nodes))
	for _, n := range m.Nodes {
		v.names[n.ID] = n.Name
	}
	v.marks = v.marks[:0]
	for _, f := range m.Facts {
		v.marks = append(v.marks, TimelineMark{At: f.ValidFrom})
		if f.InvalidatedAt != nil {
			v.marks = append(v.marks, TimelineMark{At: *f.InvalidatedAt, End: true})
		}
	}
	if v.timeline {
		v.cursor = clampTime(v.cursor, m.From, m.To)
	}
	_, selKnown := v.names[v.sel]
	switch v.mode {
	case graphExplorer:
		if v.focus == "" && len(m.Nodes) > 0 {
			v.focus, v.sel = m.Nodes[0].ID, m.Nodes[0].ID
			selKnown = true
		}
		v.focusName = ""
		if !selKnown {
			v.sel = v.focus
		}
	default:
		if v.selectFirst || !selKnown {
			v.sel = ""
			if len(m.Nodes) > 0 {
				v.sel = m.Nodes[0].ID
			}
		}
		v.selectFirst = false
	}
	v.remap()
}

// clampTime keeps t inside [from, to]; a zero t starts at the latest instant.
func clampTime(t, from, to time.Time) time.Time {
	switch {
	case t.IsZero() || t.After(to):
		return to
	case t.Before(from):
		return from
	}
	return t
}

// remap maps the snapshot again after the selection or the time cursor
// moved, and lays it out: the same shape keeps the layout, a new one warms
// a fresh layout from the old positions.
func (v *memoryGraphView) remap() {
	v.dirty = true
	if v.mode == graphExplorer {
		g, hidden := mapMemoryGraph(v.data, v.timeline, v.cursor, v.sel, v.focus)
		v.hidden = hidden
		if v.ego != nil && v.egoFocus == v.focus && sameShape(v.gEgo, g) {
			copyHighlight(v.gEgo, g)
		} else {
			ego, err := NewEgoLayout(g, v.focus, memoryGraphHops)
			if err != nil {
				v.ego, v.ring = nil, nil
				return
			}
			v.ego, v.gEgo, v.egoFocus = ego, g, v.focus
		}
		v.ring = egoRing(v.gEgo, v.focus)
		return
	}
	g, hidden := mapMemoryGraph(v.data, v.timeline, v.cursor, v.sel, "")
	v.hidden = hidden
	if v.layout != nil && sameShape(v.g3, g) {
		copyHighlight(v.g3, g)
		return
	}
	l := NewLayout(g, memoryGraphSeed)
	if v.layout != nil {
		l.Warm(v.layout)
	}
	v.layout, v.g3 = l, g
	v.fit()
}

func copyHighlight(dst, src Graph) {
	for i := range dst.Edges {
		dst.Edges[i].Highlight = src.Edges[i].Highlight
	}
}

// egoRing lists focus's neighbours the way the explorer's first ring orders
// them: heavier first, then by ID.
func egoRing(g Graph, focus string) []string {
	weight := make(map[string]int, len(g.Nodes))
	for _, n := range g.Nodes {
		weight[n.ID] = n.Weight
	}
	var ring []string
	for _, e := range g.Edges {
		other := ""
		switch focus {
		case e.From:
			other = e.To
		case e.To:
			other = e.From
		}
		if _, ok := weight[other]; ok && other != focus && !slices.Contains(ring, other) {
			ring = append(ring, other)
		}
	}
	slices.SortFunc(ring, func(a, b string) int {
		if c := cmp.Compare(weight[b], weight[a]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return ring
}

// animating reports whether the 3D layout is still converging.
func (v *memoryGraphView) animating() bool {
	return v.mode == graphOverview && v.layout != nil && !v.layout.Done()
}

// step advances the layout one frame and fits the camera once it settles.
func (v *memoryGraphView) step() {
	if v.layout == nil {
		return
	}
	if v.layout.Step(memoryGraphSteps) {
		v.fit()
	}
}

// fit frames the settled layout unless the user zoomed.
func (v *memoryGraphView) fit() {
	if v.layout == nil || !v.layout.Done() || v.zoomed {
		return
	}
	v.ensureChrome()
	v.cam.Fit(v.layout, v.frameWidth(), max(1, v.graphHeight()))
}

// ensureChrome rebuilds the title and bottom rows after a state change; when
// their height changed, the picture is framed again.
func (v *memoryGraphView) ensureChrome() {
	if !v.dirty {
		return
	}
	v.dirty = false
	n := len(v.chrome)
	v.buildChrome()
	if len(v.chrome) != n {
		v.fit()
	}
}

func (v *memoryGraphView) frameWidth() int { return max(1, v.w-1) }

// graphHeight is the rows left for the picture under the title and above
// the bottom rows.
func (v *memoryGraphView) graphHeight() int {
	return v.h - 1 - len(v.chrome)
}

func (v *memoryGraphView) resize(w, h int) {
	if w == v.w && h == v.h {
		return
	}
	v.w, v.h, v.dirty = w, h, true
	v.ensureChrome()
	v.fit()
}

// handle applies one key or mouse event and reports whether the view closes.
func (v *memoryGraphView) handle(ev inputEvent) bool {
	if v.notice != "" {
		v.notice, v.dirty = "", true
	}
	if v.searching {
		v.handleSearch(ev)
		return false
	}
	switch ev.kind {
	case keyEscape, keyCtrlC, keyCtrlD:
		return true
	case keyMouse:
		v.mouse(ev.mouse)
	case keyLeft, keyRight, keyUp, keyDown:
		v.arrow(ev.kind)
	case keyTab:
		v.toggleMode()
	case keyEnter:
		v.open(v.sel)
	case keyBackspace:
		v.back()
	case keyText:
		for _, r := range ev.text {
			if v.searching {
				v.addSearchRune(r)
				continue
			}
			if v.typedKey(r) {
				return true
			}
		}
	}
	return false
}

// typedKey handles one typed character and reports whether it closes the view.
func (v *memoryGraphView) typedKey(r rune) bool {
	switch r {
	case 'q', 'Q':
		return true
	case '+', '=':
		v.zoom(1.25)
	case '-', '_':
		v.zoom(0.8)
	case 'r':
		v.cam.Reset()
		v.zoomed = false
		v.fit()
	case '/':
		v.searching, v.typed, v.dirty = true, []rune(v.search), true
	case 't':
		v.timeline = !v.timeline
		if v.timeline {
			v.cursor = clampTime(v.cursor, v.data.From, v.data.To)
		}
		v.want, v.dirty = true, true
	case '[', ']', '{', '}':
		v.moveCursor(r)
	case 'o':
		v.origin = (v.origin + 1) % len(memoryGraphOrigins)
		v.want, v.dirty = true, true
	case '?':
		v.help, v.dirty = !v.help, true
	}
	return false
}

func (v *memoryGraphView) zoom(f float64) {
	if v.mode != graphOverview {
		return
	}
	v.cam.Zoom(f)
	v.zoomed = true
}

// moveCursor moves the time cursor a fortieth of the range ([ ]) or an
// eighth ({ }), then asks again once it rests.
func (v *memoryGraphView) moveCursor(r rune) {
	span := v.data.To.Sub(v.data.From)
	if !v.timeline || span <= 0 {
		return
	}
	step := span / timelineSteps
	if r == '{' || r == '}' {
		step = span / timelineBigSteps
	}
	if r == '[' || r == '{' {
		step = -step
	}
	v.cursor = clampTime(v.cursor.Add(step), v.data.From, v.data.To)
	v.debounce, v.dirty = true, true
}

func (v *memoryGraphView) arrow(k keyKind) {
	if v.mode == graphOverview {
		switch k {
		case keyLeft:
			v.cam.Rotate(-0.15, 0)
		case keyRight:
			v.cam.Rotate(0.15, 0)
		case keyUp:
			v.cam.Rotate(0, -0.1)
		case keyDown:
			v.cam.Rotate(0, 0.1)
		}
		return
	}
	if len(v.ring) == 0 {
		return
	}
	i := slices.Index(v.ring, v.sel)
	switch {
	case k == keyRight || k == keyDown:
		i = (i + 1) % len(v.ring)
	case i < 0:
		i = len(v.ring) - 1
	default:
		i = (i + len(v.ring) - 1) % len(v.ring)
	}
	v.selectNode(v.ring[i])
}

func (v *memoryGraphView) selectNode(id string) {
	if id == v.sel {
		return
	}
	v.sel = id
	v.remap()
}

// open shows the explorer around id, remembering where it came from.
func (v *memoryGraphView) open(id string) {
	if id == "" || (v.mode == graphExplorer && id == v.focus) {
		return
	}
	prev := ""
	if v.mode == graphExplorer {
		prev = v.focus
	}
	v.history = append(v.history, prev)
	v.explore(id)
}

func (v *memoryGraphView) explore(id string) {
	v.mode, v.focus, v.sel, v.ego, v.ring = graphExplorer, id, id, nil, nil
	v.want, v.dirty = true, true
}

func (v *memoryGraphView) overview() {
	if v.mode == graphExplorer && v.focus != "" {
		v.sel = v.focus
	}
	v.mode, v.focus = graphOverview, ""
	v.want, v.dirty = true, true
}

// back returns to the node shown before the last open; with none left the
// explorer goes back to the overview.
func (v *memoryGraphView) back() {
	if n := len(v.history); n > 0 {
		prev := v.history[n-1]
		v.history = v.history[:n-1]
		if prev == "" {
			v.overview()
			return
		}
		v.explore(prev)
		return
	}
	if v.mode == graphExplorer {
		v.overview()
	}
}

func (v *memoryGraphView) toggleMode() {
	if v.mode == graphExplorer {
		v.overview()
		return
	}
	if v.sel != "" {
		v.explore(v.sel)
	}
}

// mouse: the wheel zooms, a drag rotates, a click selects the node under it.
func (v *memoryGraphView) mouse(m mouseEvent) {
	switch {
	case m.wheel != 0:
		f := 1.15
		if m.wheel > 0 {
			f = 1 / f
		}
		v.zoom(f)
	case m.press:
		v.drag.on, v.drag.moved, v.drag.x, v.drag.y = true, false, m.x, m.y
	case m.drag:
		if !v.drag.on {
			v.drag.on, v.drag.x, v.drag.y = true, m.x, m.y
		}
		if v.mode == graphOverview {
			v.cam.Rotate(float64(m.x-v.drag.x)*0.06, float64(m.y-v.drag.y)*0.12)
		}
		v.drag.moved = v.drag.moved || m.x != v.drag.x || m.y != v.drag.y
		v.drag.x, v.drag.y = m.x, m.y
	case m.release:
		click := v.drag.on && !v.drag.moved
		v.drag.on = false
		if click && v.frame != nil {
			if id, ok := v.frame.NodeAt(m.x-1, m.y-1-v.frameTop); ok {
				v.selectNode(id)
				v.dirty = true
			}
		}
	}
}

func (v *memoryGraphView) handleSearch(ev inputEvent) {
	v.dirty = true
	switch ev.kind {
	case keyEscape, keyCtrlC, keyCtrlD:
		v.searching, v.typed = false, nil
	case keyEnter:
		v.searching = false
		v.search = strings.TrimSpace(string(v.typed))
		v.typed = nil
		v.history = v.history[:0]
		v.mode, v.focus, v.selectFirst = graphOverview, "", true
		v.want = true
	case keyBackspace:
		if len(v.typed) == 0 {
			v.searching = false
			return
		}
		v.typed = typedQuery(v.typed, ev)
	default:
		v.typed = typedQuery(v.typed, ev)
		v.typed = v.typed[:min(len(v.typed), maxGraphSearchRunes)]
	}
}

func (v *memoryGraphView) addSearchRune(r rune) {
	if r == '\n' || r == '\t' {
		r = ' '
	}
	if unicode.IsPrint(r) && len(v.typed) < maxGraphSearchRunes {
		v.typed = append(v.typed, r)
		v.dirty = true
	}
}

// render composes the screen rows: the title, the picture and the bottom
// rows. The rows slice is reused; only the engine allocates per frame.
func (v *memoryGraphView) render() []string {
	v.ensureChrome()
	v.rows = append(v.rows[:0], v.title)
	gh := v.graphHeight()
	v.frame, v.frameTop = nil, 1
	switch {
	case gh < minGraphRows:
		v.rows = append(v.rows[:0], v.st.Dim("  "+refitHint(v.frameWidth()-2, "the terminal is too small for the memory graph · q to close")))
		return v.rows
	case !v.loaded:
		v.rows = v.centered(gh, []string{v.st.Dim("loading…")})
	case len(v.data.Nodes) == 0 && v.mode == graphOverview:
		v.rows = v.centered(gh, v.emptyLines())
	case v.mode == graphExplorer && v.ego != nil:
		v.frame = v.r.RenderEgo(v.ego, GraphFrameOptions{Width: v.frameWidth(), Height: gh, Focus: v.egoSel()})
		v.rows = append(v.rows, v.frame.Lines...)
	case v.mode == graphOverview && v.layout != nil:
		v.frame = v.r.Render3D(v.layout, v.cam, GraphFrameOptions{Width: v.frameWidth(), Height: gh, Focus: v.sel})
		v.rows = append(v.rows, v.frame.Lines...)
	}
	for len(v.rows) < 1+gh {
		v.rows = append(v.rows, "")
	}
	return append(v.rows, v.chrome...)
}

// egoSel is the explorer's selected neighbour; the centre is always labelled.
func (v *memoryGraphView) egoSel() string {
	if v.sel == v.focus {
		return ""
	}
	return v.sel
}

func (v *memoryGraphView) centered(h int, lines []string) []string {
	top := max(0, (h-len(lines))/2)
	for range top {
		v.rows = append(v.rows, "")
	}
	for _, ln := range lines {
		pad := max(0, (v.frameWidth()-visibleWidth(ln))/2)
		v.rows = append(v.rows, strings.Repeat(" ", pad)+clipStyled(ln, v.frameWidth()))
	}
	return v.rows
}

func (v *memoryGraphView) emptyLines() []string {
	if v.search != "" || v.origin != 0 || v.timeline {
		return []string{v.st.Bold("Nothing matches"), "", v.st.Dim(v.filterText() + " · / changes the search, o the origin")}
	}
	return memoryGraphEmpty(v.st, v.frameWidth())
}

// memoryGraphEmpty explains an empty memory graph in rows of at most w columns.
func memoryGraphEmpty(st Styles, w int) []string {
	rows := []string{st.Bold("No memory facts yet"), ""}
	rows = append(rows, styledRows("kode notes a fact when it learns something worth keeping.", max(1, w), st.Plain)...)
	return append(rows, styledRows("Ask it to remember something, then open /memory graph again.", max(1, w), st.Dim)...)
}

func (v *memoryGraphView) filterText() string {
	var parts []string
	if v.search != "" {
		parts = append(parts, "search "+strconv.Quote(oneLine(v.search)))
	}
	if o := memoryGraphOrigins[v.origin]; o != "" {
		parts = append(parts, "origin "+o)
	}
	if v.timeline {
		parts = append(parts, "timeline")
	}
	return strings.Join(parts, " · ")
}

// buildChrome lays out the title and the bottom rows for the current state.
func (v *memoryGraphView) buildChrome() {
	w := v.frameWidth()
	name := "3D overview"
	if v.mode == graphExplorer {
		name = "explorer"
		if n := v.names[v.focus]; n != "" {
			name += ": " + oneLine(n)
		}
	}
	if v.timeline {
		name += " · timeline"
	}
	hint := "? keys · q close"
	left := " " + v.st.Bold("Memory graph") + v.st.Dim(" · ") + name
	if visibleWidth(left)+2+uniseg.StringWidth(hint) > w {
		hint = "q close" // the title gives way to it
		left = clipStyled(left, max(1, w-2-len(hint)))
	}
	v.title = clipStyled(left+strings.Repeat(" ", max(2, w-visibleWidth(left)-uniseg.StringWidth(hint)))+v.st.Dim(hint), w)

	v.chrome = v.chrome[:0]
	v.chrome = append(v.chrome, RenderLegend(v.st, w, memoryGraphGroups))
	if v.timeline {
		v.chrome = append(v.chrome, RenderTimeline(v.st, w, v.data.From, v.data.To, v.cursor, v.marks))
	}
	v.chrome = append(v.chrome, v.st.Dim(ellipsize(v.statusText(), w)))
	info := len(v.chrome)
	switch {
	case v.searching:
		typed := "  " + v.st.Accent("/ ") + TermSafe(string(v.typed)) + v.st.Accent("▏")
		hint := fitHint(max(len("esc to cancel"), w-visibleWidth(typed)-2), "", "enter to search", "esc to cancel")
		v.chrome = append(v.chrome, clipStyled(typed, max(1, w-2-uniseg.StringWidth(hint)))+v.st.Dim("  "+hint))
	case v.help:
		most := max(1, v.h-1-minGraphRows-len(v.chrome))
		for ln := range strings.SplitSeq(FormatKeyList(MemoryGraphKeys, w, most, "/help graph lists all"), "\n") {
			v.chrome = append(v.chrome, ln)
		}
	default:
		v.chrome = append(v.chrome, v.factLines(w)...)
	}
	// The rows under the status keep one height, so selecting another node
	// or searching does not move the picture.
	for len(v.chrome) < info+memoryGraphFactRows {
		v.chrome = append(v.chrome, "")
	}
}

// statusText is "N nodes · M facts · +X hidden · origin all · 2026-06-30".
func (v *memoryGraphView) statusText() string {
	g := v.g3
	if v.mode == graphExplorer {
		g = v.gEgo
	}
	parts := []string{
		pluralCount(len(g.Nodes), "node", "nodes"),
		pluralCount(len(g.Edges), "fact", "facts"),
	}
	if v.hidden > 0 {
		parts = append(parts, "+"+FormatInt(v.hidden)+" hidden")
	}
	origin := memoryGraphOrigins[v.origin]
	if origin == "" {
		origin = "all"
	}
	parts = append(parts, "origin "+origin)
	at := v.data.To
	if v.timeline {
		at = v.cursor
	}
	if !at.IsZero() {
		parts = append(parts, at.Local().Format(time.DateOnly))
	}
	if v.search != "" {
		parts = append(parts, "search "+strconv.Quote(oneLine(v.search)))
	}
	switch {
	case v.loading:
		parts = append(parts, "loading…")
	case v.notice != "":
		parts = append(parts, v.notice)
	}
	return "  " + strings.Join(parts, " · ")
}

func pluralCount(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return FormatInt(n) + " " + many
}

// factLines are the selected node's top facts: current ones first, newest
// first, one row each.
func (v *memoryGraphView) factLines(w int) []string {
	switch {
	case len(v.data.Facts) == 0:
		return nil
	case v.sel == "":
		return []string{v.st.Dim("  click a node to select it · enter opens the explorer")}
	}
	at := v.timeline && !v.cursor.IsZero()
	type ranked struct {
		f   MemoryGraphFact
		cur bool
	}
	var top []ranked
	for _, f := range v.data.Facts {
		if (f.From != v.sel && f.To != v.sel) || (at && f.ValidFrom.After(v.cursor)) {
			continue
		}
		top = append(top, ranked{f: f, cur: f.InvalidatedAt == nil || (at && f.InvalidatedAt.After(v.cursor))})
	}
	slices.SortStableFunc(top, func(a, b ranked) int {
		if a.cur != b.cur {
			if a.cur {
				return -1
			}
			return 1
		}
		return b.f.ValidFrom.Compare(a.f.ValidFrom)
	})
	lines := []string{"  " + v.st.Accent(oneLine(v.names[v.sel]))}
	for _, r := range top[:min(len(top), memoryGraphFactRows-1)] {
		lines = append(lines, factRow(v.st, r.f, v.names, r.cur, w))
	}
	if len(top) == 0 {
		lines = append(lines, v.st.Dim("    no facts at this time"))
	}
	return lines
}

// factRow is one fact: "subject relation object — text · origin · date",
// cut to w.
func factRow(st Styles, f MemoryGraphFact, names map[string]string, current bool, w int) string {
	main := oneLine(names[f.From] + " " + f.Relation + " " + names[f.To])
	if text := oneLine(f.Text); text != "" && text != main {
		main += " — " + text
	}
	origin := "local"
	if f.Server {
		origin = "server"
	}
	meta := " · " + origin
	if !f.ValidFrom.IsZero() {
		meta += " · " + f.ValidFrom.Local().Format(time.DateOnly)
	}
	if !current {
		meta += " · superseded"
	}
	main, meta = fitLabel(main, meta, max(1, w-4))
	if !current {
		return "    " + st.Dim(main+meta)
	}
	return "    " + main + st.Dim(meta)
}

// MemoryGraphStill draws one still frame of the memory graph for the classic
// renderer and pipes, width x height plus a legend and a status row: the
// explorer around q's focus, or the 3D overview fitted to the frame. It
// returns ErrGraphFocus when the focus names no entity.
func MemoryGraphStill(ctx context.Context, st Styles, src MemoryGraphSource, q MemoryGraphQuery, width, height int) ([]string, error) {
	if q.FocusID != "" || q.FocusName != "" {
		q.Depth = memoryGraphHops
	}
	m, err := src(ctx, q)
	if err != nil {
		return nil, err
	}
	width, height = max(20, width), max(6, height)
	if len(m.Nodes) == 0 {
		return memoryGraphEmpty(st, width), nil
	}
	v := &memoryGraphView{st: st, data: m, w: width + 1, h: height}
	focus := ""
	if q.FocusID != "" || q.FocusName != "" {
		focus = m.Nodes[0].ID
	}
	g, hidden := mapMemoryGraph(m, false, time.Time{}, focus, focus)
	v.hidden = hidden
	r := NewGraphRenderer(st)
	var f *GraphFrame
	if focus != "" {
		ego, err := NewEgoLayout(g, focus, memoryGraphHops)
		if err != nil {
			return nil, err
		}
		v.mode, v.gEgo = graphExplorer, g
		f = r.RenderEgo(ego, GraphFrameOptions{Width: width, Height: height})
	} else {
		l := NewLayout(g, memoryGraphSeed)
		for !l.Step(layoutMaxIter) {
		}
		cam := NewCamera()
		cam.Fit(l, width, height)
		v.g3 = g
		f = r.Render3D(l, cam, GraphFrameOptions{Width: width, Height: height})
	}
	lines := slices.Clone(f.Lines)
	return append(lines, RenderLegend(st, width, memoryGraphGroups), st.Dim(ellipsize(v.statusText(), width))), nil
}

// SetModernGraph has the memory graph drawn as a picture, where the terminal shows
// pictures in cells.
func (p *Prompter) SetModernGraph(on bool) { p.modernGraph.Store(on) }

// pictures is what knows how the terminal shows pictures, nil when nothing does.
func (p *Prompter) pictures() *linker {
	if p.activity == nil {
		return nil
	}
	return p.activity.r.links
}

// ShowMemoryGraph opens the interactive memory graph over the whole screen
// when the fullscreen renderer is on, and reports true once it is closed.
// Otherwise it prints one still frame (80% of the terminal height) and
// reports false. A focus naming no entity returns ErrGraphFocus.
func (p *Prompter) ShowMemoryGraph(ctx context.Context, src MemoryGraphSource, q MemoryGraphQuery) (shown bool, err error) {
	if p.CanAnswer() && p.editor.screen.Active() {
		ctx, closeList := p.openList(ctx, true)
		defer closeList(&err)
		v := newMemoryGraphView(p.styles, q)
		lk := p.pictures()
		v.r.pictures = p.modernGraph.Load() && lk.imagesOn() && lk.inCells.Load()
		return true, p.editor.runMemoryGraph(ctx, v, src)
	}
	cols, rows := defaultTermWidth, 24
	if c, r, err := p.editor.tty.Size(); err == nil && c > 0 && r > 0 {
		cols, rows = c, r
	}
	lines, err := MemoryGraphStill(ctx, p.styles, src, q, cols-1, rows*stillHeightPercent/100)
	if err != nil {
		return false, err
	}
	_, err = io.WriteString(p.out, strings.Join(lines, "\n")+"\n")
	return false, err
}

// FormatMemoryGraphKeys lists the memory graph's keys for /help.
func FormatMemoryGraphKeys(width int) string {
	return FormatKeyList(MemoryGraphKeys, width, 0, "")
}

// runMemoryGraph runs the interactive view until it is closed. It owns the
// input like a dialog: a reader goroutine turns keys into events, queries
// run on their own goroutines under a context cancelled on close, and the
// layout animates at about 30 fps only until it converges, so an idle view
// costs no CPU. The rows are drawn as the screen's overlay, which hides the
// conversation and the input box until the view closes.
type memoryGraphAnswer struct {
	seq int
	g   MemoryGraph
	err error
}

type memoryGraphQueries struct {
	ctx      context.Context
	view     *memoryGraphView
	source   MemoryGraphSource
	answers  chan<- memoryGraphAnswer
	slow     *time.Timer
	wait     sync.WaitGroup
	seq      int
	inFlight bool
	cancel   func()
}

func newMemoryGraphQueries(
	ctx context.Context,
	view *memoryGraphView,
	source MemoryGraphSource,
	answers chan<- memoryGraphAnswer,
	slow *time.Timer,
) *memoryGraphQueries {
	return &memoryGraphQueries{
		ctx:     ctx,
		view:    view,
		source:  source,
		answers: answers,
		slow:    slow,
		cancel:  func() { /* no query is running yet */ },
	}
}

func (q *memoryGraphQueries) ask() {
	q.cancel()
	qctx, qcancel := context.WithCancel(q.ctx)
	q.cancel = qcancel
	q.seq++
	n, query := q.seq, q.view.query()
	q.inFlight = true
	q.wait.Add(1)
	go func() {
		defer q.wait.Done()
		defer crash.Recover()
		g, err := q.source(qctx, query)
		select {
		case q.answers <- memoryGraphAnswer{seq: n, g: g, err: err}:
		case <-qctx.Done():
		}
	}()
	q.slow.Reset(memoryGraphLoading)
}

func (q *memoryGraphQueries) accept(a memoryGraphAnswer) bool {
	if a.seq != q.seq {
		return false
	}
	q.inFlight = false
	q.slow.Stop()
	q.view.apply(a.g, a.err)
	return true
}

func (q *memoryGraphQueries) markSlowLoading() {
	if q.inFlight {
		q.view.loading, q.view.dirty = true, true
	}
}

func (e *Editor) runMemoryGraph(ctx context.Context, v *memoryGraphView, src MemoryGraphSource) error {
	e.lockInput()
	defer e.unlockInput()
	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return err
	}
	defer restore()

	viewCtx, cancel := context.WithCancel(ctx)
	keys := make(chan inputEvent)
	readErr := make(chan error, 1)
	readerDone := make(chan struct{})
	resized := make(chan struct{}, 1)
	answers := make(chan memoryGraphAnswer)
	slow := time.NewTimer(time.Hour)
	slow.Stop()
	queries := newMemoryGraphQueries(viewCtx, v, src, answers, slow)
	started := false
	defer func() {
		cancel()
		if started {
			<-readerDone
		}
		queries.wait.Wait()
		e.screen.setOnResize(e.resized)
		if v.r.pictures {
			e.screen.signal(graphPictureGone)
		}
		e.screen.clearOverlay()
	}()
	e.screen.setOnResize(func() {
		select {
		case resized <- struct{}{}:
		default:
		}
	})

	anim := time.NewTimer(time.Hour)
	anim.Stop()
	debounce := time.NewTimer(time.Hour)
	debounce.Stop()
	defer anim.Stop()
	defer debounce.Stop()
	defer slow.Stop()

	animating := false

	e.paintMemoryGraph(v)
	// Keys typed before the view was on screen are dropped, as for a
	// dialog, before the reader takes the input.
	e.dialogShownLocked()
	e.src.ctx = viewCtx
	started = true
	e.startMemoryGraphKeyReader(viewCtx, keys, readErr, readerDone)

	for {
		if v.want {
			v.want = false
			debounce.Stop()
			queries.ask()
		}
		if v.debounce {
			v.debounce = false
			debounce.Reset(memoryGraphDebounce)
		}
		if !animating && v.animating() {
			animating = true
			anim.Reset(memoryGraphFrame)
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-readErr:
			if errors.Is(err, io.EOF) || viewCtx.Err() != nil {
				return nil
			}
			return err
		case ev := <-keys:
			if v.handle(ev) {
				return nil
			}
		case a := <-answers:
			if !queries.accept(a) {
				continue
			}
		case <-anim.C:
			animating = false
			v.step()
		case <-debounce.C:
			queries.ask()
		case <-slow.C:
			queries.markSlowLoading()
		case <-resized:
		}
		e.paintMemoryGraph(v)
	}
}

func (e *Editor) startMemoryGraphKeyReader(
	viewCtx context.Context,
	keys chan<- inputEvent,
	readErr chan<- error,
	done chan<- struct{},
) {
	go func() {
		defer close(done)
		defer crash.Recover()
		for {
			ev, err := e.readKey()
			if err != nil {
				readErr <- err
				return
			}
			select {
			case keys <- ev:
			case <-viewCtx.Done():
				return
			}
		}
	}()
}

func (e *Editor) paintMemoryGraph(v *memoryGraphView) {
	v.resize(e.screen.size())
	rows := v.render()
	if v.frame != nil && v.frame.picture != "" {
		e.screen.signal(v.frame.picture)
	}
	e.screen.showOverlay(rows)
}
