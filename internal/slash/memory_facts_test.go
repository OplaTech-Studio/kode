package slash_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// /memory facts lists a fact that contains every word of the query, wherever
// the words stand.
func TestMemoryFactsMatchesSeveralWords(t *testing.T) {
	db := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), append(slices.Clone(codeindex.Migrations()), memory.Migrations()...))
	t.Cleanup(func() { _ = db.Close() })
	graph := sqlitegraph.New(sqlitegraph.Options{DB: db})
	ctx := context.Background()
	if _, err := graph.UpsertFact(ctx, memory.FactInput{Subject: "kode", Relation: "uses_logger", Object: "zap", Detail: "JSON file under the home directory"}); err != nil {
		t.Fatal(err)
	}
	sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph})
	for _, q := range []string{"zap", "kode zap", "logger zap", "zap json"} {
		res, err := sr.Dispatch(ctx, "/memory facts "+q)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Output, "kode uses_logger zap") {
			t.Errorf("/memory facts %s = %q", q, res.Output)
		}
	}
}
