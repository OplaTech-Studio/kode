package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var mgDay = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func mgAt(days int) time.Time { return mgDay.AddDate(0, 0, days) }

// memoryFixture is a small memory graph: alice and bob work on kode, one
// fact of bob's was superseded on day 20, erin's facts come from the server.
func memoryFixture() MemoryGraph {
	ended := mgAt(20)
	return MemoryGraph{
		Nodes: []MemoryGraphNode{
			{ID: "1", Name: "kode", Degree: 5, Local: true, Server: true},
			{ID: "2", Name: "alice", Degree: 3, Local: true},
			{ID: "3", Name: "bob", Degree: 2, Local: true},
			{ID: "4", Name: "Go", Degree: 2, Local: true},
			{ID: "5", Name: "erin", Degree: 1, Server: true},
			{ID: "6", Name: "iTerm2", Degree: 1, Local: true},
		},
		Facts: []MemoryGraphFact{
			{ID: "f1", From: "2", To: "1", Relation: "works_on", Text: "alice works_on kode", ValidFrom: mgAt(0)},
			{ID: "f2", From: "1", To: "4", Relation: "written_in", Text: "kode written_in Go", ValidFrom: mgAt(2)},
			{ID: "f3", From: "2", To: "4", Relation: "prefers", Text: "alice prefers Go", ValidFrom: mgAt(5)},
			{ID: "f4", From: "3", To: "6", Relation: "uses", Text: "bob uses iTerm2", ValidFrom: mgAt(8), InvalidatedAt: &ended},
			{ID: "f5", From: "3", To: "1", Relation: "works_on", Text: "bob works_on kode", ValidFrom: mgAt(12)},
			{ID: "f6", From: "5", To: "1", Relation: "syncs", Text: "erin syncs kode", ValidFrom: mgAt(30), Server: true},
			{ID: "f7", From: "2", To: "3", Relation: "reviews", Text: "alice reviews bob", ValidFrom: mgAt(40)},
		},
		From: mgAt(0),
		To:   mgAt(40),
	}
}

// fakeGraphSource answers every query from one graph the way the memory
// graph does: a focus keeps its ego network (ranked first), a search its
// matches, timeline queries see every fact, current ones only otherwise.
type fakeGraphSource struct {
	mu      sync.Mutex
	g       MemoryGraph
	queries []MemoryGraphQuery
}

func (f *fakeGraphSource) source(_ context.Context, q MemoryGraphQuery) (MemoryGraph, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, q)
	g := f.g
	if !q.IncludeInvalidated {
		g.Facts = slices.DeleteFunc(slices.Clone(g.Facts), func(x MemoryGraphFact) bool { return x.InvalidatedAt != nil })
	}
	if q.Origin != "" {
		g.Facts = slices.DeleteFunc(slices.Clone(g.Facts), func(x MemoryGraphFact) bool { return x.Server != (q.Origin == "server") })
	}
	focus := q.FocusID
	if focus == "" && q.FocusName != "" {
		i := slices.IndexFunc(g.Nodes, func(n MemoryGraphNode) bool { return strings.EqualFold(n.Name, q.FocusName) })
		if i < 0 {
			return MemoryGraph{}, ErrGraphFocus
		}
		focus = g.Nodes[i].ID
	}
	if focus != "" {
		i := slices.IndexFunc(g.Nodes, func(n MemoryGraphNode) bool { return n.ID == focus })
		if i < 0 {
			return MemoryGraph{}, ErrGraphFocus
		}
		g.Nodes = append([]MemoryGraphNode{g.Nodes[i]}, slices.Delete(slices.Clone(g.Nodes), i, i+1)...)
	}
	if q.Search != "" {
		g.Nodes = slices.DeleteFunc(slices.Clone(g.Nodes), func(n MemoryGraphNode) bool {
			return !strings.Contains(strings.ToLower(n.Name), strings.ToLower(q.Search))
		})
	}
	keep := map[string]bool{}
	for _, n := range g.Nodes {
		keep[n.ID] = true
	}
	g.Facts = slices.DeleteFunc(slices.Clone(g.Facts), func(x MemoryGraphFact) bool { return !keep[x.From] || !keep[x.To] })
	return g, nil
}

