package codeindex_test

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func waitEmbeddingIdle(t *testing.T, idx *codeindex.Indexer) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !codeindex.EmbeddingIdle(idx) {
		if time.Now().After(deadline) {
			t.Fatal("background embedding still running")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestBackgroundEmbeddingDoesNotStallAfterThreeLeadingRefusedChunks(t *testing.T) {
	t.Parallel()

	for name, poisonCount := range map[string]int{
		"four leading refused chunks":           4,
		"full batch of 35 leading refused ones": 35,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := newTestStore(t)
			work := filepath.Join(t.TempDir(), "repo")
			files := map[string]string{
				"z_good1.go": "package p\n\nfunc GoodOne() {}\n",
				"z_good2.go": "package p\n\nfunc GoodTwo() {}\n",
			}
			for i := range poisonCount {
				files[fmt.Sprintf("a_poison_%02d.txt", i)] = fmt.Sprintf("POISON chunk %02d\n", i)
			}
			writeTree(t, work, files)

			emb := &rejectingEmbedder{refusal: &httpclient.StatusError{StatusCode: http.StatusBadRequest}}
			idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{Embedder: emb})
			if _, err := idx.Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitEmbeddingIdle(t, idx)

			st, err := idx.Status(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if st.PendingEmbeddings != 0 {
				t.Fatalf("embeddings stalled with %d pending chunks (status=%+v)", st.PendingEmbeddings, st)
			}
			if st.EmbeddedChunks < 2 {
				t.Fatalf("good chunks were not embedded (status=%+v)", st)
			}
		})
	}
}

type alwaysRefusingEmbedder struct {
	mu    sync.Mutex
	calls int
}

func (e *alwaysRefusingEmbedder) Embed(_ context.Context, inputs []string) (string, [][]float32, bool, error) {
	if len(inputs) == 0 {
		return "bad-model", nil, true, nil
	}
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	return "bad-model", nil, true, &httpclient.StatusError{StatusCode: http.StatusBadRequest, Body: "unknown model"}
}

func TestBrokenEmbeddingEndpointDoesNotMarkChunksFailed(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	files := make(map[string]string, 10)
	for i := range 10 {
		files[fmt.Sprintf("f%02d.go", i)] = fmt.Sprintf("package p\n\nfunc F%02d() {}\n", i)
	}
	writeTree(t, work, files)

	emb := &alwaysRefusingEmbedder{}
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{Embedder: emb})
	if _, err := idx.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitEmbeddingIdle(t, idx)

	st, err := idx.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.PendingEmbeddings != st.Chunks || st.Chunks == 0 {
		t.Fatalf("broken endpoint marked chunks as failed: status=%+v", st)
	}
	emb.mu.Lock()
	calls := emb.calls
	emb.mu.Unlock()
	if calls > 6 {
		t.Fatalf("broken endpoint sent %d requests, want early stop (<= 6)", calls)
	}
}
