package ui

import (
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

var updateGraphGolden = flag.Bool("graph.update", false, "rewrite testdata/graph golden frames")

var graphSGRPattern = regexp.MustCompile("\x1b\\[[0-9;]*m")

func graphPlain(s string) string { return graphSGRPattern.ReplaceAllString(s, "") }

// graphFixture is a small memory graph: people, a project and its tools,
// with superseded and highlighted facts.
func graphFixture() Graph {
	return Graph{
		Groups: []string{"person", "project", "tool"},
		Nodes: []GraphNode{
			{ID: "kode", Label: "kode", Group: 1, Weight: 7},
			{ID: "alice", Label: "alice", Group: 0, Weight: 4},
			{ID: "bob", Label: "bob", Group: 0, Weight: 2},
			{ID: "go", Label: "go toolchain", Group: 2, Weight: 3},
			{ID: "sqlite", Label: "modernc sqlite", Group: 2, Weight: 2},
			{ID: "uniseg", Label: "rivo/uniseg", Group: 2, Weight: 1},
			{ID: "travis", Label: "travis-ci", Group: 2, Weight: 2, Dim: true},
		},
		Edges: []GraphEdge{
			{From: "alice", To: "kode", Label: "works_on", Current: true},
			{From: "bob", To: "kode", Label: "works_on", Current: true},
			{From: "kode", To: "go", Label: "built_with", Current: true},
			{From: "kode", To: "sqlite", Label: "stores_in", Current: true},
			{From: "kode", To: "uniseg", Label: "measures_with", Current: true},
			{From: "alice", To: "go", Label: "prefers", Current: true},
			{From: "kode", To: "travis", Label: "ran_ci_on", Current: false},
			{From: "bob", To: "alice", Label: "reviews", Current: true, Highlight: true},
			{From: "alice", To: "travis", Label: "maintained", Current: false},
			{From: "alice", To: "nobody", Label: "dangling", Current: true},
		},
	}
}

func convergedLayout(t testing.TB, g Graph, seed uint64) *Layout {
	t.Helper()
	l := NewLayout(g, seed)
	for i := 0; !l.Step(10); i++ {
		if i > layoutMaxIter {
			t.Fatal("layout did not converge")
		}
	}
	return l
}

func checkGraphGolden(t *testing.T, name string, lines []string) {
	t.Helper()
	got := strings.Join(lines, "\n") + "\n"
	path := filepath.Join("testdata", "graph", name+".txt")
	if *updateGraphGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -graph.update to create it): %v", err)
	}
	if got != string(want) {
		t.Errorf("frame differs from %s (run with -graph.update after checking it)\ngot:\n%s\nwant:\n%s", path, got, want)
	}
}

func checkFrameWidth(t *testing.T, lines []string, w, h int) {
	t.Helper()
	if len(lines) != h {
		t.Fatalf("got %d lines, want %d", len(lines), h)
	}
	for i, ln := range lines {
		if got := uniseg.StringWidth(graphPlain(ln)); got != w {
			t.Fatalf("line %d is %d columns, want %d: %q", i, got, w, ln)
		}
	}
}