func (f *fakeGraphSource) last() MemoryGraphQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries[len(f.queries)-1]
}

// settle runs the queries the view asked for, the way runMemoryGraph's loop
// does, and lets the layout converge.
func settle(t *testing.T, v *memoryGraphView, src *fakeGraphSource) {
	t.Helper()
	for range 10 {
		if !v.want && !v.debounce {
			break
		}
		v.want, v.debounce = false, false
		v.apply(src.source(context.Background(), v.query()))
	}
	for i := 0; v.animating(); i++ {
		if i > layoutMaxIter {
			t.Fatal("layout did not converge")
		}
		v.step()
	}
}

func newTestGraphView(t *testing.T, src *fakeGraphSource, q MemoryGraphQuery) *memoryGraphView {
	t.Helper()
	v := newMemoryGraphView(NewStyles(true), q)
	v.resize(90, 30)
	settle(t, v, src)
	return v
}

func titleOf(v *memoryGraphView) string {
	v.render()
	return v.title
}

func typeView(v *memoryGraphView, s string) bool {
	return v.handle(inputEvent{kind: keyText, text: s})
}

func viewText(rows []string) string { return graphPlain(strings.Join(rows, "\n")) }

func TestMapMemoryGraphCapsEdgesAndCountsHidden(t *testing.T) {
	t.Parallel()

	m := MemoryGraph{
		Nodes:       []MemoryGraphNode{{ID: "a", Name: "a", Degree: 30, Local: true}, {ID: "b", Name: "b", Degree: 20, Server: true}, {ID: "c", Name: "c", Degree: 10, Local: true, Server: true}},
		HiddenFacts: 5,
	}
	for i := range 20 {
		from, to := "a", "b"
		if i >= 15 {
			from, to = "c", "a"
		}
		m.Facts = append(m.Facts, MemoryGraphFact{ID: fmt.Sprint(i), From: from, To: to, Relation: "r", ValidFrom: mgAt(i)})
	}
	g, hidden := mapMemoryGraph(m, false, time.Time{}, "c", "")
	if len(g.Edges) != memoryGraphEdgesPerNode*3 {
		t.Fatalf("edges = %d, want the cap %d", len(g.Edges), memoryGraphEdgesPerNode*3)
	}
	if hidden != 20-len(g.Edges)+5 {
		t.Errorf("hidden = %d, want %d", hidden, 20-len(g.Edges)+5)
	}
	for i, e := range g.Edges[:5] {
		if !e.Highlight || e.From != "c" {
			t.Errorf("edge %d = %+v, want the selected node's facts first", i, e)
		}
	}
	if groups := []int{g.Nodes[0].Group, g.Nodes[1].Group, g.Nodes[2].Group}; !slices.Equal(groups, []int{0, 1, 2}) {
		t.Errorf("groups = %v, want local, server, both", groups)
	}

	v := &memoryGraphView{st: NewStyles(true), data: m, sel: "c", w: 81, h: 30}
	v.remap()
	if s := v.statusText(); !strings.Contains(s, "3 nodes · 12 facts · +13 hidden · origin all") {
		t.Errorf("status = %q", s)
	}
}

func TestMapMemoryGraphAtTheTimeCursor(t *testing.T) {
	t.Parallel()

	m := memoryFixture()
	g, _ := mapMemoryGraph(m, true, mgAt(25), "", "")
	ids := make([]string, len(g.Nodes))
	for i, n := range g.Nodes {
		ids[i] = n.ID
	}
	if !slices.Equal(ids, []string{"1", "2", "3", "4", "6"}) {
		t.Errorf("nodes at day 25 = %v, want erin (day 30) left out", ids)
	}
	for _, e := range g.Edges {
		if (e.From == "3" && e.To == "6") == e.Current {
			t.Errorf("edge %+v: only bob uses iTerm2 is superseded by day 25", e)
		}
	}
	if i := slices.IndexFunc(g.Nodes, func(n GraphNode) bool { return n.ID == "6" }); !g.Nodes[i].Dim {
		t.Error("iTerm2, touched only by a superseded fact, is not dim")
	}
	g, _ = mapMemoryGraph(m, true, mgAt(10), "", "")
	for _, e := range g.Edges {
		if !e.Current {
			t.Errorf("edge %+v superseded on day 10, before it ended", e)
		}
	}
}

