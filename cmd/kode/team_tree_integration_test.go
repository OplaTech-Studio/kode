//go:build integration

package main

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
)

// treeRig is a team's tree in a real repository with a few files.
type treeRig struct {
	*changesRig
	tree *teamTree
	file string
	dirs map[string]string // of the agents
}

func newTreeRig(t *testing.T, agents ...string) *treeRig {
	t.Helper()
	r := &treeRig{changesRig: newChangesRig(t), file: filepath.Join(t.TempDir(), "tree.json"), dirs: map[string]string{}}
	put(t, r.repo, "api/a.txt", "one\ntwo\nthree\nfour\nfive\nsix\nseven\n", 0o644)
	put(t, r.repo, "ui/b.txt", "b\n", 0o644)
	put(t, r.repo, "old.txt", "old\n", 0o644)
	put(t, r.repo, ".gitignore", "*.log\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "files")
	r.open(agents...)
	return r
}

func (r *treeRig) open(agents ...string) {
	r.t.Helper()
	var err error
	if r.tree, err = r.app.openTeamTree(r.t.Context(), "run1", r.file); err != nil {
		r.t.Fatal(err)
	}
	for _, name := range agents {
		if r.dirs[name], err = r.tree.Place(r.t.Context(), name); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *treeRig) submit(agent string, refuse func(string) string, want ...string) {
	r.t.Helper()
	files, err := r.tree.Submit(r.t.Context(), agent, refuse)
	if err != nil || !slices.Equal(files, want) {
		r.t.Fatalf("%s handed in %q, %v; want %q", agent, files, err, want)
	}
}

func (r *treeRig) read(dir, name string) string {
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return "(none)"
	}
	if err != nil {
		r.t.Error(err)
	}
	return string(raw)
}

func below(dir string) func(string) string { return agent.OwnedOnly([]string{dir}) }

func anything(string) string { return "" }

func TestWhatOneAgentHandsInReachesTheOthers(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "api", "ui")
	before := filesOf(t, r.repo)
	head := r.git(r.repo, "rev-parse", "HEAD")

	put(t, r.dirs["api"], "api/a.txt", "changed\n", 0o644)
	put(t, r.dirs["api"], "api/new.sh", "#!/bin/sh\n", 0o755)
	put(t, r.dirs["api"], "api/debug.log", "ignored\n", 0o644)
	r.submit("api", below("api"), "api/a.txt", "api/new.sh")
	if got := r.read(r.dirs["ui"], "api/new.sh"); got != "(none)" {
		t.Errorf("ui has %q before it asked", got)
	}

	put(t, r.dirs["ui"], "ui/b.txt", "not handed in yet\n", 0o644)
	if _, err := r.tree.Update(t.Context(), "ui"); err != nil {
		t.Fatal(err)
	}
	if got := r.read(r.dirs["ui"], "api/a.txt") + r.read(r.dirs["ui"], "ui/b.txt"); got != "changed\nnot handed in yet\n" {
		t.Errorf("ui has %q", got)
	}
	if err := os.Remove(filepath.Join(r.dirs["ui"], "ui/b.txt")); err != nil {
		t.Fatal(err)
	}
	r.submit("ui", below("ui"), "ui/b.txt")
	r.submit("ui", below("ui")) // nothing new

	result := r.tree.record.Result.Dir
	files := filesOf(t, result)
	if files["api/new.sh"] != `true "#!/bin/sh\n"` || r.read(result, "ui/b.txt") != "(none)" || r.read(result, "api/debug.log") != "(none)" {
		t.Errorf("the result has %q", files)
	}
	if got := filesOf(t, r.repo); !maps.Equal(got, before) {
		t.Errorf("the checkout changed: %q", got)
	}
	for _, dir := range []string{result, r.dirs["api"], r.dirs["ui"]} {
		if got := r.git(dir, "rev-parse", "HEAD"); got != head {
			t.Errorf("%s has a new commit", dir)
		}
	}
}

