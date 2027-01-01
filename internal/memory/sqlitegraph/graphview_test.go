package sqlitegraph_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// clockGraph is a graph whose writes are stamped with a test-controlled time.
type clockGraph struct {
	*sqlitegraph.Graph
	lazy *sqlite.LazyDB
	now  time.Time
}

func openClockGraph(tb testing.TB, enableOutbox bool) *clockGraph {
	tb.Helper()
	migrations := append(slices.Clone(codeindex.Migrations()), memory.Migrations()...)
	lazy := sqlite.NewLazy(filepath.Join(tb.TempDir(), "state.db"), migrations)
	tb.Cleanup(func() { _ = lazy.Close() })
	cg := &clockGraph{lazy: lazy, now: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	cg.Graph = sqlitegraph.New(sqlitegraph.Options{
		DB:           lazy,
		EnableOutbox: enableOutbox,
		Now:          func() time.Time { return cg.now },
	})
	return cg
}

func (cg *clockGraph) fact(t *testing.T, sub, rel, obj, detail, supersedes string) memory.FactRecord {
	t.Helper()
	rec, err := cg.UpsertFact(context.Background(), memory.FactInput{
		Subject: sub, Relation: rel, Object: obj, Detail: detail, SupersedesID: supersedes,
	})
	if err != nil {
		t.Fatalf("UpsertFact %s %s %s: %v", sub, rel, obj, err)
	}
	return rec
}

func (cg *clockGraph) snapshot(t *testing.T, q memory.GraphQuery) memory.Graph {
	t.Helper()
	g, err := cg.Snapshot(context.Background(), q)
	if err != nil {
		t.Fatalf("Snapshot(%+v): %v", q, err)
	}
	return g
}

func nodeNames(g memory.Graph) []string {
	out := make([]string, len(g.Nodes))
	for i, n := range g.Nodes {
		out[i] = n.Name
	}
	return out
}

func edgeIDs(g memory.Graph) []string {
	out := make([]string, len(g.Edges))
	for i, e := range g.Edges {
		out[i] = e.ID
	}
	return out
}

func TestSnapshotAsOfFollowsSupersededFacts(t *testing.T) {
	t.Parallel()
	cg := openClockGraph(t, false)

	t0 := time.Date(2026, 1, 1, 10, 0, 5, 0, time.UTC)
	t1 := t0.Add(5*time.Second + 500*time.Millisecond)
	cg.now = t0
	old := cg.fact(t, "AuthGateway", "uses_cache", "SessionRedis", "", "")
	cg.now = t1
	repl := cg.fact(t, "AuthGateway", "uses_cache", "Memcached", "moved off redis", old.ID)

	tests := []struct {
		name  string
		query memory.GraphQuery
		edges []string
		nodes []string
	}{
		{"current facts by default", memory.GraphQuery{}, []string{repl.ID}, []string{"AuthGateway", "Memcached"}},
		// "10:00:05Z" sorts after "10:00:05.2Z" as text; the filter must compare instants.
		{"instant inside the first second", memory.GraphQuery{AsOf: t0.Add(200 * time.Millisecond)}, []string{old.ID}, []string{"AuthGateway", "SessionRedis"}},
		{"exactly at valid_from", memory.GraphQuery{AsOf: t0}, []string{old.ID}, nil},
		{"superseded at the replacement instant", memory.GraphQuery{AsOf: t1}, []string{repl.ID}, nil},
		{"before any fact", memory.GraphQuery{AsOf: t0.Add(-time.Hour)}, []string{}, []string{}},
		{"timeline keeps every interval", memory.GraphQuery{IncludeInvalidated: true, AsOf: t0.Add(-time.Hour)}, []string{old.ID, repl.ID}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := cg.snapshot(t, tc.query)
			if got := edgeIDs(g); !slices.Equal(got, tc.edges) {
				t.Fatalf("edges = %v, want %v", got, tc.edges)
			}
			if tc.nodes != nil && !slices.Equal(nodeNames(g), tc.nodes) {
				t.Fatalf("nodes = %v, want %v", nodeNames(g), tc.nodes)
			}
			if g.TimeRange.From != t0 || g.TimeRange.To != t1 {
				t.Fatalf("time range = %+v, want %v..%v", g.TimeRange, t0, t1)
			}
		})
	}

	g := cg.snapshot(t, memory.GraphQuery{IncludeInvalidated: true})
	first := g.Edges[0]
	if first.SupersededBy != repl.ID || first.InvalidatedAt == nil || !first.InvalidatedAt.Equal(t1) {
		t.Fatalf("superseded edge = %+v, want SupersededBy %s and InvalidatedAt %v", first, repl.ID, t1)
	}
	if g.Edges[1].InvalidatedAt != nil || g.Edges[1].Fact != "moved off redis" || g.Edges[1].Relation != "uses_cache" {
		t.Fatalf("current edge = %+v", g.Edges[1])
	}
	if first.Fact != "AuthGateway uses_cache SessionRedis" {
		t.Fatalf("fact text without detail = %q", first.Fact)
	}
	hub := g.Nodes[0]
	if hub.Name != "AuthGateway" || hub.Degree != 2 || !hub.FirstSeen.Equal(t0) || !hub.LastSeen.Equal(t1) {
		t.Fatalf("hub node = %+v", hub)
	}
}

func TestSnapshotOriginFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cg := openClockGraph(t, false)
	local := cg.fact(t, "kode", "stores", "state.db", "", "")
	if err := cg.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true},
		[]memory.ServerFact{{UUID: "srv-1", Source: "kode", Relation: "talks_to", Target: "kode server", Fact: "pushes episodes", ValidAt: cg.now}}); err != nil {
		t.Fatalf("ApplySnapshotPage: %v", err)
	}

	tests := []struct {
		origin  memory.FactOrigin
		edges   []string
		origins []memory.FactOrigin
	}{
		{"", []string{local.ID, "srv-1"}, []memory.FactOrigin{memory.OriginLocal, memory.OriginServer}},
		{memory.OriginLocal, []string{local.ID}, []memory.FactOrigin{memory.OriginLocal}},
		{memory.OriginServer, []string{"srv-1"}, []memory.FactOrigin{memory.OriginServer}},
	}
	for _, tc := range tests {
		t.Run("origin="+string(tc.origin), func(t *testing.T) {
			g := cg.snapshot(t, memory.GraphQuery{Origin: tc.origin})
			got := edgeIDs(g)
			slices.Sort(got)
			if !slices.Equal(got, tc.edges) {
				t.Fatalf("edges = %v, want %v", got, tc.edges)
			}
			if g.Nodes[0].Name != "kode" || !slices.Equal(g.Nodes[0].Origins, tc.origins) {
				t.Fatalf("kode node = %+v, want origins %v", g.Nodes[0], tc.origins)
			}
			for _, e := range g.Edges {
				if tc.origin != "" && e.Origin != tc.origin {
					t.Fatalf("edge %s has origin %s", e.ID, e.Origin)
				}
			}
		})
	}

	if _, err := cg.Snapshot(ctx, memory.GraphQuery{Origin: "elsewhere"}); err == nil {
		t.Fatal("unknown origin must be rejected")
	}
}

func TestSnapshotKeepsTopNodesByDegreeAndCountsTheRest(t *testing.T) {
	t.Parallel()
	cg := openClockGraph(t, false)
	for _, leaf := range []string{"L5", "L3", "L1", "L4", "L2"} {
		cg.fact(t, "Hub", "has", leaf, "", "")
	}
	cg.fact(t, "X", "pairs", "Y", "", "")

	g := cg.snapshot(t, memory.GraphQuery{MaxNodes: 3})
	if got, want := nodeNames(g), []string{"Hub", "L1", "L2"}; !slices.Equal(got, want) {
		t.Fatalf("nodes = %v, want %v (degree desc, then name)", got, want)
	}
	if g.Nodes[0].Degree != 5 || g.Nodes[1].Degree != 1 {
		t.Fatalf("degrees = %d, %d", g.Nodes[0].Degree, g.Nodes[1].Degree)
	}
	if len(g.Edges) != 2 || g.Truncated != (memory.GraphTruncation{Nodes: 5, Edges: 4}) {
		t.Fatalf("edges = %d, truncated = %+v, want 2 edges and {5 4}", len(g.Edges), g.Truncated)
	}
	for _, e := range g.Edges {
		if e.From != g.Nodes[0].ID {
			t.Fatalf("edge %+v does not start at Hub %s", e, g.Nodes[0].ID)
		}
	}

	all := cg.snapshot(t, memory.GraphQuery{MaxNodes: memory.MaxGraphNodes + 1})
	if len(all.Nodes) != 8 || all.Truncated != (memory.GraphTruncation{}) || len(all.Edges) != 6 {
		t.Fatalf("uncut graph: %d nodes %d edges truncated %+v", len(all.Nodes), len(all.Edges), all.Truncated)
	}
	again := cg.snapshot(t, memory.GraphQuery{MaxNodes: 3})
	if !slices.Equal(nodeNames(again), nodeNames(g)) || !slices.Equal(edgeIDs(again), edgeIDs(g)) {
		t.Fatal("the same query must return the same order")
	}
}