func TestMemoryGraphViewKeys(t *testing.T) {
	t.Parallel()

	src := &fakeGraphSource{g: memoryFixture()}
	v := newTestGraphView(t, src, MemoryGraphQuery{})
	if v.mode != graphOverview || v.sel != "1" {
		t.Fatalf("start: mode %d sel %q, want the overview on the top node", v.mode, v.sel)
	}
	frame := func() string { return strings.Join(v.render(), "\n") }

	t.Run("zoom and rotate change the frame", func(t *testing.T) {
		before := frame()
		typeView(v, "+")
		zoomed := frame()
		if zoomed == before {
			t.Error("+ did not change the frame")
		}
		v.handle(inputEvent{kind: keyLeft})
		if frame() == zoomed {
			t.Error("← did not change the frame")
		}
		typeView(v, "r")
		if v.zoomed {
			t.Error("r left the zoom")
		}
		if frame() != before {
			t.Error("r did not return to the fitted view")
		}
	})

	t.Run("tab opens the explorer on the selection and back", func(t *testing.T) {
		v.handle(inputEvent{kind: keyTab})
		settle(t, v, src)
		if q := src.last(); q.FocusID != "1" || q.Depth != memoryGraphHops {
			t.Fatalf("explorer query = %+v", q)
		}
		if v.mode != graphExplorer || v.ego == nil || !strings.Contains(titleOf(v), "explorer: kode") {
			t.Fatalf("explorer not shown: mode %d title %q", v.mode, v.title)
		}
		v.handle(inputEvent{kind: keyTab})
		settle(t, v, src)
		if v.mode != graphOverview || src.last().FocusID != "" {
			t.Fatalf("tab did not go back to the overview: %+v", src.last())
		}
	})

	t.Run("enter, arrows and backspace walk the focus history", func(t *testing.T) {
		v.handle(inputEvent{kind: keyEnter})
		settle(t, v, src)
		if v.focus != "1" {
			t.Fatalf("enter focus = %q, want kode", v.focus)
		}
		v.handle(inputEvent{kind: keyRight})
		if v.sel != v.ring[0] {
			t.Fatalf("→ selected %q, want the first neighbour %q", v.sel, v.ring[0])
		}
		hi := 0
		for _, e := range v.gEgo.Edges {
			if e.Highlight {
				hi++
				if e.From != v.sel && e.To != v.sel {
					t.Errorf("highlighted %+v, not the selected node's", e)
				}
			}
		}
		if hi == 0 {
			t.Error("the selected node's edges are not highlighted")
		}
		next := v.sel
		v.handle(inputEvent{kind: keyEnter})
		settle(t, v, src)
		if v.focus != next || src.last().FocusID != next {
			t.Fatalf("enter on the neighbour: focus %q query %+v, want %q", v.focus, src.last(), next)
		}
		v.handle(inputEvent{kind: keyBackspace})
		settle(t, v, src)
		if v.mode != graphExplorer || v.focus != "1" {
			t.Fatalf("backspace: mode %d focus %q, want the explorer on kode", v.mode, v.focus)
		}
		v.handle(inputEvent{kind: keyBackspace})
		settle(t, v, src)
		if v.mode != graphOverview {
			t.Fatal("backspace past the first node did not return to the overview")
		}
	})

	t.Run("search", func(t *testing.T) {
		typeView(v, "/bo")
		if !v.searching || !strings.Contains(viewText(v.render()), "/ bo") {
			t.Fatalf("search input not shown:\n%s", viewText(v.render()))
		}
		typeView(v, "q") // typed into the search, not a close
		v.handle(inputEvent{kind: keyBackspace})
		v.handle(inputEvent{kind: keyEnter})
		settle(t, v, src)
		if q := src.last(); q.Search != "bo" {
			t.Fatalf("search query = %+v", q)
		}
		if v.sel != "3" || !strings.Contains(v.statusText(), `search "bo"`) {
			t.Errorf("search selected %q, status %q", v.sel, v.statusText())
		}
		typeView(v, "/")
		v.typed = nil
		v.handle(inputEvent{kind: keyEnter})
		settle(t, v, src)
		if src.last().Search != "" || len(v.g3.Nodes) != 6 {
			t.Errorf("an empty search did not clear it: %+v, %d nodes", src.last(), len(v.g3.Nodes))
		}
	})

	t.Run("timeline cursor asks again as of the cursor", func(t *testing.T) {
		typeView(v, "t")
		settle(t, v, src)
		q := src.last()
		if !q.IncludeInvalidated || !q.AsOf.Equal(mgAt(40)) || !v.cursor.Equal(mgAt(40)) {
			t.Fatalf("timeline query = %+v, cursor %v", q, v.cursor)
		}
		if !strings.Contains(viewText(v.render()), "at 2026-04-10") {
			t.Errorf("timeline bar missing:\n%s", viewText(v.render()))
		}
		n := len(src.queries)
		typeView(v, "{{")
		typeView(v, "[")
		want := mgAt(40).Add(-2 * (40 * 24 * time.Hour / timelineBigSteps)).Add(-(40 * 24 * time.Hour / timelineSteps))
		if !v.cursor.Equal(want) || !v.debounce || len(src.queries) != n {
			t.Fatalf("cursor %v (want %v), debounce %v, queries %d->%d", v.cursor, want, v.debounce, n, len(src.queries))
		}
		settle(t, v, src)
		if q := src.last(); !q.AsOf.Equal(want) || len(src.queries) != n+1 {
			t.Fatalf("one debounced query as of the cursor, got %+v (%d queries)", q, len(src.queries)-n)
		}
		if slices.ContainsFunc(v.g3.Nodes, func(n GraphNode) bool { return n.ID == "5" }) {
			t.Error("erin, whose fact starts on day 30, shown before it")
		}
		typeView(v, "}}}}}}}}}}")
		if !v.cursor.Equal(mgAt(40)) {
			t.Errorf("cursor ran past the end: %v", v.cursor)
		}
		typeView(v, "t")
		settle(t, v, src)
		if src.last().IncludeInvalidated {
			t.Error("t did not leave the timeline")
		}
	})

	t.Run("origin cycles all, local, server", func(t *testing.T) {
		var got []string
		for range 3 {
			typeView(v, "o")
			settle(t, v, src)
			got = append(got, src.last().Origin)
		}
		if !slices.Equal(got, []string{"local", "server", ""}) {
			t.Errorf("origins = %q", got)
		}
	})

	t.Run("help and close", func(t *testing.T) {
		typeView(v, "?")
		if !strings.Contains(viewText(v.render()), "origin filter: all, local, server") {
			t.Error("? did not list the keys")
		}
		typeView(v, "?")
		if typeView(v, "x") {
			t.Error("x closed the view")
		}
		if !typeView(v, "q") || !v.handle(inputEvent{kind: keyEscape}) {
			t.Error("q or esc did not close the view")
		}
	})
}

