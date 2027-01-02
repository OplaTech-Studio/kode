//go:build integration

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An agent links the installed packages of the checkout to run the tests. The rule deps/ does
// not mean a link, so the link was part of the work, and nothing of that fitted the checkout.
func TestALinkInPlaceOfAnIgnoredDirectoryIsNoWork(t *testing.T) {
	r := newTreeRig(t)
	put(t, r.repo, ".gitignore", "deps/\n", 0o644)
	r.git(r.repo, "commit", "-am", "ignore the packages")
	put(t, r.repo, "deps/one/index.js", "1\n", 0o644)
	link := func(dir string) {
		t.Helper()
		put(t, dir, "tệp mới.txt", "new\n", 0o644)
		if err := os.Symlink(filepath.Join(r.repo, "deps"), filepath.Join(dir, "deps")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("README.md", filepath.Join(dir, "a link of the work")); err != nil {
			t.Fatal(err)
		}
	}

	name, dir := r.task()
	link(dir)
	if out := r.run("apply " + name); !strings.Contains(out, "applied 2 files") {
		t.Errorf("of a task: %q", out)
	}
	if got := r.read(r.repo, "deps/one/index.js") + r.read(r.repo, "tệp mới.txt"); got != "1\nnew\n" {
		t.Errorf("the checkout has %q", got)
	}
	r.git(r.repo, "clean", "-fdq")

	wt, err := r.app.sessionWorktree(t.Context(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	link(wt.dir)
	session := openChangesRig(t, r.app.Workspace.HomeDir, wt.dir, r.git)
	if names, _, err := session.app.openNamesIn(t.Context(), wt); err != nil || slices.Contains(names, "deps") || len(names) != 2 {
		t.Errorf("a session has changed %q, %v", names, err)
	}

	if r.tree, err = r.app.openTeamTree(t.Context(), "run2", filepath.Join(t.TempDir(), "tree.json")); err != nil {
		t.Fatal(err)
	}
	if r.dirs["ann"], err = r.tree.Place(t.Context(), "ann"); err != nil {
		t.Fatal(err)
	}
	link(r.dirs["ann"])
	r.submit("ann", anything, "a link of the work", "tệp mới.txt")
	if err := r.tree.Drop(t.Context(), "ann"); err != nil {
		t.Errorf("the link keeps the worktree: %v", err)
	}
}
