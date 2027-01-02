//go:build integration

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/team"
)

// An agent links the installed packages of the checkout to run the tests. The rule deps/ does
// not mean a link, so the link was part of the work, and nothing of that fitted the checkout.
func TestALinkInPlaceOfAnIgnoredDirectoryIsNoWork(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// The tests need the installed packages, which git ignores, so that no worktree has them: every
// check of a lead failed, and its members installed them anew or gave up. And who works at an older
// commit, without what the user has changed since, has to know of it.
func TestAnAgentHearsWhatItsWorktreeDoesNotHave(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	start := strings.TrimSpace(r.git(r.repo, "rev-parse", "HEAD"))
	if got := r.app.notInWorktree(t.Context(), start); got != "" {
		t.Errorf("where it has all: %q", got)
	}
	r.notices()
	if err := r.app.Authorizer.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	h := &teamHost{app: r.app, run: team.Run{ID: "res5"}, dir: t.TempDir(), wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
	if _, err := h.openTree(t.Context()); err != nil {
		t.Fatal(err)
	}
	put(t, r.repo, ".gitignore", "*.log\ndeps/\n.pkg_cache/\n", 0o644)
	r.git(r.repo, "commit", "-am", "ignore the packages")
	for _, file := range []string{"web/app/deps/one.js", "deps/one.js", ".pkg_cache/x", "a.log", "ui/b.txt"} {
		put(t, r.repo, file, "1\n", 0o644)
	}
	want := "[This session works in " + r.app.Workspace.WorktreeRoot + ". That has what this worktree does not: 1 of the commits on its branch; " +
		"what is not committed there, in ui/b.txt; the directories that git ignores: deps, web/app/deps. To run"
	if out, err := h.Result(t.Context(), "ls deps/one.js"); err != nil || !strings.Contains(out, want) {
		t.Errorf("a check that fails for want of them: %q, %v", out, err)
	}
	if out, err := h.Result(t.Context(), "true"); err != nil || out != "exit code 0\n" {
		t.Errorf("one that does not: %q, %v", out, err)
	}
}

// With diff.context at 0 a patch has no lines around a change, and git apply takes one in the
// middle of a file for none that fits.
func TestChangesFitWhateverContextTheUserWantsToSee(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	r.notices()
	r.git(r.repo, "config", "diff.context", "0")
	if err := r.app.Authorizer.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	edit := func(dir, was, now string) {
		t.Helper()
		put(t, dir, "api/a.txt", strings.Replace(r.read(dir, "api/a.txt"), was, now, 1), 0o644)
	}
	name, dir := r.task()
	edit(dir, "three", "THREE")
	if out := r.run("apply " + name); !strings.Contains(out, "applied 1 file") {
		t.Errorf("of a task: %q", out)
	}
	h := &teamHost{app: r.app, run: team.Run{ID: "res7"}, dir: t.TempDir(), wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
	tree, err := h.openTree(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ann, err := tree.Place(t.Context(), "ann")
	if err != nil {
		t.Fatal(err)
	}
	r.git(r.repo, "checkout", "--", ".")
	edit(ann, "five", "FIVE")
	if _, err := tree.Submit(t.Context(), "ann", anything); err != nil {
		t.Fatal(err)
	}
	if out, err := h.Deliver(t.Context()); err != nil {
		t.Errorf("of a team: %q, %v", out, err)
	}
	if got := r.read(r.repo, "api/a.txt"); got != "one\ntwo\nthree\nfour\nFIVE\nsix\nseven\n" {
		t.Errorf("the checkout has %q", got)
	}
}
