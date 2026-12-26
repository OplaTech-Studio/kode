package codeindex_test

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
)

func newFileListFixture(t *testing.T) (repoDir, homeDir string, ws config.WorkspacePaths, root *os.Root) {
	t.Helper()
	base := t.TempDir()
	repoDir = filepath.Join(base, "repo")
	homeDir = filepath.Join(base, "kode-home")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var err error
	ws, err = config.ResolveWorkspace(repoDir, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	root, err = os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return repoDir, homeDir, ws, root
}

func TestFileListRespectsGitignoreGuardsAndExclusions(t *testing.T) {
	t.Parallel()

	repoDir, homeDir, ws, root := newFileListFixture(t)
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideSecret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), []byte("ui:\n  tui: classic\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(".gitignore", "dist/\n*.log\n!keep.log\n")
	write("internal/.gitignore", "generated/\n")
	write(".git/config", "[core]\n")
	write(".git/info/exclude", "excluded_by_git.txt\n")
	write("README.md", "# kode\n")
	write("keep.log", "kept\n")
	write("drop.log", "ignored\n")
	write("excluded_by_git.txt", "ignored\n")
	write("dist/app", "binary\n")
	write("internal/ui/editor.go", "package ui\n")
	write("internal/generated/foo.go", "package generated\n")
	write(".env", "API_KEY=secret\n")
	write(".env.local", "API_KEY=secret\n")
	write("id_rsa", "PRIVATE KEY\n")
	write(".kode/worktrees/sub1/README.md", "sub worktree\n")
	write("docs/a b.txt", "spaces\n")

	// Abuse cases: symlinks escaping worktree, pointing into .git, pointing into ~/.kode, and a FIFO.
	if err := os.Symlink(outsideSecret, filepath.Join(repoDir, "escape_link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(repoDir, "git_alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(homeDir, "config.yaml"), filepath.Join(repoDir, "kode_cfg.yaml")); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(repoDir, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	fl := codeindex.NewFileList(codeindex.FileListOptions{
		Workspace:     ws,
		WorkspaceRoot: root,
		WaitBudget:    2 * time.Second,
	})
	defer func() { _ = fl.Close() }()

	got := fl.Entries()
	want := []string{
		".gitignore",
		".kode/",
		"README.md",
		"docs/",
		"docs/a b.txt",
		"internal/",
		"internal/.gitignore",
		"internal/ui/",
		"internal/ui/editor.go",
		"keep.log",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Entries() =\n  %q\nwant:\n  %q", got, want)
	}

	// Cheap refresh after Invalidate picks up newly created files.
	write("cmd/kode/main.go", "package main\n")
	fl.Invalidate()
	gotAfter := fl.Entries()
	if !slices.Contains(gotAfter, "cmd/") || !slices.Contains(gotAfter, "cmd/kode/") || !slices.Contains(gotAfter, "cmd/kode/main.go") {
		t.Fatalf("Entries() after Invalidate missing cmd/kode/main.go: %q", gotAfter)
	}
}

func TestFileListHugeRepositoryStaysBoundedAndLazy(t *testing.T) {
	t.Parallel()

	repoDir, _, ws, root := newFileListFixture(t)

	// Populate 3,500 files across 35 directories.
	for d := range 35 {
		dirPath := filepath.Join(repoDir, "pkg"+strconv.Itoa(d))
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := range 100 {
			p := filepath.Join(dirPath, "file"+strconv.Itoa(f)+".go")
			if err := os.WriteFile(p, []byte("package p\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	updated := make(chan struct{}, 1)
	start := time.Now()
	fl := codeindex.NewFileList(codeindex.FileListOptions{
		Workspace:     ws,
		WorkspaceRoot: root,
		MaxEntries:    500,
		OnUpdate: func() {
			select {
			case updated <- struct{}{}:
			default:
			}
		},
	})
	defer func() { _ = fl.Close() }()

	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("NewFileList took %v; construction must do zero eager filesystem work", elapsed)
	}

	fl.WarmAsync()
	select {
	case <-updated:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for async file list scan")
	}

	callStart := time.Now()
	entries := fl.Entries()
	if callElapsed := time.Since(callStart); callElapsed > 5*time.Millisecond {
		t.Fatalf("cached Entries() took %v; must not block input", callElapsed)
	}
	if len(entries) != 500 {
		t.Fatalf("len(Entries()) = %d, want bounded at 500", len(entries))
	}
}