func TestGraphGolden(t *testing.T) {
	g := graphFixture()
	lay := convergedLayout(t, g, 1)
	ego, err := NewEgoLayout(g, "kode", 2)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		noColor bool
		w, h    int
		ego     bool
		focus   string
	}{
		{"overview-80x24-plain", true, 80, 24, false, "alice"},
		{"overview-80x24-color", false, 80, 24, false, "alice"},
		{"overview-50x20-plain", true, 50, 20, false, ""},
		{"explorer-80x24-plain", true, 80, 24, true, "go"},
		{"explorer-80x24-color", false, 80, 24, true, "go"},
		{"explorer-50x20-plain", true, 50, 20, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewGraphRenderer(NewStyles(tc.noColor))
			opt := GraphFrameOptions{Width: tc.w, Height: tc.h, Focus: tc.focus}
			var f *GraphFrame
			if tc.ego {
				f = r.RenderEgo(ego, opt)
			} else {
				cam := NewCamera()
				cam.Fit(lay, tc.w, tc.h)
				f = r.Render3D(lay, cam, opt)
			}
			checkFrameWidth(t, f.Lines, tc.w, tc.h)
			if tc.noColor && strings.Contains(strings.Join(f.Lines, ""), "\x1b") {
				t.Fatal("NO_COLOR frame contains escape sequences")
			}
			checkGraphGolden(t, tc.name, f.Lines)
		})
	}
	t.Run("timeline-and-legend", func(t *testing.T) {
		from := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
		to := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
		marks := []TimelineMark{
			{At: time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC)},
			{At: time.Date(2025, 9, 14, 0, 0, 0, 0, time.UTC)},
			{At: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), End: true},
			{At: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)},
		}
		cursor := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
		var lines []string
		for _, noColor := range []bool{true, false} {
			st := NewStyles(noColor)
			lines = append(lines,
				RenderTimeline(st, 80, from, to, cursor, marks),
				RenderTimeline(st, 50, from, to, cursor, marks),
				RenderLegend(st, 80, g.Groups),
				RenderLegend(st, 50, g.Groups))
		}
		for i, ln := range lines {
			if want := []int{80, 50, 80, 50}[i%4]; uniseg.StringWidth(graphPlain(ln)) != want {
				t.Fatalf("line %d is %d columns, want %d: %q", i, uniseg.StringWidth(graphPlain(ln)), want, ln)
			}
		}
		checkGraphGolden(t, "timeline-legend", lines)
	})
}

func TestGraphDeterministic(t *testing.T) {
	g := randomGraph(rand.New(rand.NewPCG(7, 7)), 120, 300)
	render := func() string {
		l := convergedLayout(t, g, 42)
		cam := NewCamera()
		cam.Rotate(0.4, -0.2)
		cam.Zoom(1.3)
		r := NewGraphRenderer(NewStyles(false))
		return strings.Join(r.Render3D(l, cam, GraphFrameOptions{Width: 100, Height: 30}).Lines, "\n")
	}
	if a, b := render(), render(); a != b {
		t.Fatal("same graph, seed and camera rendered different frames")
	}
	e1, _ := NewEgoLayout(g, g.Nodes[0].ID, 2)
	e2, _ := NewEgoLayout(g, g.Nodes[0].ID, 2)
	opt := GraphFrameOptions{Width: 90, Height: 30}
	a := strings.Join(NewGraphRenderer(NewStyles(true)).RenderEgo(e1, opt).Lines, "\n")
	b := strings.Join(NewGraphRenderer(NewStyles(true)).RenderEgo(e2, opt).Lines, "\n")
	if a != b {
		t.Fatal("same graph and focus gave different explorer frames")
	}
}

func TestGraphRotationChangesFrame(t *testing.T) {
	l := convergedLayout(t, graphFixture(), 1)
	r := NewGraphRenderer(NewStyles(true))
	opt := GraphFrameOptions{Width: 80, Height: 24}
	cam := NewCamera()
	before := strings.Join(r.Render3D(l, cam, opt).Lines, "\n")
	cam.Rotate(0.5, 0)
	turned := strings.Join(r.Render3D(l, cam, opt).Lines, "\n")
	if before == turned {
		t.Fatal("rotating the camera left the frame unchanged")
	}
	cam.Reset()
	if again := strings.Join(r.Render3D(l, cam, opt).Lines, "\n"); again != before {
		t.Fatal("Reset did not return to the default view")
	}
}

func randomGraph(rng *rand.Rand, nodes, edges int) Graph {
	g := Graph{Groups: []string{"a", "b", "c", "d", "e", "f", "g"}}
	words := []string{"memory", "graph", "kode", "東京", "café", "sqlite", "x", "a-very-long-entity-name-for-truncation", "ノード"}
	for i := range nodes {
		g.Nodes = append(g.Nodes, GraphNode{
			ID:    fmt.Sprintf("n%d", i),
			Label: words[rng.IntN(len(words))] + fmt.Sprint(i),
			Group: rng.IntN(len(g.Groups)),
			Dim:   rng.IntN(10) == 0,
		})
	}
	for range edges {
		a, b := rng.IntN(nodes), rng.IntN(nodes)
		g.Edges = append(g.Edges, GraphEdge{
			From: g.Nodes[a].ID, To: g.Nodes[b].ID, Label: "rel",
			Current: rng.IntN(5) != 0, Highlight: rng.IntN(20) == 0,
		})
		g.Nodes[a].Weight++
		g.Nodes[b].Weight++
	}
	return g
}

