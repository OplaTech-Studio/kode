package codeindex_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func seedSyntheticLargeRepo(tb testing.TB, repoDir string, fileCount int) []string {
	tb.Helper()
	const dirs = 20
	for d := range dirs {
		if err := os.MkdirAll(filepath.Join(repoDir, fmt.Sprintf("pkg%02d", d)), 0o755); err != nil {
			tb.Fatal(err)
		}
	}

	// Backdate mtimes past racyMtimeWindow (2s) so warm unchanged scans exercise the
	// stat (size/mtime/inode) fast path without waiting 2 seconds.
	past := time.Now().Add(-15 * time.Second)
	paths := make([]string, 0, fileCount)
	for i := range fileCount {
		rel := filepath.Join(fmt.Sprintf("pkg%02d", i%dirs), fmt.Sprintf("module_%04d.go", i))
		full := filepath.Join(repoDir, rel)
		src := fmt.Sprintf("package pkg%02d\n\n// ComputeMetric%04d calculates domain score %d.\nfunc ComputeMetric%04d(x int) int {\n\treturn x*%d + %d\n}\n",
			i%dirs, i, i, i, (i%7)+1, i)
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			tb.Fatal(err)
		}
		if err := os.Chtimes(full, past, past); err != nil {
			tb.Fatal(err)
		}
		paths = append(paths, full)
	}
	return paths
}

func newBenchmarkIndexer(tb testing.TB, repoDir, homeDir string) *codeindex.Indexer {
	tb.Helper()
	ws, err := config.ResolveWorkspace(repoDir, homeDir)
	if err != nil {
		tb.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = wsRoot.Close() })

	db := sqlite.NewLazy(ws.StateDBPath, codeindex.Migrations())
	tb.Cleanup(func() { _ = db.Close() })

	idx := codeindex.NewIndexer(codeindex.IndexerOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Store:         codeindex.NewStore(db),
	})
	tb.Cleanup(func() { _ = idx.Close() })
	return idx
}

func TestLargeRepoChangeScanStatFastPathAndSingleEdit(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "home")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	const numFiles = 500
	files := seedSyntheticLargeRepo(t, repoDir, numFiles)
	idx := newBenchmarkIndexer(t, repoDir, homeDir)
	ctx := context.Background()

	// 1. Cold initial sync parses all 500 files.
	cold, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("cold Sync: %v", err)
	}
	if cold.TotalFiles != numFiles || cold.ParsedFiles != numFiles {
		t.Fatalf("cold Sync = %+v, want Total=%d Parsed=%d", cold, numFiles, numFiles)
	}

	// 2. Warm unchanged sync must skip every file via stat (size/mtime/inode).
	warm, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("warm unchanged Sync: %v", err)
	}
	if warm.TotalFiles != numFiles || warm.ParsedFiles != 0 {
		t.Fatalf("warm unchanged Sync = %+v, want Total=%d Parsed=0", warm, numFiles)
	}

	// 3. Touching every file without changing content re-hashes all of them
	// but re-parses none.
	touchFiles(t, files, time.Now().Add(-12*time.Second))
	touched, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("touched Sync: %v", err)
	}
	if touched.TotalFiles != numFiles || touched.ParsedFiles != 0 {
		t.Fatalf("touched Sync = %+v, want Total=%d Parsed=0", touched, numFiles)
	}

	// 4. Editing 1 file must re-hash and re-parse ONLY that 1 file.
	target := files[numFiles/2]
	updated := "package pkg10\n\nfunc PhaseEightUniqueSentinelFunc() string { return \"updated\" }\n"
	if err := os.WriteFile(target, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	pastEdited := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(target, pastEdited, pastEdited); err != nil {
		t.Fatal(err)
	}

	inc, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("incremental 1-file Sync: %v", err)
	}
	if inc.TotalFiles != numFiles || inc.ParsedFiles != 1 {
		t.Fatalf("incremental 1-file Sync = %+v, want Total=%d Parsed=1", inc, numFiles)
	}

	resp, err := idx.Search(ctx, codeindex.SearchRequest{Query: "PhaseEightUniqueSentinelFunc", Limit: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Hits) == 0 || !strings.Contains(resp.Hits[0].Content, "PhaseEightUniqueSentinelFunc") {
		t.Fatalf("expected Search to find newly edited symbol, got %+v", resp.Hits)
	}
}

