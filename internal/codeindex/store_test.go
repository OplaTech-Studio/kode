package codeindex_test

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func TestStoreWorktreeIsolationCascadeDeleteAndVectorReuse(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "state.db")
	lazy := sqlite.NewLazy(dbPath, codeindex.Migrations())
	t.Cleanup(func() { _ = lazy.Close() })

	store := codeindex.NewStore(lazy)
	ctx := context.Background()

	wtMain := "/repo/main"
	wtBranch := "/repo/.kode/worktrees/task-1"

	srcV1 := []byte("package demo\n\nfunc KeepMe() int { return 1 }\n\nfunc ChangeMe() int { return 2 }\n")
	parsedV1, err := codeindex.ParseFile(ctx, "", "demo.go", srcV1)
	if err != nil {
		t.Fatal(err)
	}

	srcBranch := []byte("package demo\n\nfunc BranchOnlySymbol() string { return \"branch\" }\n")
	parsedBranch, err := codeindex.ParseFile(ctx, "", "demo.go", srcBranch)
	if err != nil {
		t.Fatal(err)
	}

	// Upsert into wtMain and wtBranch sharing the same state.db.
	err = store.ApplySyncBatch(ctx, wtMain, codeindex.SyncBatch{Upserts: []codeindex.IndexedFileRecord{
		{
			File: codeindex.ScannedFile{
				RelPath:   "demo.go",
				SHA256:    "hash_v1",
				Language:  "go",
				LineCount: parsedV1.LineCount,
				ByteSize:  len(srcV1),
			},
			Parsed: parsedV1,
		},
	}})
	if err != nil {
		t.Fatalf("ApplySyncBatch main v1: %v", err)
	}

	err = store.ApplySyncBatch(ctx, wtBranch, codeindex.SyncBatch{Upserts: []codeindex.IndexedFileRecord{
		{
			File: codeindex.ScannedFile{
				RelPath:   "demo.go",
				SHA256:    "hash_branch",
				Language:  "go",
				LineCount: parsedBranch.LineCount,
				ByteSize:  len(srcBranch),
			},
			Parsed: parsedBranch,
		},
	}})
	if err != nil {
		t.Fatalf("ApplySyncBatch branch: %v", err)
	}

	// 1. Verify worktree isolation: main hashes and symbols do not collide with branch worktree.
	mainHashes, err := store.FileHashes(ctx, wtMain)
	if err != nil || mainHashes["demo.go"] != "hash_v1" {
		t.Fatalf("mainHashes = %v, err=%v", mainHashes, err)
	}
	branchHashes, err := store.FileHashes(ctx, wtBranch)
	if err != nil || branchHashes["demo.go"] != "hash_branch" {
		t.Fatalf("branchHashes = %v, err=%v", branchHashes, err)
	}

	cachedBranch, ok, err := store.LookupCachedOutline(ctx, wtBranch, "demo.go", "hash_branch")
	if err != nil || !ok || len(cachedBranch.Symbols) != 1 || cachedBranch.Symbols[0].Name != "BranchOnlySymbol" {
		t.Fatalf("cachedBranch = (%+v, %v, %v)", cachedBranch, ok, err)
	}

	// 2. Embed chunks in wtMain, then modify ONLY ChangeMe() -> KeepMe()'s chunk SHA-256 is unchanged,
	// so its stored embedding vector must be preserved automatically without needing re-embedding!
	pending1, err := store.PendingEmbeddingChunks(ctx, wtMain, "embed-v1", 100)
	if err != nil || len(pending1) < 2 {
		t.Fatalf("pending1 = %d (err=%v), want >= 2 chunks", len(pending1), err)
	}

	embs := make([]codeindex.ChunkEmbedding, len(pending1))
	for i, p := range pending1 {
		embs[i] = codeindex.ChunkEmbedding{
			ChunkID: p.ChunkID,
			Vector:  []float32{float32(i + 1), 0.5, 0.25},
		}
	}
	if err := store.SaveChunkEmbeddings(ctx, "embed-v1", embs); err != nil {
		t.Fatalf("SaveChunkEmbeddings: %v", err)
	}

	srcV2 := []byte("package demo\n\nfunc KeepMe() int { return 1 }\n\nfunc ChangeMe() int { return 999 }\n")
	parsedV2, err := codeindex.ParseFile(ctx, "", "demo.go", srcV2)
	if err != nil {
		t.Fatal(err)
	}
	err = store.ApplySyncBatch(ctx, wtMain, codeindex.SyncBatch{Upserts: []codeindex.IndexedFileRecord{
		{
			File: codeindex.ScannedFile{
				RelPath:   "demo.go",
				SHA256:    "hash_v2",
				Language:  "go",
				LineCount: parsedV2.LineCount,
				ByteSize:  len(srcV2),
			},
			Parsed: parsedV2,
		},
	}, EmbeddingModel: "embed-v1"})
	if err != nil {
		t.Fatalf("ApplySyncBatch main v2: %v", err)
	}

	// Only the modified ChangeMe() chunk should need embedding now; KeepMe() reused its cached vector!
	pending2, err := store.PendingEmbeddingChunks(ctx, wtMain, "embed-v1", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending2) != 1 || pending2[0].SymbolName != "ChangeMe" {
		t.Fatalf("expected only modified ChangeMe chunk pending embedding, got %+v", pending2)
	}

	// 3. Deleting demo.go from wtMain cascades cleanly to ast_symbols, ast_chunks, and ast_chunks_fts
	// while leaving wtBranch intact!
	if err := store.ApplySyncBatch(ctx, wtMain, codeindex.SyncBatch{Deleted: []string{"demo.go"}}); err != nil {
		t.Fatalf("delete demo.go from wtMain: %v", err)
	}
	afterDel, err := store.FileHashes(ctx, wtMain)
	if err != nil || len(afterDel) != 0 {
		t.Fatalf("expected wtMain empty after delete, got %v (err=%v)", afterDel, err)
	}
	_, stillInBranch, err := store.LookupCachedOutline(ctx, wtBranch, "demo.go", "hash_branch")
	if err != nil || !stillInBranch {
		t.Fatalf("deleting from wtMain must not affect wtBranch: ok=%v err=%v", stillInBranch, err)
	}
	if err := store.PurgeWorktree(ctx, wtBranch); err != nil {
		t.Fatalf("PurgeWorktree(wtBranch): %v", err)
	}
	branchAfterPurge, err := store.FileHashes(ctx, wtBranch)
	if err != nil || len(branchAfterPurge) != 0 {
		t.Fatalf("expected wtBranch purged, got %v (err=%v)", branchAfterPurge, err)
	}

	// 4. Vector encoding L2-normalizes valid vectors and rejects NaN/zero vectors.
	blob, dim, ok := codeindex.EncodeNormalizedFloat32([]float32{3, 4})
	if !ok || dim != 2 || len(blob) != 8 {
		t.Fatalf("EncodeNormalizedFloat32([3,4]) = (len=%d, dim=%d, ok=%v)", len(blob), dim, ok)
	}
	dec, ok := codeindex.DecodeFloat32Vector(blob, 2)
	if !ok || math.Abs(float64(dec[0]-0.6)) > 1e-5 || math.Abs(float64(dec[1]-0.8)) > 1e-5 {
		t.Fatalf("DecodeFloat32Vector = %v (ok=%v), want [0.6, 0.8]", dec, ok)
	}
	if _, _, ok := codeindex.EncodeNormalizedFloat32([]float32{0, 0}); ok {
		t.Errorf("zero vector must not encode as normalized vector")
	}
	if _, _, ok := codeindex.EncodeNormalizedFloat32([]float32{float32(math.NaN()), 1}); ok {
		t.Errorf("NaN vector must be rejected")
	}
}
