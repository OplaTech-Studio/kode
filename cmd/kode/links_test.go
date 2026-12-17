package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestWorkspaceLinkResolverStaysInsideTheWorktree(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	home := filepath.Join(base, "home", ".kode")
	for _, d := range []string{filepath.Join(repo, ".git"), filepath.Join(repo, "img"), home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string) {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(repo, "img", "d.png"))
	write(filepath.Join(repo, ".git", "config"))
	outside := filepath.Join(base, "secret.png")
	write(outside)
	if err := os.Symlink(outside, filepath.Join(repo, "img", "link.png")); err != nil {
		t.Fatal(err)
	}

	ws, err := config.ResolveWorkspace(repo, home)
	if err != nil {
		t.Fatal(err)
	}
	resolve := workspaceLinkResolver(ws)
	if resolve == nil {
		t.Fatal("no resolver")
	}
	if got, ok := resolve("img/d.png"); !ok || got != filepath.Join(ws.WorktreeRoot, "img", "d.png") {
		t.Errorf("workspace file = (%q, %v)", got, ok)
	}
	for _, ref := range []string{"../secret.png", outside, ".git/config", "img/link.png", "img/missing.png", "img"} {
		if got, ok := resolve(ref); ok {
			t.Errorf("%q resolved to %q; must stay inside the worktree and name a regular file", ref, got)
		}
	}
}
