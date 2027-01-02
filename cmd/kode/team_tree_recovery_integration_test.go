//go:build integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
)

// rewrite replaces the record of the team with what edit makes of it, as a
// user who edited it or copied the project would leave it.
func (r *treeRig) rewrite(edit func(*treeRecord)) {
	r.t.Helper()
	rec := r.tree.record
	if edit != nil {
		edit(&rec)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(r.file, raw, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// reopened opens the team once more from the record as edit leaves it, as the
// next process does.
func (r *treeRig) reopened(edit func(*treeRecord)) (*teamTree, error) {
	r.t.Helper()
	r.tree.Suspend()
	r.app.taskWorktrees.Clear()
	r.rewrite(edit)
	return r.app.openTeamTree(r.t.Context(), "run1", r.file)
}

// TestARecordThatCannotBeUsedIsRefused holds a record that names what is not
// there, or no JSON, against the refusal of the next process.
func TestARecordThatCannotBeUsedIsRefused(t *testing.T) {
	t.Parallel()
	zero := strings.Repeat("0", 40)
	inTemp := func(r *treeRig, name string) string {
		dir := filepath.Join(r.t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			r.t.Fatal(err)
		}
		return dir
	}
	cases := []struct {
		name  string
		spoil func(r *treeRig)
		want  string
		after func(r *treeRig, result string)
	}{
		{"the record is no JSON", func(r *treeRig) {
			if err := os.WriteFile(r.file, []byte("{"), 0o600); err != nil {
				r.t.Fatal(err)
			}
		}, "the record of the team's worktrees in", nil},
		{"the result path is gone", func(r *treeRig) {
			r.rewrite(func(rec *treeRecord) { rec.Result.Dir = filepath.Join(r.t.TempDir(), "gone", "run1-result") })
		}, "the worktree with the team's result", nil},
		{"the result path leaves the worktrees", func(r *treeRig) {
			r.rewrite(func(rec *treeRecord) { rec.Result.Dir = ".." })
		}, "the worktree with the team's result", nil},
		{"the result is a plain directory", func(r *treeRig) {
			dir := r.tree.record.Result.Dir
			if err := os.RemoveAll(dir); err != nil {
				r.t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				r.t.Fatal(err)
			}
		}, "the worktree with the team's result", nil},
		{"the result is named through a link", func(r *treeRig) {
			link := filepath.Join(inTemp(r, "links"), "result")
			if err := os.Symlink(r.tree.record.Result.Dir, link); err != nil {
				r.t.Fatal(err)
			}
			r.rewrite(func(rec *treeRecord) { rec.Result.Dir = link })
		}, "the worktree with the team's result", nil},
		{"git no longer has the state of the result", func(r *treeRig) {
			r.rewrite(func(rec *treeRecord) { rec.Result.Tree = zero })
		}, "the worktree with the team's result", func(r *treeRig, result string) {
			unlock, err := config.TryLockDir(result)
			if err != nil {
				r.t.Errorf("the result worktree stayed locked: %v", err)
				return
			}
			unlock()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newTreeRig(t)
			r.tree.Suspend()
			r.app.taskWorktrees.Clear()
			result := r.tree.record.Result.Dir
			r.rewrite(nil)
			tc.spoil(r)
			tree, err := r.app.openTeamTree(t.Context(), "run1", r.file)
			if tree != nil || err == nil {
				t.Fatalf("opened %v, %v", tree, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if tc.after != nil {
				tc.after(r, result)
			}
		})
	}
}

// orphanedResult removes the record and leaves the worktree of the result, as a
// kode that ended after git made it and before it wrote the record.
func (r *treeRig) orphanedResult() string {
	r.t.Helper()
	dir := r.tree.record.Result.Dir
	r.tree.Suspend()
	r.app.taskWorktrees.Clear()
	if err := os.Remove(r.file); err != nil {
		r.t.Fatal(err)
	}
	return dir
}

func TestTheResultWorktreeOfATeam(t *testing.T) {
	t.Parallel()
	t.Run("one left by a kode that ended is used again", func(t *testing.T) {
		r := newTreeRig(t)
		left := r.orphanedResult()
		tree, err := r.app.openTeamTree(t.Context(), "run1", r.file)
		if err != nil {
			t.Fatal(err)
		}
		head := strings.TrimSpace(r.git(r.repo, "rev-parse", "HEAD"))
		if got := tree.record.Result; got.Dir != left || got.Branch != "worktree-run1-result" || got.StartHead != head {
			t.Errorf("the team began in %+v, want %s on worktree-run1-result at %s", got, left, head)
		}
		list := r.git(r.repo, "worktree", "list")
		if lines := strings.Split(strings.TrimSpace(list), "\n"); len(lines) != 2 || !strings.Contains(lines[1], "worktree-run1-result") {
			t.Errorf("worktrees:\n%s", list)
		}
	})
	t.Run("one with work in it is that of a team that is over", func(t *testing.T) {
		r := newTreeRig(t)
		left := r.orphanedResult()
		put(t, left, "api/a.txt", "work nobody handed in\n", 0o644)
		if tree, err := r.app.openTeamTree(t.Context(), "run1", r.file); err == nil || !strings.Contains(err.Error(), "has the result of a team already") {
			t.Fatalf("opened %v, %v", tree, err)
		}
		if unlock, err := config.TryLockDir(left); err != nil {
			t.Errorf("the worktree is still in use after the team did not begin: %v", err)
		} else {
			unlock()
		}
		if got := r.read(left, "api/a.txt"); got != "work nobody handed in\n" {
			t.Errorf("the worktree holds %q", got)
		}
		if _, err := os.Lstat(r.file); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a record was written for a team that cannot begin: %v", err)
		}
		// The user takes the work back and tries again in the same session.
		r.git(left, "restore", "--", "api/a.txt")
		if _, err := r.app.openTeamTree(t.Context(), "run1", r.file); err != nil {
			t.Errorf("the next try in this session: %v", err)
		}
	})
	t.Run("one another kode is at work in waits", func(t *testing.T) {
		r := newTreeRig(t)
		left := r.orphanedResult()
		unlock, err := config.TryLockDir(left)
		if err != nil {
			t.Fatal(err)
		}
		if tree, err := r.app.openTeamTree(t.Context(), "run1", r.file); !errors.Is(err, config.ErrLocked) {
			t.Fatalf("opened %v, %v; want another kode in it", tree, err)
		}
		unlock()
		tree, err := r.app.openTeamTree(t.Context(), "run1", r.file)
		if err != nil || tree.record.Result.Dir != left {
			t.Fatalf("opened %v, %v; want it at %s", tree, err, left)
		}
	})
}

// A run that could not be written down, as its database was locked, is taken up again by the same
// kode, which holds its worktrees from the first time.
func TestIntegrationARunIsTakenUpAgainByItsOwnKode(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	tw := newTeamworkUI(t.Context(), r.app, nil)
	tw.run = &teamworkRun{id: "run9", mode: agent.NewOwnMode(agent.ModeAuto), changed: make(chan struct{}, 1)}
	for try := range 3 {
		if _, _, err := tw.open(t.Context(), "run9"); err != nil {
			t.Fatalf("try %d: %v", try+1, err)
		}
	}
	tw.run.tree.Suspend()
}

func TestAResultWorktreeThatCannotBeMade(t *testing.T) {
	t.Parallel()
	t.Run("a repository git cannot make one from", func(t *testing.T) {
		r := newTreeRig(t)
		r.git(r.repo, "symbolic-ref", "HEAD", "refs/heads/missing")
		file := filepath.Join(t.TempDir(), treeRecordName)
		if tree, err := r.app.openTeamTree(t.Context(), "run2", file); err == nil || tree != nil {
			t.Fatalf("opened %v, %v", tree, err)
		}
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a record was written without a worktree: %v", err)
		}
	})
	t.Run("a record that cannot be saved", func(t *testing.T) {
		r := newTreeRig(t)
		gone := filepath.Join(t.TempDir(), "gone")
		file := filepath.Join(gone, treeRecordName)
		if tree, err := r.app.openTeamTree(t.Context(), "run2", file); err == nil || !strings.Contains(err.Error(), "gone") {
			t.Fatalf("opened %v, %v; want the file that cannot be written", tree, err)
		}
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a record is there: %v", err)
		}
	})
}

// TestAProjectWhoseTeamsCannotBeReadKeepsWorktrees holds the sweep: what it
// cannot tell from the worktrees of a team, it does not remove.
func TestAProjectWhoseTeamsCannotBeReadKeepsWorktrees(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	_, task := r.task()
	long := time.Now().Add(-2 * worktreeSweepAge)
	if err := os.Chtimes(task, long, long); err != nil {
		t.Fatal(err)
	}
	teams := filepath.Join(r.app.Workspace.ProjectStateDir, "teams")
	if err := os.MkdirAll(filepath.Dir(teams), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(teams, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.app.sweepWorktrees(t.Context(), r.app.Workspace.WorktreesDir)
	if _, err := os.Lstat(task); err != nil {
		t.Errorf("a sweep that cannot read the teams removed the worktree of an old task: %v", err)
	}
	if err := os.Remove(teams); err != nil {
		t.Fatal(err)
	}
	r.app.sweepWorktrees(t.Context(), r.app.Workspace.WorktreesDir)
	if _, err := os.Lstat(task); err == nil {
		t.Error("the old worktree stayed when nothing protected it")
	}
}

// TestAPlaceNamedThroughALinkIsNotGuessed holds the worktree of a member that a
// record names by a path other than the one git gave it.
func TestAPlaceNamedThroughALinkIsNotGuessed(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	link := filepath.Join(t.TempDir(), "link-a")
	if err := os.Symlink(r.dirs["a"], link); err != nil {
		t.Fatal(err)
	}
	tree, err := r.reopened(func(rec *treeRecord) {
		p := rec.Places["a"]
		p.Dir = link
		rec.Places["a"] = p
	})
	if err != nil {
		t.Fatal(err)
	}
	r.tree = tree
	if _, err := tree.Fresh(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "no worktree of the team at") {
		t.Errorf("fresh place: %v", err)
	}
	if err := tree.Drop(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "no worktree of the team at") {
		t.Errorf("dropped place: %v", err)
	}
	if got := r.read(r.dirs["a"], "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("the worktree holds %q", got)
	}
}

func TestAMemberWithoutAWorktreeIsTold(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	ctx := t.Context()
	calls := []struct {
		name string
		run  func() error
	}{
		{"update", func() error { _, err := r.tree.Update(ctx, "ghost"); return err }},
		{"submit", func() error { _, err := r.tree.Submit(ctx, "ghost", anything); return err }},
		{"put back", func() error { return r.tree.PutBack(ctx, "ghost", func(string) bool { return true }) }},
		{"unsubmitted", func() error { _, err := r.tree.Unsubmitted(ctx, "ghost"); return err }},
		{"ignored", func() error { _, err := r.tree.Ignored(ctx, "ghost"); return err }},
		{"ignored below", func() error { _, err := r.tree.IgnoredBelow(ctx, "ghost", []string{"api"}); return err }},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			if err := c.run(); err == nil || !strings.Contains(err.Error(), "no worktree of the team at") {
				t.Errorf("err = %v", err)
			}
		})
	}
	if err := r.tree.Drop(ctx, "ghost"); err != nil || r.tree.Dir("ghost") != "" {
		t.Errorf("dropping a member that never had one: %v", err)
	}
}

func TestAPlaceWhoseStateIsNotInGitIsMadeAnew(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	put(t, r.dirs["a"], "api/a.txt", "not handed in\n", 0o644)
	out := r.notices()
	r.tree.Suspend()
	r.app.taskWorktrees.Clear()
	r.rewrite(func(rec *treeRecord) {
		p := rec.Places["a"]
		p.Tree = strings.Repeat("0", 40)
		rec.Places["a"] = p
	})
	r.open()
	dir, err := r.tree.Place(t.Context(), "a")
	if err != nil || dir != r.dirs["a"] {
		t.Fatalf("placed at %q, %v; want %q", dir, err, r.dirs["a"])
	}
	if said := out.String(); !strings.Contains(said, "what a had not handed in is lost") {
		t.Errorf("the user is told %q", said)
	}
	if got := r.read(dir, "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("the new worktree holds %q", got)
	}
	if files, err := r.tree.Unsubmitted(t.Context(), "a"); err != nil || len(files) > 0 {
		t.Errorf("unsubmitted %q, %v", files, err)
	}
	put(t, dir, "api/a.txt", "again\n", 0o644)
	r.submit("a", below("api"), "api/a.txt")
}

func TestARecordThatNamesTheUsersBranchIsRefused(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	dir := r.dirs["a"]
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	tree, err := r.reopened(func(rec *treeRecord) {
		p := rec.Places["a"]
		p.Branch = "main"
		rec.Places["a"] = p
	})
	if err != nil {
		t.Fatal(err)
	}
	r.tree = tree
	if _, err := tree.Place(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "delete branch 'main'") {
		t.Errorf("placing it again: %v", err)
	}
	if err := tree.Drop(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "delete branch 'main'") {
		t.Errorf("dropping it: %v", err)
	}
	if got := strings.TrimSpace(r.git(r.repo, "branch", "--list", "main")); got == "" {
		t.Error("the branch of the user was deleted")
	}
	if tree.Dir("a") == "" {
		t.Error("the place was forgotten although its worktree could not be cleared")
	}
}

func TestAPlaceThatIsGoneAlreadyIsForgotten(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	if err := os.RemoveAll(r.dirs["a"]); err != nil {
		t.Fatal(err)
	}
	r.git(r.repo, "worktree", "prune")
	r.git(r.repo, "branch", "-D", "worktree-run1-a")
	r.nextProcess()
	if err := r.tree.Drop(t.Context(), "a"); err != nil || r.tree.Dir("a") != "" {
		t.Errorf("dropped: %v, and %q is left in the record", err, r.tree.Dir("a"))
	}
	if got := strings.TrimSpace(r.git(r.repo, "branch", "--list", "worktree-run1-a")); got != "" {
		t.Errorf("the branch is still there: %q", got)
	}
}

// TestATeamEndsWithoutTheDirectoryOfItsWorktrees: a user who cleared the
// directory with all worktrees can still end the team.
func TestATeamEndsWithoutTheDirectoryOfItsWorktrees(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b")
	if err := os.RemoveAll(filepath.Dir(r.dirs["a"])); err != nil {
		t.Fatal(err)
	}
	if err := r.tree.DropAll(t.Context()); err != nil || r.tree.Dir("a")+r.tree.Dir("b") != "" {
		t.Errorf("dropped: %v, and %q is left in the record", err, r.tree.Dir("a")+r.tree.Dir("b"))
	}
	if got := strings.TrimSpace(r.git(r.repo, "branch", "--list", "worktree-run1-a", "worktree-run1-b")); got != "" {
		t.Errorf("their branches are still there: %q", got)
	}
}

func TestADropThatIsStoppedHalfWayLeavesThePlace(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	if err := os.RemoveAll(r.dirs["a"]); err != nil {
		t.Fatal(err)
	}
	r.nextProcess()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if err := r.tree.Drop(ctx, "a"); err == nil || !errors.Is(err, context.Canceled) {
		t.Errorf("drop with a cancelled context: %v", err)
	}
	if r.tree.Dir("a") == "" {
		t.Error("the place was forgotten")
	}
	if got := strings.TrimSpace(r.git(r.repo, "branch", "--list", "worktree-run1-a")); got == "" {
		t.Error("its branch was deleted although the drop was stopped")
	}
	if err := r.tree.Drop(t.Context(), "a"); err != nil || r.tree.Dir("a") != "" {
		t.Errorf("dropping it again: %v, and %q is left", err, r.tree.Dir("a"))
	}
}

func TestATeamWhoseStateDirectoryIsGone(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b")
	put(t, r.dirs["a"], "api/a.txt", "by a\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	if err := os.RemoveAll(filepath.Dir(r.file)); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	steps := []struct {
		name string
		run  func() error
	}{
		{"unsubmitted", func() error { _, err := r.tree.Unsubmitted(ctx, "a"); return err }},
		{"update", func() error { _, err := r.tree.Update(ctx, "b"); return err }},
		{"submit", func() error { _, err := r.tree.Submit(ctx, "a", anything); return err }},
		{"put back", func() error { return r.tree.PutBack(ctx, "a", func(string) bool { return true }) }},
		{"fresh", func() error { _, err := r.tree.Fresh(ctx, "a"); return err }},
		{"drop", func() error { return r.tree.Drop(ctx, "a") }},
	}
	for _, s := range steps {
		if err := s.run(); err == nil || !strings.Contains(err.Error(), "git read-tree exited") {
			t.Errorf("%s: err = %v, want git to refuse the index it cannot write", s.name, err)
		}
	}
	if got := r.read(r.dirs["b"], "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("the worktree of b was changed by operations that failed: %q", got)
	}
	if got := r.read(r.dirs["a"], "api/a.txt"); got != "by a\n" {
		t.Errorf("the worktree of a holds %q after what it handed in", got)
	}
}

func TestACheckOnTheResult(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if _, _, err := r.tree.check(ctx, treeCheck{command: "true"}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled check: %v", err)
	}
	if r.tree.Dir(checksPlace) != "" {
		t.Error("a place was recorded for a check that was cancelled")
	}
	for i := range maxHidden + 1 {
		name := filepath.Join(r.repo, fmt.Sprintf("f%d.many", i))
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := r.tree.check(t.Context(), treeCheck{command: "true", forbidden: []string{"*.many"}})
	if err == nil || !strings.Contains(err.Error(), "stand for too many places") {
		t.Errorf("a forbidden pattern that stands for too many files: %v", err)
	}
}

func TestAWorkerThatHandsInNothingIsToldWhatGitIgnores(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "worker")
	files := &teamworkFiles{app: r.app, tree: r.tree}
	place := teamwork.Place{Name: "worker"}
	access := teamwork.Access{Owned: []string{"api"}}
	if below, err := r.tree.IgnoredBelow(t.Context(), "worker", nil); below != "" || err != nil {
		t.Errorf("no paths, no ignored files: %q, %v", below, err)
	}
	put(t, r.dirs["worker"], "api/debug.log", "hours of work\n", 0o644)
	got, refused, err := files.Submit(t.Context(), place, access)
	if err != nil || len(got) > 0 || !strings.Contains(refused, "you hand in nothing, and git ignores what is in your paths: api/debug.log") {
		t.Fatalf("first answer: %q, %q, %v", got, refused, err)
	}
	if got, refused, err = files.Submit(t.Context(), place, access); err != nil || len(got) > 0 || refused != "" {
		t.Errorf("the same answer again: %q, %q, %v", got, refused, err)
	}
	put(t, r.dirs["worker"], "api/a.txt", "work\n", 0o644)
	if got, refused, err = files.Submit(t.Context(), place, access); err != nil || refused != "" || !slices.Equal(got, []string{"api/a.txt"}) {
		t.Errorf("a file git sees: %q, %q, %v", got, refused, err)
	}
}

func TestAPlaceAndAnUpdateThatCannotBeRecorded(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b")
	put(t, r.dirs["a"], "api/a.txt", "by a\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	if err := os.Remove(r.file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(r.file, 0o700); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Base(r.file)
	if _, err := r.tree.Update(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), blocked) {
		t.Errorf("update: %v", err)
	}
	if got := r.read(r.dirs["b"], "api/a.txt"); got != "by a\n" {
		t.Errorf("the update wrote %q to b before it could not be recorded", got)
	}
	if _, err := r.tree.Place(t.Context(), "c"); err == nil || !strings.Contains(err.Error(), blocked) {
		t.Errorf("place: %v", err)
	}
}

func TestAnUpdateThatCannotWriteTheWorktree(t *testing.T) {
	r := newTreeRig(t, "a", "b")
	put(t, r.dirs["a"], "api/a.txt", "by a\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", blocked)
	if _, err := r.tree.Update(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("update: %v", err)
	}
	if got := r.read(r.dirs["b"], "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("part of the update reached b: %q", got)
	}
	if got := r.tree.record.Places["b"].Tree; got == r.tree.record.Result.Tree {
		t.Error("the place is recorded as updated although its worktree was not written")
	}
}

func TestAnUpdateThatCannotReplaceTheIndex(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b")
	put(t, r.dirs["a"], "api/a.txt", "by a\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	wt, err := r.app.openTaskWorktree(t.Context(), r.dirs["b"])
	if err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(wt.gitDir, "index")
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(index, 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, index, "busy", "x", 0o600)
	if _, err := r.tree.Update(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("update: %v", err)
	}
	if got := r.tree.record.Places["b"].Tree; got == r.tree.record.Result.Tree {
		t.Error("the place is recorded as updated although its index is blocked")
	}
	if err := os.RemoveAll(index); err != nil {
		t.Fatal(err)
	}
	if _, err := r.tree.Update(t.Context(), "b"); err != nil {
		t.Errorf("update once the index can be replaced: %v", err)
	}
}

func TestAHandInThatCannotBeHeldIsNotRecorded(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	put(t, r.dirs["a"], "api/a.txt", "work\n", 0o644)
	refs := filepath.Join(r.repo, ".git", "refs")
	put(t, refs, "kode", "not a directory", 0o600)
	before := r.tree.ResultTree()
	if files, err := r.tree.Submit(t.Context(), "a", anything); err == nil || !strings.Contains(err.Error(), "update-ref") {
		t.Errorf("handed in %q, %v", files, err)
	}
	if got := r.tree.ResultTree(); got != before {
		t.Errorf("the result moved to %s although its state could not be held", got)
	}
	if got := r.read(r.tree.record.Result.Dir, "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("the result has %q", got)
	}
	if files, err := r.tree.Unsubmitted(t.Context(), "a"); err != nil || !slices.Equal(files, []string{"api/a.txt"}) {
		t.Errorf("unsubmitted %q, %v", files, err)
	}
	if err := os.Remove(filepath.Join(refs, "kode")); err != nil {
		t.Fatal(err)
	}
	r.submit("a", anything, "api/a.txt")
	if got := r.read(r.tree.record.Result.Dir, "api/a.txt"); got != "work\n" {
		t.Errorf("the result has %q", got)
	}
}

func TestAHandInToATeamWithoutItsResultWorktree(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	result := r.tree.record.Result.Dir
	put(t, r.dirs["a"], "api/a.txt", "work\n", 0o644)
	if err := os.RemoveAll(result); err != nil {
		t.Fatal(err)
	}
	before := r.tree.ResultTree()
	if files, err := r.tree.Submit(t.Context(), "a", anything); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("handed in %q, %v", files, err)
	}
	if r.tree.ResultTree() != before {
		t.Error("the result moved although nothing was written")
	}
	if files, err := r.tree.Unsubmitted(t.Context(), "a"); err != nil || !slices.Equal(files, []string{"api/a.txt"}) {
		t.Errorf("unsubmitted %q, %v", files, err)
	}
}

func TestTheResultIsOpenedOnlyIfItsStatesCanBeHeld(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	result := r.tree.record.Result.Dir
	put(t, result, "api/a.txt", "nobody looked at it\n", 0o644)
	refs := filepath.Join(r.repo, ".git", "refs")
	put(t, refs, "kode", "not a directory", 0o600)
	out := r.notices()
	r.tree.Suspend()
	r.app.taskWorktrees.Clear()
	if tree, err := r.app.openTeamTree(t.Context(), "run1", r.file); err == nil || !strings.Contains(err.Error(), "the worktree with the team's result") {
		t.Fatalf("opened %v, %v", tree, err)
	}
	if got := r.read(result, "api/a.txt"); got != "nobody looked at it\n" {
		t.Errorf("the change was taken back although its state could not be held: %q", got)
	}
	unlock, err := config.TryLockDir(result)
	if err != nil {
		t.Errorf("the result worktree stayed locked: %v", err)
	} else {
		unlock()
	}
	if err := os.Remove(filepath.Join(refs, "kode")); err != nil {
		t.Fatal(err)
	}
	r.app.taskWorktrees.Clear()
	tree, err := r.app.openTeamTree(t.Context(), "run1", r.file)
	if err != nil {
		t.Fatal(err)
	}
	r.tree = tree
	if got := r.read(result, "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("after the reopen the result has %q", got)
	}
	if said := out.String(); !strings.Contains(said, "they were taken back") {
		t.Errorf("the user is told %q", said)
	}
}

func TestAResultWhoseStrayChangeCannotBeWrittenBack(t *testing.T) {
	r := newTreeRig(t, "a")
	result := r.tree.record.Result.Dir
	put(t, result, "api/a.txt", "nobody looked at it\n", 0o644)
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	good := t.TempDir()
	t.Setenv("TMPDIR", blocked)
	r.tree.Suspend()
	r.app.taskWorktrees.Clear()
	if tree, err := r.app.openTeamTree(t.Context(), "run1", r.file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("opened %v, %v", tree, err)
	}
	if got := r.read(result, "api/a.txt"); got != "nobody looked at it\n" {
		t.Errorf("the result changed to %q although the state could not be written back", got)
	}
	unlock, err := config.TryLockDir(result)
	if err != nil {
		t.Errorf("the result worktree stayed locked: %v", err)
	} else {
		unlock()
	}
	t.Setenv("TMPDIR", good)
	r.app.taskWorktrees.Clear()
	tree, err := r.app.openTeamTree(t.Context(), "run1", r.file)
	if err != nil {
		t.Fatal(err)
	}
	r.tree = tree
	if got := r.read(result, "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("after the reopen the result has %q", got)
	}
}

func TestARecordWhoseStateGitForgotIsRefused(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	r.nextProcess()
	if _, err := os.Lstat(filepath.Join(filepath.Dir(r.file), "run1-result.index")); err != nil {
		t.Fatalf("no index of the result was left behind: %v", err)
	}
	tree, err := r.reopened(func(rec *treeRecord) { rec.Result.Tree = strings.Repeat("0", 40) })
	if tree != nil || err == nil || !strings.Contains(err.Error(), "git diff-tree exited") {
		t.Fatalf("opened %v, %v; want git to refuse the state the record names", tree, err)
	}
}

func TestACloseThatCannotBeReadLeavesTheRecord(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	put(t, r.dirs["a"], "api/a.txt", "work\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	result := r.tree.record.Result.Dir
	ctx, stop := context.WithCancel(t.Context())
	stop()
	dir, err := r.tree.Close(ctx)
	if err == nil || dir != result {
		t.Errorf("close with a cancelled context: %q, %v; want %q and an error", dir, err, result)
	}
	if _, err := os.Lstat(r.file); err != nil {
		t.Errorf("the record went with a close that failed: %v", err)
	}
	if dir, err = r.tree.Close(t.Context()); err != nil || dir != result {
		t.Errorf("closing again: %q, %v; want %q", dir, err, result)
	}
	if _, err := os.Lstat(r.file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record is still there: %v", err)
	}
}

func TestDropKeepsAWorktreeThatHoldsWhatGitCannotSee(t *testing.T) {
	t.Parallel()
	t.Run("a directory that is no worktree any more", func(t *testing.T) {
		r := newTreeRig(t, "a")
		dir := r.dirs["a"]
		r.nextProcess()
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		put(t, dir, "x.txt", "x\n", 0o644)
		if err := r.tree.Drop(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "the worktree of a at") {
			t.Errorf("dropped: %v", err)
		}
		if got := r.read(dir, "x.txt"); got != "x\n" {
			t.Errorf("the directory was removed: %q", got)
		}
	})
	t.Run("an index git cannot read", func(t *testing.T) {
		r := newTreeRig(t, "a")
		if err := r.tree.Note("a", []string{"api/out.log"}); err != nil {
			t.Fatal(err)
		}
		wt, err := r.app.openTaskWorktree(t.Context(), r.dirs["a"])
		if err != nil {
			t.Fatal(err)
		}
		put(t, wt.gitDir, "index", "no index\n", 0o644)
		if err := r.tree.Drop(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "index") {
			t.Errorf("dropped: %v", err)
		}
		if _, err := os.Lstat(r.dirs["a"]); err != nil {
			t.Errorf("the worktree was removed: %v", err)
		}
	})
	t.Run("a submodule whose configuration is no file", func(t *testing.T) {
		r := newTreeRig(t, "a")
		if err := os.Mkdir(filepath.Join(r.dirs["a"], ".gitmodules"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := r.tree.Drop(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "a worked with submodules; its worktree is kept at") {
			t.Errorf("dropped: %v", err)
		}
	})
	t.Run("a submodule with files", func(t *testing.T) {
		r := newTreeRig(t)
		sub := filepath.Join(r.repo, "sub")
		put(t, sub, "x.txt", "nested\n", 0o644)
		r.git(sub, "init")
		r.git(sub, "add", "-A")
		r.git(sub, "commit", "-m", "nested")
		put(t, r.repo, ".gitmodules", "[submodule \"s\"]\n\tpath = sub\n\turl = ./sub\n", 0o644)
		r.git(r.repo, "add", "-A")
		r.git(r.repo, "commit", "-m", "with a submodule")
		tree, err := r.app.openTeamTree(t.Context(), "run2", filepath.Join(t.TempDir(), treeRecordName))
		if err != nil {
			t.Fatal(err)
		}
		dir, err := tree.Place(t.Context(), "a")
		if err != nil {
			t.Fatal(err)
		}
		r.git(r.repo, "clone", "-q", sub, filepath.Join(dir, "sub"))
		if err := tree.Drop(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "a worked with submodules; its worktree is kept at") {
			t.Errorf("dropped: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "sub", "x.txt")); err != nil {
			t.Errorf("the files of the submodule went: %v", err)
		}
	})
}

func TestAFreshPlaceRemovesARepositoryTheAgentMade(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	dir := r.dirs["a"]
	sub := filepath.Join(dir, "sub")
	put(t, sub, "x.txt", "nested\n", 0o644)
	r.git(sub, "init")
	r.git(sub, "add", "-A")
	r.git(sub, "commit", "-m", "nested")
	put(t, dir, "api/a.txt", "tried out\n", 0o644)
	if _, err := r.tree.Fresh(t.Context(), "a"); err != nil {
		t.Fatalf("fresh place: %v", err)
	}
	if _, err := os.Lstat(sub); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the repository the agent made is still there: %v", err)
	}
	if got := r.read(dir, "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("its try is still in the file: %q", got)
	}
}

func TestAMergeWithoutATempDirectoryIsNotHalfDone(t *testing.T) {
	r := newTreeRig(t, "a", "b")
	put(t, r.dirs["a"], "api/a.txt", "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	put(t, r.dirs["b"], "api/a.txt", "eins\ntwo\nthree\nfour\nfive\nsix\nseven\n", 0o644)
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	good := t.TempDir()
	t.Setenv("TMPDIR", blocked)
	if _, err := r.tree.Update(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("update with no temp directory: %v", err)
	}
	if got := r.read(r.dirs["b"], "api/a.txt"); got != "eins\ntwo\nthree\nfour\nfive\nsix\nseven\n" {
		t.Errorf("b's file was changed to %q", got)
	}
	t.Setenv("TMPDIR", good)
	if _, err := r.tree.Update(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), "api/a.txt was changed by others too") {
		t.Errorf("update once a temp directory is there: %v", err)
	}
	if got := r.read(r.dirs["b"], "api/a.txt"); !strings.Contains(got, "<<<<<<< yours\neins\n") {
		t.Errorf("b's file has %q", got)
	}
}

func TestAConflictWithAnObjectGitNoLongerHas(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b")
	put(t, r.dirs["a"], "api/a.txt", "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	put(t, r.dirs["b"], "api/a.txt", "one\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n", 0o644)
	tree := r.tree.ResultTree()
	blob := strings.TrimSpace(r.git(r.repo, "rev-parse", tree+":api/a.txt"))
	object := filepath.Join(r.repo, ".git", "objects", blob[:2], blob[2:])
	if err := os.Remove(object); err != nil {
		t.Fatal(err)
	}
	if _, err := r.tree.Update(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), "git cat-file exited") {
		t.Errorf("update: %v", err)
	}
	if got := r.read(r.dirs["b"], "api/a.txt"); got != "one\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n" {
		t.Errorf("b's file was changed to %q", got)
	}
}

func TestAFileTooBigToMergeIsNotMergedByLines(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	big := strings.Repeat("line\n", procgroup.MaxOutputBytes/5+1)
	put(t, r.repo, "big.txt", big, 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "a big file")
	tree, err := r.app.openTeamTree(t.Context(), "run2", filepath.Join(t.TempDir(), treeRecordName))
	if err != nil {
		t.Fatal(err)
	}
	r.tree = tree
	for _, name := range []string{"a", "b"} {
		if _, err := tree.Place(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	put(t, tree.record.Places["a"].Dir, "big.txt", "one\n"+big[len("line\n"):], 0o644)
	if files, err := tree.Submit(t.Context(), "a", anything); err != nil || !slices.Equal(files, []string{"big.txt"}) {
		t.Fatalf("a handed in %q, %v", files, err)
	}
	put(t, tree.record.Places["b"].Dir, "big.txt", big[:len(big)-len("line\n")]+"last\n", 0o644)
	if _, err := tree.Update(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), "big.txt was changed by others too and cannot be merged by lines") {
		t.Fatalf("update: %v", err)
	}
	if got := r.read(tree.record.Places["b"].Dir, "big.txt"); !strings.HasPrefix(got, "one\n") || !strings.HasSuffix(got, "line\n") {
		t.Errorf("b's file starts with %.20q and ends with %.20q", got, got[max(0, len(got)-20):])
	}
	resolved := "one\n" + big[len("line\n"):len(big)-len("line\n")] + "last\n"
	put(t, tree.record.Places["b"].Dir, "big.txt", resolved, 0o644)
	if files, err := tree.Submit(t.Context(), "b", anything); err != nil || !slices.Equal(files, []string{"big.txt"}) {
		t.Fatalf("b handed in %q, %v", files, err)
	}
	if got := r.read(tree.record.Result.Dir, "big.txt"); got != resolved {
		t.Errorf("the result does not hold what b settled on")
	}
}

func TestALeftoverDirectoryDoesNotTakeABranchAnotherCheckoutIsOn(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	held := filepath.Join(t.TempDir(), "held")
	r.git(r.repo, "worktree", "add", "-b", "worktree-run1-a", held, "HEAD")
	leftover := filepath.Join(r.app.Workspace.WorktreesDir, "run1-a")
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, leftover, "half.txt", "x\n", 0o644)
	if dir, err := r.tree.Place(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "delete branch 'worktree-run1-a'") {
		t.Fatalf("placed at %q, %v", dir, err)
	}
	if got := r.tree.Dir("a"); got != "" {
		t.Errorf("a place is recorded at %q", got)
	}
	if got := r.read(held, "api/a.txt"); !strings.HasPrefix(got, "one\n") {
		t.Errorf("the checkout on that branch holds %q", got)
	}
}

func TestADiscardDoesNotRemoveWhatIsOutsideTheWorktrees(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	parent := filepath.Dir(r.app.Workspace.WorktreesDir)
	tree, err := r.reopened(func(rec *treeRecord) {
		p := rec.Places["a"]
		p.Dir = ".."
		rec.Places["a"] = p
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.Discard(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "invalid argument") {
		t.Errorf("discarding a place that names what is outside the worktrees: %v", err)
	}
	if _, err := os.Lstat(parent); err != nil {
		t.Errorf("the directory above the worktrees went: %v", err)
	}
	if tree.Dir("a") != ".." {
		t.Errorf("the place went from the record: %q", tree.Dir("a"))
	}
}
