package codeindex

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func TestScanVectorChunksSurvivesConcurrentChunkDeletion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	dbPath := filepath.Join(base, "state.db")
	repo := filepath.Join(base, "repo")
	home := filepath.Join(base, "home")
	for _, d := range []string{repo, filepath.Join(home, ".kode")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for rel, body := range map[string]string{
		"a.go": "package demo\n\nfunc Alpha() {}\n",
		"b.go": "package demo\n\nfunc Beta() {}\n",
		"c.go": "package demo\n\nfunc Gamma() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ws, err := config.ResolveWorkspace(repo, filepath.Join(home, ".kode"))
	if err != nil {
		t.Fatal(err)
	}
	ws.UserHomeDir = home
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	lazyA := sqlite.NewLazy(dbPath, Migrations())
	lazyB := sqlite.NewLazy(dbPath, Migrations())
	t.Cleanup(func() { _ = lazyA.Close(); _ = lazyB.Close() })

	storeA := NewStore(lazyA)
	idx := NewIndexer(IndexerOptions{Workspace: ws, WorkspaceRoot: root, Store: storeA})
	t.Cleanup(func() { _ = idx.Close() })
	if _, err := idx.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	pending, err := storeA.PendingEmbeddingChunks(ctx, ws.WorktreeRoot, "emb", 100)
	if err != nil {
		t.Fatal(err)
	}
	var items []ChunkEmbedding
	for _, p := range pending {
		var vec []float32
		switch p.RelPath {
		case "a.go":
			vec = []float32{1, 0}
		case "b.go":
			vec = []float32{0.9, 0.4358899}
		default:
			vec = []float32{0.8, 0.6}
		}
		items = append(items, ChunkEmbedding{ChunkID: p.ChunkID, Vector: vec})
	}
	if err := storeA.SaveChunkEmbeddings(ctx, "emb", items); err != nil {
		t.Fatal(err)
	}

	dbA, err := lazyA.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dbB, err := lazyB.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var once sync.Once
	var deleteErr error
	pick := candidatePick{
		limit: 32,
		exclude: func(rel string) bool {
			if rel == "a.go" {
				once.Do(func() {
					// Simulate another session deleting b.go between the scan and row loads.
					if _, err := dbB.ExecContext(ctx, `DELETE FROM code_files WHERE worktree_root = ? AND rel_path = 'b.go';`, ws.WorktreeRoot); err != nil {
						deleteErr = err
						return
					}
					_, deleteErr = dbB.ExecContext(ctx, dropUnusedContentsSQL)
				})
			}
			return false
		},
	}

	hits, warn := scanVectorChunks(ctx, dbA, ws.WorktreeRoot, "", vectorQuery{
		model:     "emb",
		dim:       2,
		normQuery: []float32{1, 0},
	}, pick)
	if deleteErr != nil {
		t.Fatalf("concurrent delete from second connection failed (write blocked?): %v", deleteErr)
	}
	if warn != "" {
		t.Fatalf("scanVectorChunks returned warning on concurrent delete: %q", warn)
	}
	var gotPaths []string
	for _, h := range hits {
		if !slices.Contains(gotPaths, h.RelPath) {
			gotPaths = append(gotPaths, h.RelPath)
		}
	}
	if !slices.Contains(gotPaths, "a.go") || !slices.Contains(gotPaths, "c.go") || slices.Contains(gotPaths, "b.go") {
		t.Fatalf("scanVectorChunks hits = %q, want a.go and c.go without deleted b.go", gotPaths)
	}
}
