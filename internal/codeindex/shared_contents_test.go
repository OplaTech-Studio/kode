package codeindex_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// checkIndex fails when the FTS postings no longer match the chunks, or the
// index holds another number of file versions than want.
func checkIndex(t *testing.T, lazy *sqlite.LazyDB, want int) {
	t.Helper()
	ctx := context.Background()
	db, err := lazy.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO code_chunks_fts(code_chunks_fts, rank) VALUES ('integrity-check', 1);`); err != nil {
		t.Errorf("the FTS table does not match the chunks: %v", err)
	}
	var got int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM code_contents;`).Scan(&got); err != nil || got != want {
		t.Errorf("the index holds %d file versions, want %d (err=%v)", got, want, err)
	}
}

func hitText(t *testing.T, idx *codeindex.Indexer, query string) string {
	t.Helper()
	resp, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: query})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, h := range resp.Hits {
		b.WriteString(h.Content + "\n")
	}
	return b.String()
}

// embedded waits for the background embedding of idx and returns the texts
// sent since the last call.
func (e *recordingEmbedder) embedded(t *testing.T, idx *codeindex.Indexer) []string {
	t.Helper()
	waitForEmbeddings(t, idx)
	e.mu.Lock()
	defer e.mu.Unlock()
	sent := e.inputs
	e.inputs = nil
	return sent
}

func sharedTree(limit int) map[string]string {
	return map[string]string{
		"limit.go": fmt.Sprintf("package demo\n\nfunc RateLimit() int { return %d }\n", limit),
		"other.go": "package demo\n\nfunc Untouched() string { return \"same\" }\n",
	}
}

func TestWorktreesShareWhatTheIndexKnowsOfEqualFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	lazy := sqlite.NewLazy(filepath.Join(base, "state.db"), codeindex.Migrations())
	t.Cleanup(func() { _ = lazy.Close() })
	store := codeindex.NewStore(lazy)
	mainDir, agentDir := filepath.Join(base, "main"), filepath.Join(base, "agent")
	writeTree(t, mainDir, sharedTree(111))
	writeTree(t, agentDir, sharedTree(222))
	emb := &recordingEmbedder{}
	mainIdx, _ := newTestIndexer(t, store, mainDir, codeindex.IndexerOptions{Embedder: emb})
	agentIdx, agentWS := newTestIndexer(t, store, agentDir, codeindex.IndexerOptions{Embedder: emb})

	if st, err := mainIdx.Sync(ctx); err != nil || st.ParsedFiles != 2 {
		t.Fatalf("first worktree: %+v, %v", st, err)
	}
	if sent := emb.embedded(t, mainIdx); len(sent) == 0 {
		t.Fatal("control: nothing was embedded")
	}
	st, err := agentIdx.Sync(ctx)
	if err != nil || st.ParsedFiles != 1 || st.TotalFiles != 2 {
		t.Errorf("second worktree: %+v, %v, want only limit.go parsed", st, err)
	}
	if sent := strings.Join(emb.embedded(t, agentIdx), "\n"); strings.Contains(sent, "Untouched") || !strings.Contains(sent, "222") {
		t.Errorf("sent to the embedding model again: %q", sent)
	}
	checkIndex(t, lazy, 3)

	for idx, want := range map[*codeindex.Indexer][2]string{mainIdx: {"111", "222"}, agentIdx: {"222", "111"}} {
		if got := hitText(t, idx, "RateLimit"); !strings.Contains(got, want[0]) || strings.Contains(got, want[1]) {
			t.Errorf("a worktree finds the code of the other one: %q", got)
		}
	}

	// A change here leaves the other worktree with what it has, and drops the
	// old version that no worktree has any more.
	writeTree(t, mainDir, sharedTree(333))
	writeTree(t, mainDir, map[string]string{"other.go": "package demo\n\nfunc Renamed() string { return \"new\" }\n"})
	if got := hitText(t, mainIdx, "Untouched"); strings.Contains(got, "Untouched") {
		t.Errorf("the old text of a changed file is still found: %q", got)
	}
	if got := hitText(t, agentIdx, "Untouched"); !strings.Contains(got, "same") {
		t.Errorf("a change in one worktree took the file from the other: %q", got)
	}
	checkIndex(t, lazy, 4)

	if err := store.PurgeWorktree(ctx, agentWS.WorktreeRoot); err != nil {
		t.Fatal(err)
	}
	checkIndex(t, lazy, 2)
	if got := hitText(t, mainIdx, "RateLimit"); !strings.Contains(got, "333") {
		t.Errorf("removing a worktree took code from the other: %q", got)
	}
}

