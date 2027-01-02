//go:build integration

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/team"
)

func (r *treeRig) remove(agent, name string) {
	r.t.Helper()
	if err := os.Remove(filepath.Join(r.dirs[agent], name)); err != nil {
		r.t.Fatal(err)
	}
}

// refused hands in and wants the agent to be told what is in part.
func (r *treeRig) refused(agent, part string) {
	r.t.Helper()
	if files, err := r.tree.Submit(r.t.Context(), agent, anything); err == nil || !strings.Contains(err.Error(), part) {
		r.t.Fatalf("%s handed in %q, %v; want an error with %q", agent, files, err, part)
	}
}

func (r *treeRig) result(name string) string { return r.read(r.tree.record.Result.Dir, name) }

func TestAnAgentThatIsStoppedHandsInAllOrNothing(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	r.remove("a", "old.txt")
	put(t, r.dirs["a"], "new.txt", "moved from old\n", 0o644)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() { // the user stops it once the first change is in the result
		for ctx.Err() == nil {
			if _, err := os.Lstat(filepath.Join(r.tree.record.Result.Dir, "old.txt")); err != nil {
				stop()
			}
			time.Sleep(50 * time.Microsecond)
		}
	}()
	files, err := r.tree.Submit(ctx, "a", anything)
	if ctx.Err() == nil {
		t.Fatal("it was not stopped in time")
	}
	if got := r.result("old.txt") + r.result("new.txt"); err != nil || len(files) != 2 || got != "(none)moved from old\n" {
		t.Errorf("handed in %q, %v; the result has %q", files, err, got)
	}
	if err := r.tree.Drop(t.Context(), "a"); err != nil {
		t.Errorf("all of it is handed in: %v", err)
	}
}

func TestOneRemovesWhatAnotherChanges(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b", "c")
	put(t, r.dirs["a"], "api/a.txt", "fixed\n", 0o644)
	r.remove("a", "old.txt")
	r.submit("a", anything, "api/a.txt", "old.txt")

	// b removed the file that a fixed. Handing in again must not undo the fix.
	r.remove("b", "api/a.txt")
	r.remove("b", "old.txt") // as a did
	r.refused("b", "api/a.txt, which you removed, was changed by others: it is back in your worktree")
	put(t, r.dirs["b"], "ui/b.txt", "more\n", 0o644)
	r.submit("b", anything, "ui/b.txt")
	if got := r.result("api/a.txt"); got != "fixed\n" {
		t.Errorf("the fix of a became %q", got)
	}
	r.remove("b", "api/a.txt") // it means it
	r.submit("b", anything, "api/a.txt")

	put(t, r.dirs["c"], "old.txt", "still needed\n", 0o644)
	r.refused("c", "old.txt, which you changed, was removed by others: your worktree still has it")
	r.submit("c", anything, "old.txt")
	if got := r.result("old.txt"); got != "still needed\n" {
		t.Errorf("the result has %q", got)
	}
}

func TestFilesWithoutLinesAreNotMerged(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b")
	put(t, r.repo, "later", "x\n", 0o644)
	put(t, r.dirs["a"], "logo.bin", "\x00A", 0o644)
	put(t, r.dirs["b"], "logo.bin", "\x00B", 0o644)
	for agent, target := range map[string]string{"a": "api", "b": "ui/b.txt"} {
		if err := os.Symlink(target, filepath.Join(r.dirs[agent], "link")); err != nil {
			t.Fatal(err)
		}
	}
	r.submit("a", anything, "link", "logo.bin")
	_, err := r.tree.Submit(t.Context(), "b", anything)
	if err == nil {
		t.Fatal("b was not asked")
	}
	_, after, _ := strings.Cut(err.Error(), "logo.bin was changed by others too and cannot be merged by lines: your worktree now has theirs, and git cat-file -p ")
	blob, _, ok := strings.Cut(after, " prints yours")
	if !ok || r.git(r.dirs["b"], "cat-file", "-p", blob) != "\x00B" {
		t.Errorf("b is told %q", err)
	}
	if got := r.read(r.dirs["b"], "logo.bin") + r.read(r.dirs["b"], "ui/b.txt"); got != "\x00Ab\n" {
		t.Errorf("b has %q", got)
	}
	if link, err := os.Readlink(filepath.Join(r.dirs["b"], "link")); link != "api" {
		t.Errorf("the link goes to %q, %v", link, err)
	}
	r.submit("b", anything) // it leaves theirs
	put(t, r.dirs["b"], "logo.bin", "\x00AB", 0o644)
	r.submit("b", anything, "logo.bin")
}

func TestWorkThatGitDoesNotSeeIsKept(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b", "c")
	put(t, r.dirs["a"], "api/report.log", "hours of work\n", 0o644)
	put(t, r.dirs["a"], "api/new.txt", "x\n", 0o644)
	put(t, r.dirs["b"], "left over.log", "by a command\n", 0o644)
	if err := r.tree.Note("a", []string{"api/report.log", "api/new.txt"}); err != nil {
		t.Fatal(err)
	}
	r.submit("a", anything, "api/new.txt")
	r.tree.Suspend() // the next process knows it too
	r.app.taskWorktrees.Clear()
	r.open("a", "b", "c")
	if err := r.tree.Drop(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "git ignores files that a wrote, so they are not in the result: api/report.log; its worktree is kept at") {
		t.Errorf("dropped a: %v", err)
	}
	if got := r.read(r.dirs["a"], "api/report.log"); got != "hours of work\n" {
		t.Errorf("the report is %q", got)
	}
	if err := r.tree.Drop(t.Context(), "b"); err != nil {
		t.Errorf("what a command left behind is no work: %v", err)
	}

	sub := filepath.Join(r.dirs["c"], "sub")
	put(t, sub, "x.txt", "nested\n", 0o644)
	r.git(sub, "init")
	r.git(sub, "add", "-A")
	r.git(sub, "commit", "-m", "nested")
	r.refused("c", "sub is a git repository of its own")
	if _, err := r.tree.Submit(t.Context(), "c", nil); err == nil || !strings.Contains(err.Error(), "sub is a git repository of its own") {
		t.Errorf("taken back: %v", err)
	}
	if err := r.tree.Drop(t.Context(), "c"); err == nil || r.read(sub, "x.txt") != "nested\n" {
		t.Errorf("dropped c: %v", err)
	}
}