func TestGraphLabelsNeverOverlap(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 9))
	for iter := range 40 {
		g := randomGraph(rng, 5+rng.IntN(120), rng.IntN(250))
		w, h := 20+rng.IntN(110), 8+rng.IntN(35)
		focus := g.Nodes[rng.IntN(len(g.Nodes))].ID
		r := NewGraphRenderer(NewStyles(iter%2 == 0))
		opt := GraphFrameOptions{Width: w, Height: h, Focus: focus, MaxLabel: 4 + rng.IntN(20)}
		var f *GraphFrame
		if iter%3 == 0 {
			e, err := NewEgoLayout(g, focus, 1+rng.IntN(3))
			if err != nil {
				t.Fatal(err)
			}
			f = r.RenderEgo(e, opt)
		} else {
			l := NewLayout(g, uint64(iter))
			l.Step(5 + rng.IntN(100))
			cam := NewCamera()
			cam.Rotate(rng.Float64()*6, rng.Float64()-0.5)
			cam.Zoom(0.5 + rng.Float64()*2)
			f = r.Render3D(l, cam, opt)
		}
		checkFrameWidth(t, f.Lines, w, h)
		for i, a := range r.spans {
			for x := a.col; x < a.col+a.w; x++ {
				if r.cells[a.row*w+x].occ&occMark != 0 {
					t.Fatalf("iteration %d: label %+v covers a node mark at column %d", iter, a, x)
				}
			}
			for _, b := range r.spans[i+1:] {
				if a.row == b.row && a.col <= b.col+b.w && b.col <= a.col+a.w {
					t.Fatalf("iteration %d: labels %+v and %+v overlap or touch", iter, a, b)
				}
			}
		}
	}
}

func TestGraphFocusAlwaysLabelled(t *testing.T) {
	g := randomGraph(rand.New(rand.NewPCG(5, 5)), 300, 800)
	// The lightest node would be labelled last, so in a crowded frame only
	// the focus rule labels it.
	focus := slices.MinFunc(g.Nodes, func(a, b GraphNode) int { return a.Weight - b.Weight }).ID
	l := convergedLayout(t, g, 1)
	r := NewGraphRenderer(NewStyles(true))
	r.Render3D(l, NewCamera(), GraphFrameOptions{Width: 120, Height: 40, Focus: focus})
	if len(r.spans) == 0 || r.frame.nodes[r.spans[0].node].ID != focus {
		t.Fatalf("focus %s is not the first label: %+v", focus, r.spans[:min(3, len(r.spans))])
	}
	if !strings.Contains(strings.Join(r.frame.Lines, "\n"), string(graphFocusGlyph)) {
		t.Fatal("focus mark not drawn")
	}
}

func TestGraphHitMap(t *testing.T) {
	g := graphFixture()
	l := convergedLayout(t, g, 1)
	r := NewGraphRenderer(NewStyles(true))
	f := r.Render3D(l, NewCamera(), GraphFrameOptions{Width: 80, Height: 24})
	seen := map[[2]int]bool{}
	for i, p := range r.pts {
		cell := [2]int{p.x >> 1, p.y >> 2}
		if seen[cell] {
			t.Fatalf("fixture nodes share cell %v; pick another seed", cell)
		}
		seen[cell] = true
		if id, ok := f.NodeAt(cell[0], cell[1]); !ok || id != g.Nodes[i].ID {
			t.Errorf("NodeAt(%d, %d) = %q, %v; want %q", cell[0], cell[1], id, ok, g.Nodes[i].ID)
		}
	}
	for _, s := range r.spans {
		if id, ok := f.NodeAt(s.col, s.row); !ok || id != g.Nodes[s.node].ID {
			t.Errorf("label cell (%d, %d) maps to %q, want %q", s.col, s.row, id, g.Nodes[s.node].ID)
		}
	}
	for _, c := range [][2]int{{-1, 0}, {0, -1}, {80, 0}, {0, 24}} {
		if _, ok := f.NodeAt(c[0], c[1]); ok {
			t.Errorf("NodeAt%v outside the frame reported a node", c)
		}
	}
	empty := 0
	for row := range 24 {
		for col := range 80 {
			if id, ok := f.NodeAt(col, row); !ok {
				empty++
			} else if r.cells[row*80+col].occ&(occMark|occLabel) == 0 {
				t.Fatalf("cell (%d, %d) maps to %s but shows neither mark nor label", col, row, id)
			}
		}
	}
	if empty == 0 {
		t.Fatal("every cell maps to a node")
	}
}

