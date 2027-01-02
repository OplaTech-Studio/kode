package codeindex_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

func TestBinaryFilesDoNotConsumeFileCapOrEvictSourceFiles(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		nameFmt string
		payload []byte
	}{
		"known binary extension": {
			nameFmt: "assets/img%d.png",
			payload: []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"),
		},
		"extensionless binary": {
			nameFmt: "assets/blob%d",
			payload: []byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00"),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertBinaryFilesDoNotEvictSource(t, tc.nameFmt, tc.payload)
		})
	}
}

func assertBinaryFilesDoNotEvictSource(t *testing.T, nameFmt string, payload []byte) {
	t.Helper()

	ctx := context.Background()
	store := newTestStore(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeTree(t, repo, map[string]string{
		"src/main.go": "package main\n\nfunc RealSymbol() string { return \"ok\" }\n",
	})
	idx, ws := newTestIndexer(t, store, repo, codeindex.IndexerOptions{})
	codeindex.SetMaxFiles(idx, 3)

	if _, err := idx.Sync(ctx); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	if got := hitPaths(t, idx, "RealSymbol"); !slices.Contains(got, "src/main.go") {
		t.Fatalf("control: RealSymbol not found before binaries: %q", got)
	}

	for i := range 4 {
		p := filepath.Join(repo, filepath.FromSlash(fmt.Sprintf(nameFmt, i)))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, payload, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	st, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("sync with binaries: %v", err)
	}
	if st.TotalFiles != 1 {
		t.Fatalf("TotalFiles = %d, want 1 (stats=%+v)", st.TotalFiles, st)
	}
	if got := indexedPaths(t, store, ws.WorktreeRoot); !slices.Equal(got, []string{"src/main.go"}) {
		t.Fatalf("src/main.go was evicted by binary files; indexed=%q", got)
	}
	resp, err := idx.Search(ctx, codeindex.SearchRequest{Query: "RealSymbol"})
	if err != nil || len(resp.Hits) == 0 {
		t.Fatalf("RealSymbol lost after adding binary files: hits=%+v err=%v", resp.Hits, err)
	}
}

func TestReadOutlineDirectorySkipsBinaryFilesBeforeFileCap(t *testing.T) {
	t.Parallel()

	ws, idx := setupTestIndexer(t, nil, nil, nil)
	for i := range 45 {
		p := filepath.Join(ws.WorktreeRoot, "mix", fmt.Sprintf("a_blob_%02d", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("BIN\x00\x01\x02payload"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRepoFile(t, ws.WorktreeRoot, "mix/z_real.go", "package mix\n\nfunc RealOutlineFunc() {}\n")

	out := runOutline(t, readOutlineTool(t, idx), "mix")
	if out.IsError {
		t.Fatalf("read_outline mix: %+v", out)
	}
	if !strings.Contains(out.Content, "RealOutlineFunc") {
		t.Fatalf("binary files crowded out z_real.go from directory outline:\n%s", out.Content)
	}
	if strings.Contains(out.Content, "a_blob_") {
		t.Fatalf("directory outline included binary files:\n%s", out.Content)
	}
}
