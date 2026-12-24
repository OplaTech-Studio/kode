package codeindex_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// A name copied from the code finds the file that uses it, whatever
// underscores it starts with or whichever of its words is asked for.
func TestSearchFindsIdentifiersUsedInBodies(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{})
	writeTree(t, work, map[string]string{
		"plain.py":  "def run():\n    return zork_limit\n",
		"under.py":  "def other():\n    return _QUUX_LIMIT\n",
		"dunder.py": "def third():\n    return self.__frobnicate__\n",
		"inner.py":  "def fourth():\n    return max_blargh_count\n",
	})
	for query, want := range map[string]string{
		"zork_limit":     "plain.py",
		"_QUUX_LIMIT":    "under.py",
		"__frobnicate__": "dunder.py",
		"blargh":         "inner.py",
	} {
		if got := hitPaths(t, idx, query); !slices.Contains(got, want) {
			t.Errorf("query %q: hits %q, want %s", query, got, want)
		}
	}
}

func hitPaths(t *testing.T, idx *codeindex.Indexer, query string) []string {
	t.Helper()
	resp, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: query})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, h := range resp.Hits {
		paths = append(paths, h.RelPath)
	}
	return paths
}