func TestAnAgentHandsInOnlyItsOwnFiles(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "api", "tests")
	put(t, r.dirs["api"], "api/a.txt", "mine\n", 0o644)
	put(t, r.dirs["api"], "ui/b.txt", "not mine\n", 0o644) // as a command could
	if files, err := r.tree.Submit(t.Context(), "api", below("api")); err == nil || !strings.Contains(err.Error(), "ui/b.txt is not among the paths it owns (api)") {
		t.Fatalf("handed in %q, %v", files, err)
	}
	if got := r.read(r.tree.record.Result.Dir, "api/a.txt"); !strings.HasPrefix(got, "one") {
		t.Errorf("a part was handed in: %q", got)
	}
	put(t, r.dirs["api"], "ui/b.txt", "b\n", 0o644)
	r.submit("api", below("api"), "api/a.txt")

	// One that owns nothing runs commands on the state of all, and what they
	// leave behind goes nowhere.
	if _, err := r.tree.Update(t.Context(), "tests"); err != nil {
		t.Fatal(err)
	}
	put(t, r.dirs["tests"], "left.txt", "x\n", 0o644)
	put(t, r.dirs["tests"], "api/a.txt", "x\n", 0o644)
	r.submit("tests", nil)
	if got := r.read(r.dirs["tests"], "left.txt") + r.read(r.dirs["tests"], "api/a.txt"); got != "(none)mine\n" {
		t.Errorf("tests still has %q", got)
	}
}

func TestTwoAgentsChangeOneFile(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b", "c")
	put(t, r.dirs["a"], "api/a.txt", "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	put(t, r.dirs["b"], "api/a.txt", "one\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n", 0o644)
	r.submit("b", anything, "api/a.txt") // other lines
	if got := r.read(r.tree.record.Result.Dir, "api/a.txt"); got != "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n" {
		t.Errorf("the result has %q", got)
	}

	put(t, r.dirs["c"], "api/a.txt", "eins\ntwo\nthree\nfour\nfive\nsix\nseven\n", 0o644)
	for range 2 { // it cannot hand in the marks either
		if _, err := r.tree.Submit(t.Context(), "c", anything); err == nil || !strings.Contains(err.Error(), "api/a.txt was changed by others too") {
			t.Fatalf("c is told %v", err)
		}
	}
	if got := r.read(r.dirs["c"], "api/a.txt"); !strings.Contains(got, "<<<<<<< yours\neins\n") || !strings.Contains(got, "ONE\n>>>>>>> others") {
		t.Errorf("c has %q", got)
	}
	put(t, r.dirs["c"], "api/a.txt", "EINS\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n", 0o644)
	r.submit("c", anything, "api/a.txt")
}

func TestATeamGoesOnAfterARestart(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "api", "ui")
	put(t, r.dirs["api"], "api/a.txt", "first\n", 0o644)
	r.submit("api", below("api"), "api/a.txt")
	put(t, r.dirs["ui"], "ui/b.txt", "half done\n", 0o644)
	r.tree.Suspend() // as when the process ends
	r.app.taskWorktrees.Clear()

	r.open("api", "ui")
	if got := r.read(r.dirs["ui"], "ui/b.txt") + r.read(r.dirs["ui"], "api/a.txt"); got != "half done\nfirst\n" {
		t.Errorf("ui has %q", got)
	}
	r.submit("ui", below("ui"), "ui/b.txt")

	if err := r.tree.Drop(t.Context(), "ui"); err != nil {
		t.Errorf("all of it was handed in: %v", err)
	}
	put(t, r.dirs["api"], "api/a.txt", "forgotten\n", 0o644)
	if err := r.tree.Drop(t.Context(), "api"); err == nil || !strings.Contains(err.Error(), "its worktree is kept at") {
		t.Errorf("dropped work: %v", err)
	}
	dir, err := r.tree.Close(t.Context())
	if err != nil || dir == "" {
		t.Fatalf("the result is in %q, %v", dir, err)
	}
	r.term.picks = []string{"Apply"}
	r.run("apply " + filepath.Base(dir))
	if got := r.read(r.repo, "api/a.txt") + r.read(r.repo, "ui/b.txt"); got != "first\nhalf done\n" {
		t.Errorf("applied to the checkout: %q", got)
	}
}

// kode can end right after git made a worktree and before that was written down.
func TestAWorktreeThatWasNotWrittenDownIsFound(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "api")
	delete(r.tree.record.Places, "api")
	put(t, r.repo, "later.txt", "x\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "later")
	was := r.dirs["api"]
	if dir, err := r.tree.Place(t.Context(), "api"); err != nil || dir != was {
		t.Fatalf("got %q, %v; want %q", dir, err, was)
	}
	put(t, was, "api/a.txt", "x\n", 0o644)
	r.submit("api", below("api"), "api/a.txt")
}