func TestGraphSupersededEdgesDotted(t *testing.T) {
	dots := func(current bool) int {
		g := Graph{
			Nodes: []GraphNode{{ID: "a", Label: "a"}, {ID: "b", Label: "b"}},
			Edges: []GraphEdge{{From: "a", To: "b", Current: current}},
		}
		e, err := NewEgoLayout(g, "a", 1)
		if err != nil {
			t.Fatal(err)
		}
		r := NewGraphRenderer(NewStyles(false))
		r.RenderEgo(e, GraphFrameOptions{Width: 60, Height: 10})
		n := 0
		for _, c := range r.cells {
			for b := c.dots; b != 0; b &= b - 1 {
				n++
			}
		}
		return n
	}
	solid, dotted := dots(true), dots(false)
	if solid == 0 || dotted*2 > solid {
		t.Fatalf("superseded edge has %d dots, current %d; want at most half", dotted, solid)
	}
	r := NewGraphRenderer(NewStyles(false))
	e, _ := NewEgoLayout(Graph{
		Nodes: []GraphNode{{ID: "a"}, {ID: "b"}},
		Edges: []GraphEdge{{From: "a", To: "b"}},
	}, "a", 1)
	f := r.RenderEgo(e, GraphFrameOptions{Width: 60, Height: 10})
	if !strings.Contains(strings.Join(f.Lines, ""), graphSGR[gsEdgeOld]) {
		t.Fatal("superseded edge is not drawn in its dim colour")
	}
}