// touchFiles sets every file's mtime to ts without changing its content.
func touchFiles(tb testing.TB, files []string, ts time.Time) {
	tb.Helper()
	for _, f := range files {
		if err := os.Chtimes(f, ts, ts); err != nil {
			tb.Fatal(err)
		}
	}
}

// BenchmarkIndexChangeScan times one Sync of a 1,000- and a 5,000-file repo in
// three states: nothing changed (stat fast path only), every file touched with
// unchanged content (every file read and hashed, none parsed), and one file
// edited (one file hashed and parsed). stat_files/s counts files checked by
// stat per second, hashed_files/s files read and hashed per second.
func BenchmarkIndexChangeScan(b *testing.B) {
	ctx := context.Background()

	for _, fileCount := range []int{1000, 5000} {
		b.Run(fmt.Sprintf("%d_files", fileCount), func(b *testing.B) {
			base := b.TempDir()
			repoDir := filepath.Join(base, "repo")
			homeDir := filepath.Join(base, "home")
			if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
				b.Fatal(err)
			}
			files := seedSyntheticLargeRepo(b, repoDir, fileCount)
			idx := newBenchmarkIndexer(b, repoDir, homeDir)

			if _, err := idx.Sync(ctx); err != nil {
				b.Fatalf("seed cold Sync: %v", err)
			}

			// Every rewrite moves the mtime forward from an hour ago: far from the
			// racy window, and still in the past however many iterations run.
			mtimeBase := time.Now().Add(-time.Hour)
			seq := 0
			nextMtime := func() time.Time {
				seq++
				return mtimeBase.Add(time.Duration(seq) * time.Millisecond)
			}
			report := func(b *testing.B, unit string) {
				if b.N == 0 || b.Elapsed() <= 0 {
					return
				}
				perScan := b.Elapsed() / time.Duration(b.N)
				b.ReportMetric(float64(perScan.Microseconds())/1000.0, "ms/scan")
				if unit != "" {
					b.ReportMetric(float64(fileCount)/perScan.Seconds(), unit)
				}
			}

			b.Run("warm_unchanged", func(b *testing.B) {
				for range b.N {
					stats, err := idx.Sync(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if stats.ParsedFiles != 0 {
						b.Fatalf("expected 0 parsed files on unchanged scan, got %d", stats.ParsedFiles)
					}
				}
				report(b, "stat_files/s")
			})

			b.Run("all_touched_content_unchanged", func(b *testing.B) {
				for range b.N {
					b.StopTimer()
					touchFiles(b, files, nextMtime())
					b.StartTimer()

					stats, err := idx.Sync(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if stats.TotalFiles != fileCount || stats.ParsedFiles != 0 {
						b.Fatalf("touched scan = %+v, want Total=%d Parsed=0", stats, fileCount)
					}
				}
				report(b, "hashed_files/s")
			})

			b.Run("warm_1_file_edited", func(b *testing.B) {
				target := files[0]
				for range b.N {
					b.StopTimer()
					ts := nextMtime()
					content := fmt.Sprintf("package pkg00\n\nfunc UpdatedBenchIter%d() int { return %d }\n", seq, seq)
					if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
						b.Fatal(err)
					}
					if err := os.Chtimes(target, ts, ts); err != nil {
						b.Fatal(err)
					}
					b.StartTimer()

					stats, err := idx.Sync(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if stats.ParsedFiles != 1 {
						b.Fatalf("expected exactly 1 parsed file, got %d", stats.ParsedFiles)
					}
				}
				report(b, "")
			})
		})
	}
}
