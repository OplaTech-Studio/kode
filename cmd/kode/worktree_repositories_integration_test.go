//go:build integration

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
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

// Git refuses files outside of a sparse checkout unless it is told otherwise. A member could
// then hand in nothing at all, and what a task had done could not even be looked at.
func TestNewFilesOutsideOfASparseCheckout(t *testing.T) {
	r := newTreeRig(t)
	put(t, r.repo, "ui/c.txt", "c\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "one more")
	r.git(r.repo, "sparse-checkout", "set", "--cone", "api")
	work := func(dir string) {
		t.Helper()
		if got := r.read(dir, "ui/b.txt"); got != "(none)" {
			t.Fatalf("the checkout is not sparse: %q", got)
		}
		put(t, dir, "api/a.txt", "one\n", 0o644)
		put(t, dir, "ui/new.txt", "outside\n", 0o644)
	}
	var err error
	if r.tree, err = r.app.openTeamTree(t.Context(), "run2", filepath.Join(t.TempDir(), "tree.json")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ann", "bo"} {
		if r.dirs[name], err = r.tree.Place(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	work(r.dirs["ann"])
	r.submit("ann", anything, "api/a.txt", "ui/new.txt")
	put(t, r.dirs["ann"], "ui/b.txt", "made anew\n", 0o644)
	r.submit("ann", anything, "ui/b.txt")
	if _, err := r.tree.Update(t.Context(), "bo"); err != nil {
		t.Fatal(err)
	}
	if got := r.read(r.dirs["bo"], "ui/new.txt") + r.read(r.dirs["bo"], "ui/b.txt"); got != "outside\nmade anew\n" {
		t.Errorf("bo has %q", got)
	}

	name, dir := r.task()
	work(dir)
	if out := r.run("apply " + name); !strings.Contains(out, "applied 2 files") {
		t.Errorf("of a task: %q", out)
	}
	if got := r.read(r.repo, "ui/new.txt"); got != "outside\n" {
		t.Errorf("the checkout has %q", got)
	}
}

// With core.safecrlf git refuses a file whose line ends it would change, such as one that kode
// has merged, or that a tool has written. The member could not hand in any more.
func TestLineEndsKeepNobodyFromHandingIn(t *testing.T) {
	r := newTreeRig(t)
	r.git(r.repo, "config", "core.autocrlf", "true")
	r.git(r.repo, "config", "core.safecrlf", "true")
	var err error
	if r.tree, err = r.app.openTeamTree(t.Context(), "run2", filepath.Join(t.TempDir(), "tree.json")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ann", "bo"} {
		if r.dirs[name], err = r.tree.Place(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	lines := "one\r\ntwo\r\nthree\r\nfour\r\nfive\r\nsix\r\nseven\r\n"
	put(t, r.dirs["ann"], "api/a.txt", strings.Replace(lines, "one", "ONE", 1), 0o644)
	r.submit("ann", anything, "api/a.txt")
	put(t, r.dirs["bo"], "api/a.txt", strings.Replace(lines, "seven", "SEVEN", 1), 0o644)
	put(t, r.dirs["bo"], "api/new.txt", "new\n", 0o644)
	r.submit("bo", agent.OwnedOnly([]string{"api/"}), "api/a.txt", "api/new.txt")
	if got := strings.ReplaceAll(r.read(r.tree.ResultDir(), "api/a.txt"), "\r", ""); got != "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n" {
		t.Errorf("the result has %q", got)
	}
}