func TestSnapshotSearchReturnsMatchesAndNeighbours(t *testing.T) {
	t.Parallel()
	cg := openClockGraph(t, false)
	cg.fact(t, "AuthGateway", "uses_cache", "SessionRedis", "stores short-lived tokens", "")
	cg.fact(t, "SessionRedis", "hosted_in", "eu-west-cluster", "", "")
	cg.fact(t, "Billing", "uses_db", "Postgres", "", "")
	cg.fact(t, "Đường ống", "dẫn tới", "Kho dữ liệu", "", "")

	tests := []struct {
		search string
		nodes  []string
	}{
		// The matched entity ranks first, its neighbours follow by degree, name.
		{"redis", []string{"SessionRedis", "AuthGateway", "eu-west-cluster"}},
		// A fact-text match seeds both endpoints.
		{"tokens", []string{"SessionRedis", "AuthGateway", "eu-west-cluster"}},
		{"postgres", []string{"Postgres", "Billing"}},
		// As people type it: without accents, or in capitals.
		{"duong ong", []string{"Đường ống", "Kho dữ liệu"}},
		{"DỮ LIỆU", []string{"Kho dữ liệu", "Đường ống"}},
		{"nothing-matches", []string{}},
		{"!", []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.search, func(t *testing.T) {
			g := cg.snapshot(t, memory.GraphQuery{Search: tc.search})
			if got := nodeNames(g); !slices.Equal(got, tc.nodes) {
				t.Fatalf("nodes = %v, want %v", got, tc.nodes)
			}
			if g.TimeRange.From.IsZero() {
				t.Fatal("time range must be filled even when nothing matches")
			}
		})
	}

	g := cg.snapshot(t, memory.GraphQuery{Search: "redis", MaxNodes: 1})
	if !slices.Equal(nodeNames(g), []string{"SessionRedis"}) || g.Truncated != (memory.GraphTruncation{Nodes: 2, Edges: 2}) {
		t.Fatalf("cut search: nodes %v truncated %+v", nodeNames(g), g.Truncated)
	}
}

func TestSnapshotEgoNetworkByDepth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cg := openClockGraph(t, false)
	cg.fact(t, "A", "next", "B", "", "")
	cg.fact(t, "B", "next", "C", "", "")
	cg.fact(t, "C", "next", "D", "", "")
	cg.fact(t, "D", "next", "E", "", "")
	cg.fact(t, "Z", "alone", "Q", "", "")

	byName := cg.snapshot(t, memory.GraphQuery{FocusName: "c", Depth: 1})
	if got, want := nodeNames(byName), []string{"C", "B", "D"}; !slices.Equal(got, want) {
		t.Fatalf("depth 1 nodes = %v, want %v", got, want)
	}
	if len(byName.Edges) != 2 || byName.Truncated != (memory.GraphTruncation{}) {
		t.Fatalf("depth 1 edges = %d truncated %+v", len(byName.Edges), byName.Truncated)
	}

	focusID := byName.Nodes[0].ID
	tests := []struct {
		depth int
		nodes []string
		edges int
	}{
		{0, []string{"C", "B", "D"}, 2},
		{2, []string{"C", "B", "D", "A", "E"}, 4},
		{9, []string{"C", "B", "D", "A", "E"}, 4},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("depth=%d", tc.depth), func(t *testing.T) {
			g := cg.snapshot(t, memory.GraphQuery{FocusID: focusID, Depth: tc.depth})
			if got := nodeNames(g); !slices.Equal(got, tc.nodes) || len(g.Edges) != tc.edges {
				t.Fatalf("nodes = %v edges = %d, want %v and %d", got, len(g.Edges), tc.nodes, tc.edges)
			}
		})
	}

	cut := cg.snapshot(t, memory.GraphQuery{FocusID: focusID, Depth: 2, MaxNodes: 1})
	if !slices.Equal(nodeNames(cut), []string{"C"}) || cut.Truncated != (memory.GraphTruncation{Nodes: 4, Edges: 4}) {
		t.Fatalf("cut ego: %v %+v", nodeNames(cut), cut.Truncated)
	}

	for _, q := range []memory.GraphQuery{{FocusName: "missing"}, {FocusID: "999999"}, {FocusID: "not-a-number"}} {
		if _, err := cg.Snapshot(ctx, q); !errors.Is(err, memory.ErrEntityNotFound) {
			t.Fatalf("Snapshot(%+v) error = %v, want ErrEntityNotFound", q, err)
		}
	}
}

