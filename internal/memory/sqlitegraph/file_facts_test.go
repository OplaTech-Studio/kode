package sqlitegraph_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

func TestAFileComesWithWhatMemoryKnowsAboutIt(t *testing.T) {
	t.Parallel()
	g := openTestGraph(t, false)
	for _, f := range []memory.FactInput{
		{Subject: "CSV export", Relation: "escapes_in", Object: "internal/report/csv.go", Detail: "A cell that begins with = is a formula for Excel."},
		{Subject: "main.go", Relation: "starts", Object: "the server", Detail: "api_key=sk-live-abcdefabcdefabcdefabcdef is needed"},
		{Subject: "old.csv.go", Relation: "was", Object: "removed"},
		{Subject: "parser", Relation: "is_in", Object: "other/csv.go"},
		{Subject: "tests", Relation: "read", Object: "./internal/report/csv.go."},
		{Subject: "the plan", Relation: "is_in", Object: "docs/Release Notes (1).md", Detail: "Ask before a change."},
		{Subject: "one", Relation: "in", Object: "many.go"},
		{Subject: "two", Relation: "in", Object: "many.go"},
		{Subject: "three", Relation: "in", Object: "many.go"},
		{Subject: "four", Relation: "in", Object: "many.go"},
	} {
		if _, err := g.UpsertFact(t.Context(), f); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		file       string
		want, lack []string
	}{
		"its path, not that of another": {"internal/report/csv.go", []string{"about csv.go", "Excel", "tests -[read]->"}, []string{"removed", "parser"}},
		"its name alone, no secret":     {"cmd/app/main.go", []string{"the server"}, []string{"sk-live"}},
		"a name with spaces":            {"docs/release notes (1).md", []string{"Ask before"}, nil},
		"the newest":                    {"many.go", []string{"four -[", "three -[", "two -["}, []string{"one -["}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := agent.WithDeliveredRules(t.Context(), agent.NewDeliveredRules())
			got := memory.FactsOfFile(ctx, g, tc.file)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("lacks %q:\n%s", want, got)
				}
			}
			for _, lack := range tc.lack {
				if strings.Contains(got, lack) {
					t.Errorf("has %q:\n%s", lack, got)
				}
			}
			if again := memory.FactsOfFile(ctx, g, tc.file); again != "" {
				t.Errorf("it is told twice:\n%s", again)
			}
		})
	}
	if got := memory.FactsOfFile(t.Context(), g, "internal/report/pdf.go"); got != "" {
		t.Errorf("of a file that no fact names: %q", got)
	}
}