// A team starts its members at the same moment, on a project never indexed.
func TestWorktreesIndexedAtOnceShareOneCopy(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	path := filepath.Join(base, "state.db")
	files := map[string]string{}
	for i := range 30 {
		files[fmt.Sprintf("f%d.go", i)] = fmt.Sprintf("package demo\n\nfunc Worker%d() int { return %d }\n", i, i)
	}
	var wg sync.WaitGroup
	for i := range 4 {
		dir := filepath.Join(base, fmt.Sprintf("wt%d", i))
		writeTree(t, dir, files)
		lazy := sqlite.NewLazy(path, codeindex.Migrations()) // a process of its own
		t.Cleanup(func() { _ = lazy.Close() })
		idx, ws := newTestIndexer(t, codeindex.NewStore(lazy), dir, codeindex.IndexerOptions{})
		wg.Go(func() {
			if st, err := idx.Sync(context.Background()); err != nil || st.TotalFiles != len(files) {
				t.Errorf("sync: %+v, %v", st, err)
			}
			if got := indexedPaths(t, codeindex.NewStore(lazy), ws.WorktreeRoot); len(got) != len(files) {
				t.Errorf("%d files indexed, want %d", len(got), len(files))
			}
		})
	}
	wg.Wait()
	lazy := sqlite.NewLazy(path, codeindex.Migrations())
	t.Cleanup(func() { _ = lazy.Close() })
	checkIndex(t, lazy, len(files))
}

// Another process may drop a content between the moment a sync finds it and the
// moment it is used.
func TestAContentDroppedMeanwhileIsReadAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	lazy := sqlite.NewLazy(filepath.Join(base, "state.db"), codeindex.Migrations())
	t.Cleanup(func() { _ = lazy.Close() })
	store := codeindex.NewStore(lazy)
	dir := filepath.Join(base, "wt")
	writeTree(t, dir, sharedTree(1))
	idx, ws := newTestIndexer(t, store, dir, codeindex.IndexerOptions{})
	gone := codeindex.ScannedFile{RelPath: "limit.go", SHA256: "gone", Language: "go"}
	if err := store.ApplySyncBatch(ctx, ws.WorktreeRoot, codeindex.SyncBatch{Shared: []codeindex.ScannedFile{gone}, Final: true}); err != nil {
		t.Fatal(err)
	}
	if got := indexedPaths(t, store, ws.WorktreeRoot); len(got) != 0 {
		t.Errorf("indexed without a content: %q", got)
	}
	if got := hitPaths(t, idx, "RateLimit"); !slices.Contains(got, "limit.go") {
		t.Errorf("the next search does not find the file: %q", got)
	}
}

func TestIndexOfAnEarlierKodeIsKeptAndShared(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	path := filepath.Join(base, "state.db")
	mainDir, agentDir := filepath.Join(base, "main"), filepath.Join(base, "agent")
	writeTree(t, mainDir, sharedTree(111))
	writeTree(t, agentDir, sharedTree(222))
	syncBoth := func(lazy *sqlite.LazyDB) (parsed int, sent []string) {
		emb := &recordingEmbedder{}
		for _, dir := range []string{mainDir, agentDir} {
			idx, _ := newTestIndexer(t, codeindex.NewStore(lazy), dir, codeindex.IndexerOptions{Embedder: emb})
			st, err := idx.Sync(ctx)
			if err != nil {
				t.Fatal(err)
			}
			parsed += st.ParsedFiles
			sent = append(sent, emb.embedded(t, idx)...)
			if got := hitText(t, idx, "RateLimit"); strings.Contains(got, "111") == strings.Contains(got, "222") {
				t.Errorf("%s finds %q", filepath.Base(dir), got)
			}
			if err := idx.Close(); err != nil {
				t.Fatal(err)
			}
		}
		return parsed, sent
	}
	fresh := sqlite.NewLazy(path, codeindex.Migrations())
	syncBoth(fresh)
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	old := toOldTables(t, path, len(codeindex.Migrations())-1)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded := sqlite.NewLazy(path, codeindex.Migrations())
	t.Cleanup(func() { _ = upgraded.Close() })
	parsed, sent := syncBoth(upgraded)
	if parsed != 0 || slices.ContainsFunc(sent, func(s string) bool { return strings.Contains(s, "func") }) {
		t.Errorf("after the upgrade %d files were parsed and %q embedded again", parsed, sent)
	}
	checkIndex(t, upgraded, 3)
}

// A file the index knows from another worktree is new to this worktree's tree
// on the server.
func TestAFileKnownFromAnotherWorktreeIsStillUploaded(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	base := t.TempDir()
	repo, agentDir := filepath.Join(base, "repo"), filepath.Join(base, "agent")
	added := map[string]string{"added.go": "package demo\n\nfunc AddedLater() int { return 5 }\n"}
	writeTree(t, repo, sharedTree(1))
	writeTree(t, agentDir, added)
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{})
	fx.settle(t)
	agentIdx, _ := newTestIndexer(t, codeindex.NewStore(fx.db), agentDir, codeindex.IndexerOptions{})
	if _, err := agentIdx.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	writeTree(t, repo, added)
	fx.settle(t)
	if text := fake.serverText(); !strings.Contains(text, "AddedLater") {
		t.Errorf("the server does not hold the added file: %q", text)
	}
}