func TestARunTakesBackWhatAWorkerMayNotChange(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "worker")
	dir := r.dirs["worker"]
	put(t, dir, "api/a.txt", "done\n", 0o644)
	put(t, dir, "ui/b.txt", "mine\n", 0o644)
	put(t, dir, "new.txt", "x\n", 0o644)
	if err := os.Remove(filepath.Join(dir, "old.txt")); err != nil {
		t.Fatal(err)
	}
	files := &teamworkFiles{app: r.app, tree: r.tree}
	access := teamwork.Access{Owned: []string{"api"}}
	got, refused, err := files.Submit(t.Context(), teamwork.Place{Name: "worker"}, access)
	if err != nil || len(got) > 0 || !strings.Contains(refused, "ui/b.txt is outside of the owned paths") || !strings.Contains(refused, "as it was") {
		t.Fatalf("got %q, %q, %v", got, refused, err)
	}
	if held := r.read(dir, "api/a.txt") + r.read(dir, "ui/b.txt") + r.read(dir, "new.txt") + r.read(dir, "old.txt"); held != "done\nb\n(none)old\n" {
		t.Errorf("its worktree holds %q", held)
	}
	if got, refused, err = files.Submit(t.Context(), teamwork.Place{Name: "worker"}, access); err != nil || refused != "" || !slices.Equal(got, []string{"api/a.txt"}) {
		t.Errorf("then: %q, %q, %v", got, refused, err)
	}
}

func TestAStoppedWorkerFindsItsFilesAgain(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "worker", "other")
	files := &teamworkFiles{app: r.app, tree: r.tree}
	put(t, r.dirs["worker"], "api/a.txt", "half\n", 0o644)
	put(t, r.dirs["other"], "ui/b.txt", "theirs\n", 0o644)
	r.submit("other", below("ui"), "ui/b.txt") // while the worker was stopped
	place, err := files.Open(t.Context(), "Worker")
	if err != nil || place.Kept != "api/a.txt" || place.ScratchDir != "" {
		t.Fatalf("got %+v, %v", place, err)
	}
	if got := r.read(r.dirs["worker"], "api/a.txt") + r.read(r.dirs["worker"], "ui/b.txt"); got != "half\ntheirs\n" {
		t.Errorf("its worktree holds %q", got)
	}
	if err := r.tree.DropAll(t.Context()); err == nil || !strings.Contains(err.Error(), "worker did not hand in all it changed; its worktree is kept at") {
		t.Errorf("the run is over: %v", err)
	}
	if r.tree.Dir("other") != "" || r.tree.Dir("worker") == "" {
		t.Error("the wrong worktree was kept")
	}
	// A challenger that was cut off judges the result, and has what it tried out.
	put(t, r.dirs["worker"], scratchDir+"/try.go", "a test\n", 0o644)
	if place, err = files.Scratch(t.Context(), "worker"); err != nil || place.Kept != "" || place.ScratchDir != scratchDir {
		t.Errorf("scratch: %+v, %v", place, err)
	}
	if got := r.read(r.dirs["worker"], "api/a.txt") + r.read(r.dirs["worker"], scratchDir+"/try.go"); !strings.HasPrefix(got, "one\n") || !strings.HasSuffix(got, "seven\na test\n") {
		t.Errorf("the challenger finds %q", got)
	}
	if err := r.tree.DropAll(t.Context()); err != nil || r.tree.Dir("worker") != "" {
		t.Errorf("what was only tried out is kept: %v", err)
	}
}

func TestAFreshPlaceHoldsTheResultAndNothingElse(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "worker", "checks")
	put(t, r.dirs["worker"], "api/a.txt", "done\n", 0o644)
	r.submit("worker", below("api"), "api/a.txt")
	put(t, r.dirs["checks"], "api/a.txt", "in the way\n", 0o644)
	put(t, r.dirs["checks"], "left.txt", "x\n", 0o644)
	dir, err := r.tree.Fresh(t.Context(), "checks")
	if err != nil || dir != r.dirs["checks"] {
		t.Fatalf("got %q, %v", dir, err)
	}
	if got := r.read(dir, "api/a.txt") + r.read(dir, "left.txt"); got != "done\n(none)" {
		t.Errorf("it holds %q", got)
	}
	put(t, dir, "left.txt", "x\n", 0o644)
	if err := r.tree.Discard(t.Context(), "checks"); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it is still there: %v", err)
	}
}

func TestATeamThatChangesNothingLeavesNothing(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "tests")
	r.submit("tests", nil)
	if err := r.tree.Drop(t.Context(), "tests"); err != nil {
		t.Fatal(err)
	}
	if dir, err := r.tree.Close(t.Context()); dir != "" || err != nil {
		t.Errorf("it left %q, %v", dir, err)
	}
	if list := r.git(r.repo, "worktree", "list"); strings.Count(list, "\n") != 1 {
		t.Errorf("worktrees: %s", list)
	}
	if _, err := os.Stat(r.file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record is still there: %v", err)
	}
}