func TestMemoryGraphViewFocusesByName(t *testing.T) {
	t.Parallel()

	src := &fakeGraphSource{g: memoryFixture()}
	v := newTestGraphView(t, src, MemoryGraphQuery{FocusName: "Alice"})
	if q := src.queries[0]; q.FocusName != "Alice" || q.FocusID != "" {
		t.Fatalf("first query = %+v", q)
	}
	if v.mode != graphExplorer || v.focus != "2" || !strings.Contains(titleOf(v), "explorer: alice") {
		t.Fatalf("mode %d focus %q title %q", v.mode, v.focus, v.title)
	}
	if s := viewText(v.render()); !strings.Contains(s, "alice reviews bob · local · 2026-04-10") {
		t.Errorf("alice's facts not listed:\n%s", s)
	}

	v = newTestGraphView(t, src, MemoryGraphQuery{FocusName: "nobody"})
	if v.mode != graphOverview || !strings.Contains(v.statusText(), `no memory entity named "nobody"`) {
		t.Errorf("unknown name: mode %d status %q", v.mode, v.statusText())
	}
}

func TestMemoryGraphViewEmptyState(t *testing.T) {
	t.Parallel()

	v := newTestGraphView(t, &fakeGraphSource{}, MemoryGraphQuery{})
	s := viewText(v.render())
	for _, want := range []string{"No memory facts yet", "Ask it to remember something", "0 nodes · 0 facts"} {
		if !strings.Contains(s, want) {
			t.Errorf("empty state lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "click a node") {
		t.Errorf("an empty graph asks for a click on a node:\n%s", s)
	}
}

func TestMemoryGraphViewClickSelectsTheNodeUnderTheMouse(t *testing.T) {
	t.Parallel()

	v := newTestGraphView(t, &fakeGraphSource{g: memoryFixture()}, MemoryGraphQuery{})
	v.render()
	f := v.frame
	target, col, row := "", 0, 0
	for r := range f.h {
		for c := range f.w {
			if id, ok := f.NodeAt(c, r); ok && id != v.sel {
				target, col, row = id, c, r
				break
			}
		}
		if target != "" {
			break
		}
	}
	if target == "" {
		t.Fatal("no other node on the frame")
	}
	// Mouse reports are 1-based; the frame starts under the title row.
	x, y := col+1, row+1+v.frameTop
	v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{press: true, x: x, y: y}})
	v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{release: true, x: x, y: y}})
	if v.sel != target {
		t.Fatalf("click selected %q, want %q", v.sel, target)
	}
	before := strings.Join(v.render(), "\n")
	v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{press: true, x: 10, y: 10}})
	v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{drag: true, x: 20, y: 12}})
	v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{release: true, x: 20, y: 12}})
	if v.sel != target || strings.Join(v.render(), "\n") == before {
		t.Error("a drag selected a node or did not rotate the view")
	}
	v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{wheel: -1}})
	if !v.zoomed {
		t.Error("the wheel did not zoom")
	}
}

