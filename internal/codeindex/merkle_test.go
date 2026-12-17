package codeindex_test

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func TestSyncRespectsGitignoreOSRootAndDiffsContent(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	kodeHome := filepath.Join(base, "kode-home")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{worktree, kodeHome, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeRepoFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(worktree, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Root .gitignore with directory rule, wildcard, anchored path, negation, and adversarial "**/**/**"
	writeRepoFile(".gitignore", `
# build and vendor
/dist/
*.gen.go
!keep.gen.go
node_modules/
a/**/**/**/**/secret_ignored.txt
`)
	// Nested .gitignore in pkg/sub
	writeRepoFile("pkg/sub/.gitignore", "*.tmp.ts\n")

	// Valid tracked source files
	writeRepoFile("cmd/main.go", "package main\nfunc main() {}\n")
	writeRepoFile("pkg/keep.gen.go", "package pkg\nconst Kept = 1\n")
	writeRepoFile("pkg/sub/service.ts", "export function run(): void {}\n")

	// Files that MUST be excluded:
	writeRepoFile("dist/app.js", "console.log('ignored dist')\n")
	writeRepoFile("pkg/drop.gen.go", "package pkg\nconst Dropped = 1\n")
	writeRepoFile("pkg/sub/cache.tmp.ts", "export const tmp = 1;\n")
	writeRepoFile("node_modules/pkg/index.js", "module.exports = {}\n")
	writeRepoFile("a/b/c/secret_ignored.txt", "ignored\n")
	writeRepoFile(".git/config", "[core]\n")
	writeRepoFile(".kode/worktrees/task-1/cmd/main.go", "package main\n")
	writeRepoFile("assets/logo.bin", "PNG\x00\x01\x02binary")

	// Symlink escaping *os.Root
	outsideFile := filepath.Join(outside, "leak.go")
	if err := os.WriteFile(outsideFile, []byte("package leak\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(worktree, "pkg", "escaped.go")); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	lazyDB := sqlite.NewLazy(filepath.Join(base, "state.db"), codeindex.Migrations())
	t.Cleanup(func() { _ = lazyDB.Close() })
	store := codeindex.NewStore(lazyDB)
	idx := codeindex.NewIndexer(codeindex.IndexerOptions{
		Workspace:     config.WorkspacePaths{WorktreeRoot: worktree, ProjectRoot: worktree, HomeDir: kodeHome},
		WorkspaceRoot: root,
		Store:         store,
	})
	ctx := context.Background()
	indexedPaths := func() []string {
		t.Helper()
		hashes, err := store.FileHashes(ctx, worktree)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Sorted(maps.Keys(hashes))
	}

	if _, err := idx.Sync(ctx); err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	// Only .gitignore files and non-ignored text/code files inside *os.Root should appear.
	wantPaths := []string{
		".gitignore",
		"cmd/main.go",
		"pkg/keep.gen.go",
		"pkg/sub/.gitignore",
		"pkg/sub/service.ts",
	}
	if got := indexedPaths(); !slices.Equal(got, wantPaths) {
		t.Fatalf("indexed paths = %v, want %v", got, wantPaths)
	}

	// Modify one file with the same byte length, add one file, and delete one file.
	writeRepoFile("pkg/keep.gen.go", "package pkg\nconst Kept = 2\n")
	writeRepoFile("pkg/added.py", "def greet():\n    return 'hi'\n")
	if err := os.Remove(filepath.Join(worktree, "cmd", "main.go")); err != nil {
		t.Fatal(err)
	}

	st, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	if st.ParsedFiles != 2 || st.DeletedFiles != 1 || st.TotalFiles != 5 {
		t.Errorf("Sync 2 stats = %+v, want 2 parsed (added + modified), 1 deleted, 5 total", st)
	}
	wantPaths = []string{".gitignore", "pkg/added.py", "pkg/keep.gen.go", "pkg/sub/.gitignore", "pkg/sub/service.ts"}
	if got := indexedPaths(); !slices.Equal(got, wantPaths) {
		t.Fatalf("indexed paths after edit = %v, want %v", got, wantPaths)
	}
}