func TestSnapshotBoundsStringsToOneLine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cg := openClockGraph(t, false)
	longName := strings.Repeat("n", 200)
	longFact := strings.Repeat("ỹ", 400)
	cg.fact(t, "multi", "says", "line", "first line\nsecond\tline", "")
	if err := cg.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true},
		[]memory.ServerFact{{UUID: "srv-long", Source: longName, Relation: "r", Target: "t", Fact: longFact, ValidAt: cg.now}}); err != nil {
		t.Fatalf("ApplySnapshotPage: %v", err)
	}

	g := cg.snapshot(t, memory.GraphQuery{})
	for _, n := range g.Nodes {
		if c := utf8.RuneCountInString(n.Name); c > memory.MaxNodeNameRunes || strings.ContainsAny(n.Name, "\n\r\t") {
			t.Fatalf("node name %q has %d runes", n.Name, c)
		}
	}
	for _, e := range g.Edges {
		if c := utf8.RuneCountInString(e.Fact); c > memory.MaxFactTextRunes || strings.ContainsAny(e.Fact, "\n\r\t") {
			t.Fatalf("fact %q has %d runes", e.Fact, c)
		}
		switch e.ID {
		case "srv-long":
			if utf8.RuneCountInString(e.Fact) != memory.MaxFactTextRunes || !strings.HasSuffix(e.Fact, "…") {
				t.Fatalf("long fact not cut to %d runes with an ellipsis: %d", memory.MaxFactTextRunes, utf8.RuneCountInString(e.Fact))
			}
		default:
			if e.Fact != "first line second line" {
				t.Fatalf("multi-line fact = %q", e.Fact)
			}
		}
	}
}

func TestSnapshotAndStatsOnAnEmptyGraph(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cg := openClockGraph(t, false)
	for _, q := range []memory.GraphQuery{{}, {IncludeInvalidated: true}, {Search: "x y"}, {AsOf: cg.now}} {
		g, err := cg.Snapshot(ctx, q)
		if err != nil || len(g.Nodes) != 0 || len(g.Edges) != 0 || g.Truncated != (memory.GraphTruncation{}) ||
			!g.TimeRange.From.IsZero() || !g.TimeRange.To.IsZero() {
			t.Fatalf("Snapshot(%+v) on empty graph = %+v, %v", q, g, err)
		}
	}
	st, err := cg.Stats(ctx)
	if err != nil || st != (memory.GraphStats{}) {
		t.Fatalf("Stats on empty graph = %+v, %v", st, err)
	}
}

func TestStatsCountsLocalAndServerFacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cg := openClockGraph(t, true)
	old := cg.fact(t, "A", "uses", "B", "", "")
	cg.fact(t, "A", "uses", "C", "", old.ID)

	pulled := cg.now.Add(time.Minute)
	cg.now = pulled
	gone := pulled.Add(-time.Second)
	if err := cg.ApplySnapshotPage(ctx, memory.SyncCursor{RemoteRepoKey: "k", ProjectID: "p", SnapshotDone: true},
		[]memory.ServerFact{
			{UUID: "s1", Source: "A", Relation: "r", Target: "S", ValidAt: cg.now.Add(-time.Hour)},
			{UUID: "s2", Source: "S", Relation: "r", Target: "T", ValidAt: cg.now.Add(-time.Hour), InvalidAt: &gone},
		}); err != nil {
		t.Fatalf("ApplySnapshotPage: %v", err)
	}

	st, err := cg.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	want := memory.GraphStats{
		ActiveFacts: 2, ServerFacts: 1, LocalFacts: 1,
		TotalFacts: 4, InvalidatedFacts: 2,
		Entities:      5,
		OutboxPending: 2,
		LocalOnly:     1,
		LastPull:      pulled,
	}
	if st != want {
		t.Fatalf("Stats = %+v, want %+v", st, want)
	}

	pinned := memory.NewPinnedStore(t.TempDir())
	if _, err := pinned.Save("one\ntwo"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	menu, err := memory.LoadMenuStats(ctx, cg, pinned)
	if err != nil || menu.PinnedLines != 2 || menu.Graph != want {
		t.Fatalf("LoadMenuStats = %+v, %v", menu, err)
	}
	if menu, err := memory.LoadMenuStats(ctx, nil, nil); err != nil || menu != (memory.MenuStats{}) {
		t.Fatalf("LoadMenuStats without sources = %+v, %v", menu, err)
	}
}