func TestAWorktreeNeedsACommit(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	empty := t.TempDir()
	r.git(empty, "init")
	h := &teamHost{app: r.app}
	owner := team.MemberSpec{Worktree: true, Owns: []string{"api"}}
	if err := h.Check(t.Context(), owner); err != nil {
		t.Errorf("in a repository with a commit: %v", err)
	}
	r.app.Workspace.WorktreeRoot = empty
	if err := h.Check(t.Context(), owner); err == nil || !strings.Contains(err.Error(), "no git history, so nobody can have a worktree") {
		t.Errorf("without a commit, and nobody to ask for one: %v", err)
	}
	if err := h.Check(t.Context(), team.MemberSpec{}); err != nil {
		t.Errorf("one that only reads: %v", err)
	}
}

// One makes a directory where another has a file. Git takes away what is in the way, and
// the work of hours was gone without a word.
func TestWhatIsInTheWayOfOthersIsNotLost(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, theirs, mine string }{
		{"a directory where others changed a file", "old.txt", "old.txt/part.txt"},
		{"a file where others made a directory", "conf/x.txt", "conf"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newTreeRig(t, "ann", "bo")
			put(t, r.dirs["ann"], c.theirs, "by ann\n", 0o644)
			r.submit("ann", anything, c.theirs)
			if c.theirs == "old.txt" {
				if err := os.Remove(filepath.Join(r.dirs["bo"], "old.txt")); err != nil {
					t.Fatal(err)
				}
			}
			put(t, r.dirs["bo"], c.mine, "work of hours\n", 0o644)
			_, err := r.tree.Submit(t.Context(), "bo", anything)
			if _, conflict := errors.AsType[mergeConflict](err); !conflict {
				t.Fatalf("bo does not hear of it: %v", err)
			}
			_, after, _ := strings.Cut(err.Error(), "git cat-file -p ")
			blob, _, _ := strings.Cut(after, " ")
			if got := r.git(r.dirs["bo"], "cat-file", "-p", blob); got != "work of hours\n" {
				t.Errorf("the named object has %q; bo was told: %v", got, err)
			}
			if got := r.read(r.dirs["bo"], c.theirs); got != "by ann\n" {
				t.Errorf("the worktree of bo has %q from ann", got)
			}
		})
	}
}

// A script that one makes executable and another edits has to stay executable.
func TestAModeSurvivesTheEditOfAnother(t *testing.T) {
	t.Parallel()
	for _, mode := range []os.FileMode{0o755, 0o644} {
		r := newTreeRig(t)
		put(t, r.repo, "api/a.txt", "one\ntwo\nthree\n", 0o755^0o644^mode)
		r.git(r.repo, "add", "-A")
		r.git(r.repo, "commit", "-m", "the other mode")
		var err error
		if r.tree, err = r.app.openTeamTree(t.Context(), "run2", filepath.Join(t.TempDir(), "tree.json")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"ann", "bo"} {
			if r.dirs[name], err = r.tree.Place(t.Context(), name); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(filepath.Join(r.dirs["ann"], "api/a.txt"), mode); err != nil {
			t.Fatal(err)
		}
		r.submit("ann", anything, "api/a.txt")
		put(t, r.dirs["bo"], "api/a.txt", "one\nTWO\nthree\n", 0o755^0o644^mode)
		r.submit("bo", anything, "api/a.txt")
		info, err := os.Stat(filepath.Join(r.tree.ResultDir(), "api/a.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.read(r.tree.ResultDir(), "api/a.txt"); got != "one\nTWO\nthree\n" || info.Mode().Perm()&0o111 != mode&0o111 {
			t.Errorf("the result has %q with mode %v, want that of ann, %v", got, info.Mode(), mode)
		}
	}
}

// One moves a file while another edits it at its old place. Who is only told that it was
// removed brings the old one back beside the new one, or gives its edit up.
func TestWhoEditsAFileThatMovedHearsWhereItIs(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "ann", "bo")
	if err := os.Rename(filepath.Join(r.dirs["ann"], "api/a.txt"), filepath.Join(r.dirs["ann"], "api/orders.txt")); err != nil {
		t.Fatal(err)
	}
	r.remove("ann", "old.txt")
	r.submit("ann", anything, "api/a.txt", "api/orders.txt", "old.txt")
	put(t, r.dirs["bo"], "api/a.txt", "one\nTWO\n", 0o644)
	put(t, r.dirs["bo"], "old.txt", "newer\n", 0o644)
	_, err := r.tree.Update(t.Context(), "bo")
	if err == nil || !strings.Contains(err.Error(), "it is api/orders.txt now, so bring your change there; old.txt, which you changed, was removed by others: your worktree still has it, remove it unless it is needed after all. Settle this") {
		t.Errorf("bo hears %v", err)
	}
}
