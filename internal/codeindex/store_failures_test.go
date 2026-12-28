package codeindex_test

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
)

type failingDBProvider struct{ err error }

func (p failingDBProvider) DB(context.Context) (*sql.DB, error) { return nil, p.err }

type closedDBProvider struct{ db *sql.DB }

func (p closedDBProvider) DB(context.Context) (*sql.DB, error) { return p.db, nil }

func TestStoreReportsDatabaseFailures(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	want := errors.New("index database unavailable")
	providers := map[string]codeindex.DBProvider{"unavailable": failingDBProvider{err: want}}
	closed, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	providers["closed"] = closedDBProvider{db: closed}

	for name, provider := range providers {
		t.Run(name, func(t *testing.T) {
			s := codeindex.NewStore(provider)
			checks := map[string]error{
				"FileHashes": func() error { _, err := s.FileHashes(ctx, "/wt"); return err }(),
				"LookupCachedOutline": func() error {
					_, _, err := s.LookupCachedOutline(ctx, "a.go", "hash")
					return err
				}(),
				"ApplySyncBatch": s.ApplySyncBatch(ctx, "/wt", codeindex.SyncBatch{
					Upserts: []codeindex.IndexedFileRecord{{File: codeindex.ScannedFile{RelPath: "a.go"}}},
				}),
				"PurgeWorktree": s.PurgeWorktree(ctx, "/wt"),
				"PendingEmbeddingChunks": func() error {
					_, err := s.PendingEmbeddingChunks(ctx, "/wt", "model", 10)
					return err
				}(),
				"SaveChunkEmbeddings": s.SaveChunkEmbeddings(ctx, "model", []codeindex.ChunkEmbedding{{ChunkID: 1, Vector: []float32{1}}}),
				"MarkEmbeddingFailed": s.MarkEmbeddingFailed(ctx, "model", []int64{1}),
			}
			for op, err := range checks {
				if err == nil {
					t.Errorf("%s succeeded against a broken database", op)
				}
			}
			idx := codeindex.NewIndexer(codeindex.IndexerOptions{
				Workspace: config.WorkspacePaths{WorktreeRoot: "/wt"},
				Store:     s,
			})
			if _, err := idx.Status(ctx); err == nil {
				t.Error("Status succeeded against a broken database")
			}
		})
	}
}

func TestStoreAndVectorHelpersIgnoreEmptyInput(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	var nilStore *codeindex.Store
	if err := nilStore.PurgeWorktree(ctx, "/wt"); err != nil {
		t.Errorf("nil store PurgeWorktree = %v", err)
	}
	s := codeindex.NewStore(failingDBProvider{err: errors.New("must not be reached")})
	if err := s.PurgeWorktree(ctx, ""); err != nil {
		t.Errorf("PurgeWorktree empty root = %v", err)
	}
	if err := s.ApplySyncBatch(ctx, "/wt", codeindex.SyncBatch{}); err != nil {
		t.Errorf("empty ApplySyncBatch = %v", err)
	}
	if items, err := s.PendingEmbeddingChunks(ctx, "/wt", " ", 10); err != nil || items != nil {
		t.Errorf("PendingEmbeddingChunks without model = %v, %v", items, err)
	}
	if items, err := s.PendingEmbeddingChunks(ctx, "/wt", "model", 0); err != nil || items != nil {
		t.Errorf("PendingEmbeddingChunks without limit = %v, %v", items, err)
	}
	if err := s.SaveChunkEmbeddings(ctx, " ", []codeindex.ChunkEmbedding{{ChunkID: 1}}); err != nil {
		t.Errorf("SaveChunkEmbeddings without model = %v", err)
	}
	if err := s.SaveChunkEmbeddings(ctx, "model", nil); err != nil {
		t.Errorf("SaveChunkEmbeddings without items = %v", err)
	}

	for _, vec := range [][]float32{nil, {0, 0}, {float32(1), float32(math.NaN())}} {
		if blob, dim, ok := codeindex.EncodeNormalizedFloat32(vec); ok || blob != nil || dim != 0 {
			t.Errorf("EncodeNormalizedFloat32(%v) = %v, %d, %v; want refused", vec, blob, dim, ok)
		}
	}
	if blob, dim, ok := codeindex.EncodeNormalizedFloat32([]float32{3, 4}); !ok || dim != 2 || len(blob) != 8 {
		t.Errorf("EncodeNormalizedFloat32(3,4) = %v, %d, %v", blob, dim, ok)
	}
	if _, ok := codeindex.DecodeFloat32Vector([]byte{1, 2, 3}, 2); ok {
		t.Error("DecodeFloat32Vector accepted a truncated blob")
	}
	if _, ok := codeindex.DecodeFloat32Vector(nil, 0); ok {
		t.Error("DecodeFloat32Vector accepted zero dim")
	}
	if _, ok := codeindex.DotProductNormalized(nil, nil); ok {
		t.Error("DotProductNormalized accepted empty input")
	}
	if _, ok := codeindex.DotProductNormalized([]float32{1}, []byte{1, 2}); ok {
		t.Error("DotProductNormalized accepted a wrong-sized blob")
	}
	nanBlob := make([]byte, 4)
	nanBlob[0], nanBlob[1], nanBlob[2], nanBlob[3] = 0, 0, 0xc0, 0x7f
	if _, ok := codeindex.DotProductNormalized([]float32{1}, nanBlob); ok {
		t.Error("DotProductNormalized accepted a NaN vector")
	}
}
