//go:build integration

package main

import (
	"context"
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
