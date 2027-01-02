package codeindex_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestSyncAppliesInfoExcludeInSubmoduleAndBareWorktree(t *testing.T) {
	t.Run("submodule workspace", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg"))

		parent := filepath.Join(base, "parent")
		sub := filepath.Join(parent, "libs", "sub")
		modDir := filepath.Join(parent, ".git", "modules", "libs", "sub")
		writeTree(t, parent, map[string]string{
			".git/modules/libs/sub/config":       "[core]\n\tworktree = ../../../../libs/sub\n",
			".git/modules/libs/sub/info/exclude": "excluded.go\n",
			"libs/sub/.git":                      "gitdir: ../../.git/modules/libs/sub\n",
			"libs/sub/keep.go":                   "package sub\n",
			"libs/sub/excluded.go":               "package sub\n",
		})
		_ = modDir

		ws, err := config.ResolveWorkspace(sub, filepath.Join(home, ".kode"))
		if err != nil {
			t.Fatal(err)
		}
		ws.UserHomeDir = home
		root, err := os.OpenRoot(ws.WorktreeRoot)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		store := newTestStore(t)
		idx := codeindex.NewIndexer(codeindex.IndexerOptions{Workspace: ws, WorkspaceRoot: root, Store: store})
		t.Cleanup(func() { _ = idx.Close() })

		if _, err := idx.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := indexedPaths(t, store, ws.WorktreeRoot); !slices.Equal(got, []string{"keep.go"}) {
			t.Fatalf("submodule indexed = %q, want [keep.go] (info/exclude missed)", got)
		}
	})

	t.Run("bare repo linked worktree", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg"))

		bare := filepath.Join(base, "repo.git")
		wt := filepath.Join(base, "wt")
		wtAdmin := filepath.Join(bare, "worktrees", "wt")
		writeTree(t, bare, map[string]string{
			"HEAD":                   "ref: refs/heads/main\n",
			"info/exclude":           "local-only.go\n",
			"worktrees/wt/commondir": "../..\n",
			"worktrees/wt/gitdir":    filepath.Join(wt, ".git") + "\n",
		})
		writeTree(t, wt, map[string]string{
			".git":          "gitdir: " + wtAdmin + "\n",
			"keep.go":       "package wt\n",
			"local-only.go": "package wt\n",
		})

		ws, err := config.ResolveWorkspace(wt, filepath.Join(home, ".kode"))
		if err != nil {
			t.Fatal(err)
		}
		ws.UserHomeDir = home
		root, err := os.OpenRoot(ws.WorktreeRoot)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		store := newTestStore(t)
		idx := codeindex.NewIndexer(codeindex.IndexerOptions{Workspace: ws, WorkspaceRoot: root, Store: store})
		t.Cleanup(func() { _ = idx.Close() })

		if _, err := idx.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := indexedPaths(t, store, ws.WorktreeRoot); !slices.Equal(got, []string{"keep.go"}) {
			t.Fatalf("bare worktree indexed = %q, want [keep.go] (bare info/exclude missed)", got)
		}
	})
}

func TestParentGitignoreDoesNotLeakIntoSubmodule(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	xdg := filepath.Join(base, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	writeTree(t, xdg, map[string]string{
		"git/ignore": "*.global\n",
	})

	repo := filepath.Join(base, "repo")
	writeTree(t, repo, map[string]string{
		".git/HEAD":                          "ref: refs/heads/main\n",
		".git/info/exclude":                  "parent-excl.go\n",
		".git/modules/libs/sub/config":       "[core]\n\tworktree = ../../../../libs/sub\n",
		".git/modules/libs/sub/info/exclude": "sub-excl.go\n",
		".gitignore":                         "dist/\n",
		"dist/parent_drop.go":                "package drop\n",
		"parent-excl.go":                     "package drop\n",
		"src/main.go":                        "package main\n",
		"libs/sub/.git":                      "gitdir: ../../.git/modules/libs/sub\n",
		"libs/sub/.gitignore":                "*.sub\n",
		"libs/sub/dist/api.ts":               "export function subAPI() {}\n",
		"libs/sub/parent-excl.go":            "package sub\n",
		"libs/sub/drop.sub":                  "ignored by submodule .gitignore\n",
		"libs/sub/sub-excl.go":               "package sub\n",
		"libs/sub/drop.global":               "ignored by global excludes\n",
		"z_after/dist/drop_after.go":         "package drop\n",
		"z_after/keep.go":                    "package after\n",
	})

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
	store := newTestStore(t)
	idx := codeindex.NewIndexer(codeindex.IndexerOptions{Workspace: ws, WorkspaceRoot: root, Store: store})
	t.Cleanup(func() { _ = idx.Close() })

	if _, err := idx.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := indexedPaths(t, store, ws.WorktreeRoot)
	want := []string{
		".gitignore",
		"libs/sub/.gitignore",
		"libs/sub/dist/api.ts",
		"libs/sub/parent-excl.go",
		"src/main.go",
		"z_after/keep.go",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("indexed paths = %q\nwant          = %q", got, want)
	}
}