// seedLargeGraph writes entities and facts straight into state.db: facts pick
// endpoints with a skewed distribution (a few hubs, a long tail), a fifth are
// invalidated and a third come from the server.
func seedLargeGraph(b testing.TB, cg *clockGraph, entities, facts int) {
	b.Helper()
	ctx := context.Background()
	db, err := cg.lazy.DB(ctx)
	if err != nil {
		b.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stamp := func(d time.Duration) string { return base.Add(d).Format(time.RFC3339Nano) }
	for i := range entities {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mem_entities (name, created_at, updated_at) VALUES (?, ?, ?);`,
			fmt.Sprintf("entity-%05d", i), stamp(0), stamp(0)); err != nil {
			b.Fatal(err)
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	skewed := func() int { return int(float64(entities) * rng.Float64() * rng.Float64() * rng.Float64()) }
	for i := range facts {
		s, o := skewed()+1, rng.IntN(entities)+1
		origin := "local"
		if i%3 == 0 {
			origin = "server"
		}
		valid := time.Duration(i) * time.Minute
		var invalidated any
		if i%5 == 0 {
			invalidated = stamp(valid + 90*time.Minute + 500*time.Millisecond)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO mem_relations (id, subject_id, subject, relation, object_id, object, detail, origin, valid_from, invalidated_at, created_at)
			VALUES (?, ?, ?, 'relates_to', ?, ?, ?, ?, ?, ?, ?);`,
			fmt.Sprintf("fact-%06d", i), s, fmt.Sprintf("entity-%05d", s-1), o, fmt.Sprintf("entity-%05d", o-1),
			fmt.Sprintf("fact number %d about service %d", i, s), origin, stamp(valid), invalidated, stamp(valid)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkSnapshotLargeGraph(b *testing.B) {
	cg := openClockGraph(b, false)
	seedLargeGraph(b, cg, 10_000, 50_000)
	ctx := context.Background()
	middle := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).Add(25_000 * time.Minute)

	cases := []struct {
		name  string
		query memory.GraphQuery
	}{
		{"overview", memory.GraphQuery{}},
		{"overview_500", memory.GraphQuery{MaxNodes: memory.MaxGraphNodes}},
		{"as_of", memory.GraphQuery{AsOf: middle}},
		{"timeline", memory.GraphQuery{IncludeInvalidated: true}},
		{"server_only", memory.GraphQuery{Origin: memory.OriginServer}},
		{"search", memory.GraphQuery{Search: "entity-00042"}},
		{"ego_depth2", memory.GraphQuery{FocusName: "entity-00007", Depth: 2}},
		{"ego_depth3_as_of", memory.GraphQuery{FocusName: "entity-04242", Depth: 3, AsOf: middle}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				g, err := cg.Snapshot(ctx, tc.query)
				if err != nil {
					b.Fatal(err)
				}
				if len(g.Nodes) == 0 {
					b.Fatal("empty snapshot")
				}
			}
		})
	}
	b.Run("stats", func(b *testing.B) {
		for b.Loop() {
			if _, err := cg.Stats(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestSnapshotReadsTimestampsWrittenWithAnOffset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cg := openClockGraph(t, false)
	rec := cg.fact(t, "A", "uses", "B", "", "")
	db, err := cg.lazy.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 17:00:05.25+07:00 is 10:00:05.25Z.
	if _, err := db.ExecContext(ctx, `UPDATE mem_relations SET valid_from = ? WHERE id = ?;`,
		"2026-01-01T17:00:05.25+07:00", rec.ID); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 10, 0, 5, 250_000_000, time.UTC)
	for _, tc := range []struct {
		asOf  time.Time
		edges int
	}{{at.Add(-time.Millisecond), 0}, {at, 1}} {
		g := cg.snapshot(t, memory.GraphQuery{AsOf: tc.asOf})
		if len(g.Edges) != tc.edges || !g.TimeRange.From.Equal(at) {
			t.Fatalf("as of %v: %d edges, range %+v; want %d edges from %v", tc.asOf, len(g.Edges), g.TimeRange, tc.edges, at)
		}
	}
}
