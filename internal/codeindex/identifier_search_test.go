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

// Tests repeat the words of the code they check. They come after it, unless the
// question is about them.
func TestSearchRanksTestsBelowTheCode(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{})
	body := " retry delay backoff limit retry delay backoff\n"
	writeTree(t, work, map[string]string{
		"net/client.go":        "package net\n\n// waits: the retry delay grows with a backoff and other words that make it a longer text\nfunc retryDelayWithBackoff() {}\n",
		"net/client_test.go":   "package net\n\n//" + body + "func retryDelay() {}\n",
		"web/client.spec.ts":   "//" + body + "function retryDelay() {}\n",
		"tests/test_client.py": "#" + body + "def retry_delay(): pass\n",
		"latest/contest.go":    "package latest\n\n// retry delay of a contest, in a file that is no test\nfunc retryDelayOfContest() {}\n",
	})
	code := []string{"latest/contest.go", "net/client.go"}
	got := hitPaths(t, idx, "how is the retry delay computed")
	if len(got) < 3 || !slices.Equal(slices.Sorted(slices.Values(got[:2])), code) {
		t.Errorf("hits %q, want the code %q first", got, code)
	}
	if got := hitPaths(t, idx, "where do we check that the retry delay with its backoff and its limit grows as it should, in which of the tests"); len(got) == 0 || slices.Contains(code, got[0]) {
		t.Errorf("hits %q, want a test first when tests are asked for", got)
	}
}
