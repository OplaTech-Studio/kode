package memory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

type staticFactNamer struct {
	facts []FactRecord
	err   error
	name  string
	limit int
}

func (s *staticFactNamer) FactsNaming(_ context.Context, name string, limit int) ([]FactRecord, error) {
	s.name, s.limit = name, limit
	return s.facts, s.err
}

func TestFactsOfFileShowsNewestMatchingFactsOnceAndScrubsSecrets(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 9, 10, 11, 12, 13, 0, time.UTC)
	namer := &staticFactNamer{facts: []FactRecord{
		{ID: "old", Subject: "old.csv.go", Relation: "was", Object: "removed", ValidFrom: base},
		{ID: "one", Subject: "CSV export", Relation: "escapes_in", Object: "internal/report/csv.go", Detail: "formula", ValidFrom: base.Add(1 * time.Hour)},
		{ID: "secret", Subject: "csv.go", Relation: "uses", Object: "api_key=sk-live-abcdefabcdefabcdefabcdef", ValidFrom: base.Add(2 * time.Hour)},
		{ID: "three", Subject: "tests", Relation: "read", Object: "./internal/report/csv.go.", ValidFrom: base.Add(3 * time.Hour)},
		{ID: "four", Subject: "one", Relation: "in", Object: "many.go", ValidFrom: base.Add(4 * time.Hour)},
	}}
	ctx := agent.WithDeliveredRules(t.Context(), agent.NewDeliveredRules())
	got := FactsOfFile(ctx, namer, "internal/report/csv.go")
	if namer.name != "csv.go" || namer.limit != fileFactsSearched {
		t.Errorf("asked for %q with limit %d", namer.name, namer.limit)
	}
	for _, want := range []string{"about csv.go", "escapes_in", "tests -[read]->", "[redacted]"} {
		if !strings.Contains(got, want) {
			t.Errorf("facts lack %q:\n%s", want, got)
		}
	}
	for _, lack := range []string{"removed", "many.go", "sk-live"} {
		if strings.Contains(got, lack) {
			t.Errorf("facts contain %q:\n%s", lack, got)
		}
	}
	if again := FactsOfFile(ctx, namer, "internal/report/csv.go"); again != "" {
		t.Errorf("the same file was described twice: %q", again)
	}

	if got := FactsOfFile(ctx, &staticFactNamer{err: errors.New("graph down")}, "a.go"); got != "" {
		t.Errorf("error returned text: %q", got)
	}
	if got := FactsOfFile(ctx, &staticFactNamer{}, "nothing.go"); got != "" {
		t.Errorf("no facts returned text: %q", got)
	}
}

func TestNamesFileRecognizesPathsAndNamesAtBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, text, rel string
		want            bool
	}{
		{"whole path", "see internal/report/csv.go.", "internal/report/csv.go", true},
		{"leading dot slash", "tests read ./internal/report/csv.go", "internal/report/csv.go", true},
		{"other directory", "other/csv.go", "internal/report/csv.go", false},
		{"bare name in a path", "cmd/app/main.go", "main.go", true},
		{"bare name in another path", "other/main.go", "internal/report/main.go", false},
		{"name with spaces", "the plan is in docs/Release Notes (1).md", "docs/Release Notes (1).md", true},
		{"accents apart in the name", "trang 3 của tài liệu/Bài tập.md thiếu đáp án", "ta\u0300i lie\u0323\u0302u/ba\u0300i ta\u0323\u0302p.md", true},
		{"spaces in the folder", "see docs/Old Notes/plan b.md", "docs/Old Notes/plan b.md", true},
		{"spaces in another folder", "see my docs/Old Notes/plan b.md", "docs/Old Notes/plan b.md", true},
		{"end of another folder", "see mydocs/Old Notes/plan b.md", "docs/Old Notes/plan b.md", false},
		{"longer extension", "a/b.go.bak", "a/b.go", false},
		{"prefix glued to name", "mycsv.go", "csv.go", false},
		{"old file was removed", "old.csv.go was removed", "internal/report/csv.go", false},
		{"different name", "parser is_in other/csv.go", "internal/report/csv.go", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := namesFile(tc.text, tc.rel); got != tc.want {
				t.Errorf("namesFile(%q, %q) = %v, want %v", tc.text, tc.rel, got, tc.want)
			}
		})
	}
}

type fakeGraphView struct {
	stats  GraphStats
	err    error
	called bool
}

func (f *fakeGraphView) Snapshot(context.Context, GraphQuery) (Graph, error) { return Graph{}, nil }

func (f *fakeGraphView) Stats(context.Context) (GraphStats, error) {
	f.called = true
	return f.stats, f.err
}

type fakePinnedLoader struct {
	lines int
	err   error
}

func (f fakePinnedLoader) Load() (string, int, error) { return "", f.lines, f.err }

func TestLoadMenuStatsCombinesPinnedAndGraphOrReportsFailure(t *testing.T) {
	t.Parallel()
	statErr := errors.New("graph broken")
	pinErr := errors.New("memory file unreadable")
	cases := []struct {
		name    string
		graph   *fakeGraphView
		pinned  *fakePinnedLoader
		want    MenuStats
		wantErr error
	}{
		{"neither layer", nil, nil, MenuStats{}, nil},
		{"pinned only", nil, &fakePinnedLoader{lines: 12}, MenuStats{PinnedLines: 12}, nil},
		{"graph only", &fakeGraphView{stats: GraphStats{ActiveFacts: 3, ServerFacts: 1}}, nil, MenuStats{Graph: GraphStats{ActiveFacts: 3, ServerFacts: 1}}, nil},
		{"both", &fakeGraphView{stats: GraphStats{ActiveFacts: 2}}, &fakePinnedLoader{lines: 5}, MenuStats{PinnedLines: 5, Graph: GraphStats{ActiveFacts: 2}}, nil},
		{"pinned error", &fakeGraphView{}, &fakePinnedLoader{err: pinErr}, MenuStats{}, pinErr},
		{"graph error", &fakeGraphView{err: statErr}, &fakePinnedLoader{lines: 5}, MenuStats{}, statErr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var graph GraphReader
			if tc.graph != nil {
				graph = tc.graph
			}
			var pinned PinnedLoader
			if tc.pinned != nil {
				pinned = tc.pinned
			}
			got, err := LoadMenuStats(t.Context(), graph, pinned)
			if !errors.Is(err, tc.wantErr) || got != tc.want {
				t.Errorf("LoadMenuStats = %+v, %v; want %+v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestDerivedUUIDIsStableVersionedAndDistinct(t *testing.T) {
	t.Parallel()
	a := DerivedUUID("project:repo")
	if b := DerivedUUID("project:repo"); b != a {
		t.Errorf("same input gave %q and %q", a, b)
	}
	if other := DerivedUUID("project:other"); other == a {
		t.Error("different inputs gave the same UUID")
	}
	if len(a) != 36 {
		t.Fatalf("UUID %q has length %d", a, len(a))
	}
	if a[14] != '8' {
		t.Errorf("UUID %q is not version 8", a)
	}
	if !strings.ContainsRune("89ab", rune(a[19])) {
		t.Errorf("UUID %q has bad variant character %q", a, a[19])
	}
	if strings.ToLower(a) != a {
		t.Errorf("UUID %q is not lowercase", a)
	}
}