func TestMemoryGraphStillFrame(t *testing.T) {
	t.Parallel()

	src := &fakeGraphSource{g: memoryFixture()}
	for _, q := range []MemoryGraphQuery{{}, {FocusName: "bob"}} {
		lines, err := MemoryGraphStill(context.Background(), NewStyles(true), src.source, q, 70, 16)
		if err != nil {
			t.Fatal(err)
		}
		if len(lines) != 18 {
			t.Fatalf("%+v: %d lines, want 16 + legend + status", q, len(lines))
		}
		s := strings.Join(lines, "\n")
		if strings.ContainsRune(s, 0x1b) {
			t.Errorf("NO_COLOR frame has escapes")
		}
		for _, want := range []string{"kode", "● local  ◆ server  ■ both", "origin all"} {
			if !strings.Contains(s, want) {
				t.Errorf("%+v: frame lacks %q:\n%s", q, want, s)
			}
		}
	}
	if q := src.last(); q.FocusName != "bob" || q.Depth != memoryGraphHops {
		t.Errorf("still explorer query = %+v", q)
	}
	if _, err := MemoryGraphStill(context.Background(), NewStyles(true), src.source, MemoryGraphQuery{FocusName: "x"}, 70, 16); !errors.Is(err, ErrGraphFocus) {
		t.Errorf("unknown focus err = %v", err)
	}
	lines, _ := MemoryGraphStill(context.Background(), NewStyles(false), (&fakeGraphSource{}).source, MemoryGraphQuery{}, 70, 16)
	if !strings.Contains(graphPlain(strings.Join(lines, "\n")), "No memory facts yet") {
		t.Errorf("empty still frame = %q", lines)
	}
}

func TestScreenOverlayHidesAndRestoresTheConversation(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 40, 8, true)
	writeLines(s, 1, 3)
	if got := frame(s, buf); got[0] != "line 01" {
		t.Fatalf("conversation = %q", got)
	}
	if !s.showOverlay([]string{"graph row", "", "legend"}) {
		t.Fatal("overlay refused while fullscreen is on")
	}
	got := frame(s, buf)
	if got[0] != "graph row" || got[1] != "" || got[2] != "legend" || got[3] != "" {
		t.Fatalf("overlay frame = %q", got)
	}
	// Output written meanwhile goes to the conversation, not over the view.
	writeLines(s, 4, 4)
	if got := frame(s, buf); got[0] != "graph row" || strings.Contains(strings.Join(got, "\n"), "line 04") {
		t.Fatalf("output drew over the overlay: %q", got)
	}
	s.clearOverlay()
	got = frame(s, buf)
	if got[0] != "line 01" || got[3] != "line 04" {
		t.Fatalf("conversation not restored: %q", got)
	}
}

