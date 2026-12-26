package codeindex_test

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// fileListBudget is the budget these tests give a list, so that any waiting
// they see is the list's own decision and not a scan that took a while.
const fileListBudget = 30 * time.Second

// A symlink is offered when it resolves inside the worktree to a file and a
// directory, and never when its own name makes it ignored or private, or when
// there is nothing regular behind it.
func TestFileListOffersSymlinksOnlyWhenTheyResolveInsideTheWorktree(t *testing.T) {
	t.Parallel()

	repoDir, _, ws, root := newFileListFixture(t)
	writeTree(t, repoDir, map[string]string{
		".gitignore":     "*.log\ndist/\n",
		"notes.txt":      "notes\n",
		"pkg/a.go":       "package pkg\n",
		"zreal/keep.txt": "keep\n",
	})
	if err := syscall.Mkfifo(filepath.Join(repoDir, "pipe.fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"pkg_link":  "pkg",         // a directory inside the worktree
		"copy.txt":  "notes.txt",   // a file inside the worktree
		"build.log": "notes.txt",   // an ignored name
		"dist":      "zreal",       // ignored under its directory spelling
		"id_rsa":    "notes.txt",   // a secret file name
		"dangling":  "nowhere.txt", // points at nothing
		"pipe_link": "pipe.fifo",   // points at something that is not a file
	} {
		if err := os.Symlink(target, filepath.Join(repoDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	fl := codeindex.NewFileList(codeindex.FileListOptions{Workspace: ws, WorkspaceRoot: root, WaitBudget: fileListBudget})
	defer func() { _ = fl.Close() }()

	want := []string{".gitignore", "copy.txt", "notes.txt", "pkg/", "pkg/a.go", "pkg_link/", "zreal/", "zreal/keep.txt"}
	if got := fl.Entries(); !slices.Equal(got, want) {
		t.Errorf("Entries() =\n  %q\nwant:\n  %q", got, want)
	}
}

// A negative budget means the caller is never held up: the menu is filled in
// when the background scan reports, not while it runs.
func TestFileListWithANegativeWaitBudgetNeverHoldsTheCaller(t *testing.T) {
	t.Parallel()

	repoDir, _, ws, root := newFileListFixture(t)
	writeTree(t, repoDir, map[string]string{"notes.txt": "notes\n"})
	scanned := make(chan struct{}, 1)
	fl := codeindex.NewFileList(codeindex.FileListOptions{
		Workspace:     ws,
		WorkspaceRoot: root,
		WaitBudget:    -1,
		OnUpdate: func() {
			select {
			case scanned <- struct{}{}:
			default:
			}
		},
	})
	defer func() { _ = fl.Close() }()

	if got := fl.Entries(); got != nil {
		t.Errorf("Entries() on a cold list = %q; it waited for the scan", got)
	}
	select {
	case <-scanned:
	case <-time.After(fileListBudget):
		t.Fatal("the background scan never reported")
	}
	if got := fl.Entries(); !slices.Contains(got, "notes.txt") {
		t.Errorf("Entries() after the scan = %q, want notes.txt", got)
	}
}

func TestFileListWithoutAWorkspaceAndAfterClose(t *testing.T) {
	t.Parallel()

	t.Run("no workspace root", func(t *testing.T) {
		fl := codeindex.NewFileList(codeindex.FileListOptions{})
		fl.WarmAsync()
		if got := fl.Entries(); got != nil {
			t.Errorf("Entries() = %q without a workspace root", got)
		}
		if err := fl.Close(); err != nil {
			t.Errorf("Close() = %v", err)
		}
	})

	t.Run("a nil list answers like an empty one", func(t *testing.T) {
		var fl *codeindex.FileList
		fl.WarmAsync()
		fl.Invalidate()
		if got := fl.Entries(); got != nil {
			t.Errorf("Entries() = %q on a nil list", got)
		}
		if err := fl.Close(); err != nil {
			t.Errorf("Close() = %v on a nil list", err)
		}
	})

	t.Run("a closed list keeps what it had", func(t *testing.T) {
		repoDir, _, ws, root := newFileListFixture(t)
		writeTree(t, repoDir, map[string]string{"notes.txt": "notes\n"})
		fl := codeindex.NewFileList(codeindex.FileListOptions{Workspace: ws, WorkspaceRoot: root, WaitBudget: fileListBudget})
		before := fl.Entries()
		if len(before) == 0 {
			t.Fatal("Entries() = nothing before Close")
		}
		if err := fl.Close(); err != nil {
			t.Fatalf("Close() = %v", err)
		}
		if err := fl.Close(); err != nil {
			t.Fatalf("second Close() = %v", err)
		}
		if after := fl.Entries(); !slices.Equal(after, before) {
			t.Errorf("Entries() after Close = %q, want %q", after, before)
		}
	})
}

// A workspace that is gone gives no paths and no error: the menu simply has
// nothing to offer.
func TestFileListReportsNothingWhenTheWorktreeIsGone(t *testing.T) {
	t.Parallel()

	t.Run("the directory was removed", func(t *testing.T) {
		repoDir, _, ws, root := newFileListFixture(t)
		writeTree(t, repoDir, map[string]string{"notes.txt": "notes\n"})
		if err := os.RemoveAll(repoDir); err != nil {
			t.Fatal(err)
		}
		fl := codeindex.NewFileList(codeindex.FileListOptions{Workspace: ws, WorkspaceRoot: root, WaitBudget: fileListBudget})
		defer func() { _ = fl.Close() }()
		if got := fl.Entries(); len(got) != 0 {
			t.Errorf("Entries() = %q for a worktree that is gone", got)
		}
	})

	t.Run("the root no longer answers", func(t *testing.T) {
		repoDir, _, ws, root := newFileListFixture(t)
		writeTree(t, repoDir, map[string]string{"notes.txt": "notes\n"})
		if err := root.Close(); err != nil {
			t.Fatal(err)
		}
		fl := codeindex.NewFileList(codeindex.FileListOptions{Workspace: ws, WorkspaceRoot: root, WaitBudget: fileListBudget})
		defer func() { _ = fl.Close() }()
		if got := fl.Entries(); len(got) != 0 {
			t.Errorf("Entries() = %q for a root that is already closed", got)
		}
	})
}

// A directory kode cannot read is listed as a name, and its contents are left
// out; the rest of the worktree is still offered.
func TestFileListSkipsTheContentsOfADirectoryItCannotRead(t *testing.T) {
	t.Parallel()

	repoDir, _, ws, root := newFileListFixture(t)
	writeTree(t, repoDir, map[string]string{"locked/inside.go": "package inside\n", "notes.txt": "notes\n"})
	locked := filepath.Join(repoDir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	fl := codeindex.NewFileList(codeindex.FileListOptions{Workspace: ws, WorkspaceRoot: root, WaitBudget: fileListBudget})
	defer func() { _ = fl.Close() }()

	want := []string{"locked/", "notes.txt"}
	if got := fl.Entries(); !slices.Equal(got, want) {
		t.Errorf("Entries() =\n  %q\nwant:\n  %q", got, want)
	}
}

// Kode's own home is never offered as a mention, even when it sits inside the
// worktree it belongs to.
func TestFileListLeavesOutKodesOwnHomeInsideTheWorktree(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeDir := filepath.Join(repoDir, ".kode")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTree(t, repoDir, map[string]string{
		"notes.txt":              "notes\n",
		".kode/config.yaml":      "ui:\n  tui: classic\n",
		".kode/sessions/s1.json": "{}\n",
	})
	ws, err := config.ResolveWorkspace(repoDir, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	fl := codeindex.NewFileList(codeindex.FileListOptions{Workspace: ws, WorkspaceRoot: root, WaitBudget: fileListBudget})
	defer func() { _ = fl.Close() }()

	if got := fl.Entries(); !slices.Equal(got, []string{"notes.txt"}) {
		t.Errorf("Entries() = %q, want only notes.txt: kode's home %s is inside %s",
			got, ws.HomeDir, ws.WorktreeRoot)
	}
}

// The list stops at its limits and returns what it had, never nothing.
func TestFileListStopsAtItsVisitAndEntryLimits(t *testing.T) {
	t.Parallel()

	t.Run("visits", func(t *testing.T) {
		t.Parallel()
		repoDir, _, ws, root := newFileListFixture(t)
		writeTree(t, repoDir, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n", "d.txt": "d\n"})
		entries := func(maxVisited int) []string {
			fl := codeindex.NewFileList(codeindex.FileListOptions{
				Workspace: ws, WorkspaceRoot: root, MaxVisited: maxVisited, WaitBudget: fileListBudget,
			})
			defer func() { _ = fl.Close() }()
			return fl.Entries()
		}
		full := entries(0)
		if len(full) == 0 {
			t.Fatal("the fixture offered no paths at all")
		}
		got := entries(3)
		if len(got) == 0 || len(got) >= len(full) || !slices.Equal(got, full[:len(got)]) {
			t.Errorf("Entries() with MaxVisited 3 = %q, want the beginning of %q", got, full)
		}
	})

	t.Run("directories", func(t *testing.T) {
		t.Parallel()
		repoDir, _, ws, root := newFileListFixture(t)
		for _, dir := range []string{"a", "b"} {
			if err := os.MkdirAll(filepath.Join(repoDir, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		fl := codeindex.NewFileList(codeindex.FileListOptions{
			Workspace: ws, WorkspaceRoot: root, MaxEntries: 1, WaitBudget: fileListBudget,
		})
		defer func() { _ = fl.Close() }()
		if got := fl.Entries(); !slices.Equal(got, []string{"a/"}) {
			t.Errorf("Entries() with MaxEntries 1 = %q, want [a/]", got)
		}
	})

	for _, tc := range []struct {
		name   string
		target string
	}{
		{"a symlinked directory", "zreal"},
		{"a symlinked file", "a.txt"},
	} {
		t.Run(tc.name+" at the cap", func(t *testing.T) {
			t.Parallel()
			repoDir, _, ws, root := newFileListFixture(t)
			writeTree(t, repoDir, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "zreal/keep.txt": "k\n"})
			if err := os.Symlink(tc.target, filepath.Join(repoDir, "zlink")); err != nil {
				t.Fatal(err)
			}
			fl := codeindex.NewFileList(codeindex.FileListOptions{
				Workspace: ws, WorkspaceRoot: root, MaxEntries: 2, WaitBudget: fileListBudget,
			})
			defer func() { _ = fl.Close() }()
			if got := fl.Entries(); !slices.Equal(got, []string{"a.txt", "b.txt"}) {
				t.Errorf("Entries() with MaxEntries 2 = %q, want [a.txt b.txt]", got)
			}
		})
	}
}