func TestGraphWideLabels(t *testing.T) {
	g := Graph{
		Groups: []string{"place"},
		Nodes: []GraphNode{
			{ID: "tokyo", Label: "東京オフィスの記憶グラフ", Weight: 3},
			{ID: "cafe", Label: "café\u0301 au lait", Weight: 2},
			{ID: "ctl", Label: "evil\x1b[31mred\nline\u202e", Weight: 1},
			{ID: "mark", Label: "\u0301leading mark", Weight: 1},
		},
		Edges: []GraphEdge{
			{From: "tokyo", To: "cafe", Label: "近く", Current: true},
			{From: "tokyo", To: "ctl", Label: "x\x07y", Current: true},
			{From: "cafe", To: "mark", Current: true},
		},
	}
	l := convergedLayout(t, g, 2)
	e, err := NewEgoLayout(g, "tokyo", 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, noColor := range []bool{true, false} {
		for _, size := range [][2]int{{50, 20}, {80, 24}, {13, 5}, {1, 1}} {
			r := NewGraphRenderer(NewStyles(noColor))
			opt := GraphFrameOptions{Width: size[0], Height: size[1], Focus: "tokyo", MaxLabel: 9}
			for _, f := range []*GraphFrame{r.Render3D(l, NewCamera(), opt), r.RenderEgo(e, opt)} {
				checkFrameWidth(t, f.Lines, size[0], size[1])
				joined := graphPlain(strings.Join(f.Lines, "\n"))
				if strings.ContainsAny(joined, "\x1b\x07\u202e") {
					t.Fatalf("control characters reached the frame: %q", joined)
				}
			}
		}
	}
	r := NewGraphRenderer(NewStyles(true))
	f := r.RenderEgo(e, GraphFrameOptions{Width: 80, Height: 24, MaxLabel: 9})
	if !strings.Contains(strings.Join(f.Lines, "\n"), "東京オフ…") {
		t.Fatalf("wide label not cut to 9 columns with an ellipsis:\n%s", strings.Join(f.Lines, "\n"))
	}
}

func TestGraphEmptyAndDegenerate(t *testing.T) {
	r := NewGraphRenderer(NewStyles(true))
	l := NewLayout(Graph{}, 1)
	if !l.Step(5) {
		t.Fatal("empty layout should be done")
	}
	if f := r.Render3D(l, NewCamera(), GraphFrameOptions{Width: 0, Height: 5}); len(f.Lines) != 0 {
		t.Fatalf("zero width frame has %d lines", len(f.Lines))
	}
	f := r.Render3D(l, NewCamera(), GraphFrameOptions{Width: 10, Height: 3})
	checkFrameWidth(t, f.Lines, 10, 3)
	if _, err := NewEgoLayout(graphFixture(), "missing", 2); err == nil {
		t.Fatal("unknown focus accepted")
	}
	one := NewLayout(Graph{Nodes: []GraphNode{{ID: "solo", Label: "solo"}}}, 1)
	one.Step(10)
	f = r.Render3D(one, NewCamera(), GraphFrameOptions{Width: 20, Height: 5})
	if !strings.Contains(strings.Join(f.Lines, ""), "solo") {
		t.Fatalf("single node not labelled: %q", f.Lines)
	}
}

func TestGraphWarmKeepsPositions(t *testing.T) {
	g := graphFixture()
	prev := convergedLayout(t, g, 1)
	g2 := g
	g2.Nodes = append([]GraphNode{}, g.Nodes...)
	g2.Nodes = append(g2.Nodes, GraphNode{ID: "rust", Label: "rust", Group: 2, Weight: 1})
	g2.Edges = append(append([]GraphEdge{}, g.Edges...), GraphEdge{From: "bob", To: "rust", Current: true})
	next := NewLayout(g2, 99)
	next.Warm(prev)
	for i := range g.Nodes {
		a, b := prev.unit[i], next.unit[i]
		if d := math.Hypot(math.Hypot(a.x-b.x, a.y-b.y), a.z-b.z); d > 0.35 {
			t.Errorf("node %s moved %.2f when warm started", g.Nodes[i].ID, d)
		}
	}
	// Warming from the same graph only lets it settle further.
	same := NewLayout(g, 99)
	same.Warm(prev)
	for !same.Step(10) {
	}
	sum := 0.0
	for i := range g.Nodes {
		a, b := prev.unit[i], same.unit[i]
		sum += math.Hypot(math.Hypot(a.x-b.x, a.y-b.y), a.z-b.z)
	}
	if mean := sum / float64(len(g.Nodes)); mean > 0.1 {
		t.Errorf("unchanged graph drifted %.2f on average after a warm start", mean)
	}
}

func TestGraphCameraLimits(t *testing.T) {
	c := NewCamera()
	c.Zoom(1000)
	if c.zoom != camMaxZoom {
		t.Fatalf("zoom = %v, want capped at %v", c.zoom, camMaxZoom)
	}
	c.Zoom(math.NaN())
	c.Zoom(-1)
	if c.zoom != camMaxZoom {
		t.Fatalf("invalid zoom factor changed zoom to %v", c.zoom)
	}
	c.Rotate(0, 10)
	if c.pitch != camMaxPitch {
		t.Fatalf("pitch = %v, want capped at %v", c.pitch, camMaxPitch)
	}
}

func BenchmarkGraphRender3D(b *testing.B) {
	g := randomGraph(rand.New(rand.NewPCG(1, 2)), 300, 800)
	l := convergedLayout(b, g, 1)
	r := NewGraphRenderer(NewStyles(false))
	cam := NewCamera()
	opt := GraphFrameOptions{Width: 120, Height: 40, Focus: g.Nodes[0].ID}
	b.ReportAllocs()
	for b.Loop() {
		cam.Rotate(0.02, 0)
		r.Render3D(l, cam, opt)
	}
}

func BenchmarkGraphLayoutStep(b *testing.B) {
	g := randomGraph(rand.New(rand.NewPCG(1, 2)), 300, 800)
	b.ReportAllocs()
	for b.Loop() {
		l := NewLayout(g, 1)
		l.Step(10)
	}
}

func TestGraphCameraFit(t *testing.T) {
	l := convergedLayout(t, graphFixture(), 1)
	cam := NewCamera()
	cam.Pan(10, 3)
	cam.Fit(l, 80, 24)
	if cam.zoom <= 1 || cam.panX != 0 || cam.panY != 0 {
		t.Fatalf("Fit left zoom %.2f pan (%v, %v); want a larger zoom, centred", cam.zoom, cam.panX, cam.panY)
	}
	r := NewGraphRenderer(NewStyles(true))
	r.Render3D(l, cam, GraphFrameOptions{Width: 80, Height: 24})
	for i, p := range r.pts {
		if p.x < 0 || p.y < 0 || p.x >= 160 || p.y >= 96 {
			t.Errorf("node %d at dot (%d, %d) is outside the fitted frame", i, p.x, p.y)
		}
	}
}