func TestMemoryGraphRunsFullscreenAndClosesBackToTheConversation(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 24)
	_, _ = r.scr.Write([]byte("conversation so far\r\n"))
	src := &fakeGraphSource{g: memoryFixture()}
	type result struct {
		interactive bool
		err         error
	}
	done := make(chan result, 1)
	go func() {
		ok, err := r.p.ShowMemoryGraph(r.ctx, src.source, MemoryGraphQuery{})
		done <- result{ok, err}
	}()
	r.waitScreen(t, "the graph", func(rows []string) bool {
		s := strings.Join(rows, "\n")
		return strings.Contains(s, "Memory graph · 3D overview") && strings.Contains(s, "6 nodes · 6 facts") &&
			!strings.Contains(s, "conversation so far")
	})
	r.typeKeys(t, "\t")
	r.waitScreen(t, "the explorer", shows("explorer: kode"))
	r.typeKeys(t, "q")
	select {
	case res := <-done:
		if !res.interactive || res.err != nil {
			t.Fatalf("ShowMemoryGraph = %v, %v", res.interactive, res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the view did not close")
	}
	r.waitScreen(t, "the conversation", func(rows []string) bool {
		s := strings.Join(rows, "\n")
		return strings.Contains(s, "conversation so far") && !strings.Contains(s, "Memory graph")
	})
}

func TestShowMemoryGraphPrintsAStillFrameInClassic(t *testing.T) {
	t.Parallel()

	var out syncBuf
	p := NewPrompter(PrompterOptions{In: strings.NewReader(""), Out: &out, Styles: NewStyles(true), Terminal: screenTTY{cols: 60, rows: 20}})
	interactive, err := p.ShowMemoryGraph(context.Background(), (&fakeGraphSource{g: memoryFixture()}).source, MemoryGraphQuery{})
	if err != nil || interactive {
		t.Fatalf("ShowMemoryGraph = %v, %v", interactive, err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 20*stillHeightPercent/100+2 || !strings.Contains(out.String(), "6 nodes · 6 facts") {
		t.Fatalf("still frame (%d lines):\n%s", len(lines), out.String())
	}
}

// The memory graph is one of characters, also where the terminal shows pictures, until the
// user asks for the other look.
func TestTheMemoryGraphIsAPictureOnlyWhenAskedFor(t *testing.T) {
	t.Parallel()
	_, resolve := imageWorkspace(t)
	for _, tt := range []struct {
		name         string
		modern, able bool
		picture      bool
	}{
		{"classic", false, true, false},
		{"modern", true, true, true},
		{"modern on a terminal without pictures", true, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 100, 30)
			out := NewRenderer(r.scr, NewStyles(true))
			out.SetLinks(LinkOptions{ResolvePath: resolve, Images: ImageKitty, ImagesInCells: tt.able})
			out.SetFullscreen(true)
			p := NewPrompter(PrompterOptions{Editor: r.ed, Out: r.scr, Styles: NewStyles(true), Activity: NewActivity(out, false, nil)})
			p.SetModernGraph(tt.modern)
			done := make(chan error, 1)
			go func() {
				_, err := p.ShowMemoryGraph(r.ctx, (&fakeGraphSource{g: memoryFixture()}).source, MemoryGraphQuery{})
				done <- err
			}()
			rows := strings.Join(r.waitScreen(t, "the graph", shows("kode")), "\n")
			if got := strings.Contains(rows, imageCell); got != tt.picture {
				t.Errorf("a picture: %v, want %v", got, tt.picture)
			}
			r.typeKeys(t, "q")
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if sent := r.buf.String(); strings.Contains(sent, "\x1b_Ga=T,") != tt.picture || strings.Contains(sent, graphPictureGone) != tt.picture {
				t.Errorf("the terminal was given a picture, or keeps it")
			}
		})
	}
}
