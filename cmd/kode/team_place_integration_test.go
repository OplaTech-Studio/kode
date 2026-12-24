//go:build integration

package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// notices has the app print to the returned buffer what it tells the user.
// nextProcess opens the tree again as a kode does that begins.
func (r *treeRig) nextProcess(agents ...string) {
	r.t.Helper()
	r.tree.Suspend()
	r.app.taskWorktrees.Clear()
	r.open(agents...)
}

// shell runs commands in the worktree of an agent as its bash tool does, in
// auto mode and in the sandbox of this host.
func (r *treeRig) shell(name string) (run func(command string) agent.ToolResult) {
	r.t.Helper()
	if err := r.app.Authorizer.SetMode(agent.ModeAuto); err != nil {
		r.t.Fatal(err)
	}
	auth := r.app.Authorizer.NarrowChild(false, nil)
	exec, dir, done, err := r.app.newGitWorktreeFactory(nil)(r.t.Context(), name, auth, r.dirs[name])
	if err != nil || dir != r.dirs[name] {
		r.t.Fatalf("%q, %v", dir, err)
	}
	r.t.Cleanup(func() { _ = done(nil) })
	ctx := tools.WithAgentContext(r.t.Context(), tools.AgentContext{Name: name, IsSubagent: true, Authorizer: auth.WithWorktreeRoot(dir)})
	return func(command string) agent.ToolResult {
		r.t.Helper()
		raw, _ := json.Marshal(map[string]string{"command": command})
		res, err := exec.Execute(ctx, "bash", raw)
		if err != nil {
			r.t.Fatalf("%s: %v", command, err)
		}
		return res
	}
}

// gitFiles is the content of every file in the repository's git directory, by
// its path. Those that skip names are left out.
func (r *treeRig) gitFiles(skip ...string) map[string]string {
	r.t.Helper()
	common, err := r.app.commonGitDir(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	files := map[string]string{}
	err = filepath.WalkDir(common, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		for _, s := range skip {
			if path == s {
				return nil
			}
		}
		raw, err := os.ReadFile(path)
		files[path] = string(raw)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return files
}

func TestAnAgentOfATeamChangesNothingInTheRepository(t *testing.T) {
	r := newTreeRig(t, "a", "b")
	r.git(r.repo, "tag", "v1")
	r.git(r.repo, "pack-refs", "--all")
	own := r.tree.record.Places["a"]
	wt, err := r.app.openTaskWorktree(t.Context(), own.Dir)
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.app.openTaskWorktree(t.Context(), r.dirs["b"])
	if err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(wt.gitDir, "index")
	run := r.shell("a")
	before := r.gitFiles(index)

	put(t, own.Dir, "api/a.txt", "work\n", 0o644)
	put(t, own.Dir, "ui/b.txt", "by mistake\n", 0o644)
	for _, command := range []string{
		"git commit -qam x",
		"git add -A",
		"git update-ref refs/heads/main HEAD",
		"git update-ref refs/tags/v9 HEAD",
		"git tag v9",
		"git tag -d v1",
		"git branch other",
		"git stash",
		"git symbolic-ref HEAD refs/heads/main",
		"git config user.name other",
		"git config --worktree user.name other",
		"git reflog expire --expire=now --all",
		"git worktree remove --force " + r.dirs["b"],
		"git pack-refs --all",
	} {
		run(command)
	}
	for _, dir := range []string{wt.common, wt.gitDir, other.gitDir} {
		for _, name := range []string{"HEAD", "ORIG_HEAD", "commondir", "gitdir", "config", "config.worktree", "packed-refs", "logs/HEAD", "hooks/pre-commit", "info/attributes", "refs/heads/x", "objects/x", "sharedindex.x"} {
			path := filepath.Join(dir, name)
			run("echo x > '" + path + "'; echo x >> '" + path + "'; rm -f '" + path + "'; ln -s /tmp '" + path + "'")
		}
	}
	run("echo x > '" + filepath.Join(other.gitDir, "index") + "'; rm -rf '" + wt.gitDir + "'; mv '" + wt.gitDir + "' '" + wt.gitDir + "2'")
	after := r.gitFiles(index)
	for path, was := range before {
		if now, ok := after[path]; !ok || now != was {
			t.Errorf("%s was changed", path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("%s is new", path)
		}
	}
	if got := r.git(r.repo, "status", "--porcelain"); got != "" {
		t.Errorf("the checkout shows changes:\n%s", got)
	}

	// It can still look at what it did and take a part of it back. Landlock
	// cannot grant the index alone, so on Linux a command can only look.
	if res := run("git diff --stat && git status --short"); !strings.Contains(res.Content, "2 files changed") || !strings.Contains(res.Content, " M ui/b.txt") {
		t.Errorf("git diff and status say %q", res.Content)
	}
	if runtime.GOOS == "darwin" {
		res := run("git checkout -- ui/b.txt && git status --short")
		if got := r.read(own.Dir, "ui/b.txt"); res.IsError || got != "b\n" {
			t.Errorf("ui/b.txt has %q after %q", got, res.Content)
		}
	} else {
		put(t, own.Dir, "ui/b.txt", "b\n", 0o644)
	}
	r.submit("a", below("api"), "api/a.txt")
}

// What git shows and takes back in the worktree of an agent is measured by what
// the agent was given, which has the work of others in it.
func TestAnAgentTakesBackItsOwnMistakesOnly(t *testing.T) {
	r := newTreeRig(t, "a", "b")
	put(t, r.dirs["b"], "ui/b.txt", "by b\n", 0o644)
	put(t, r.dirs["b"], "ui/new.txt", "by b too\n", 0o644)
	r.submit("b", anything, "ui/b.txt", "ui/new.txt")
	if err := r.tree.Update(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if got := r.git(r.dirs["a"], "diff", "--stat"); got != "" {
		t.Errorf("a has changed nothing, and git shows it\n%s", got)
	}
	put(t, r.dirs["a"], "api/a.txt", "by a\n", 0o644)
	put(t, r.dirs["a"], "ui/b.txt", "by mistake\n", 0o644)
	r.git(r.dirs["a"], "checkout", "--", "ui/b.txt")
	r.submit("a", below("api"), "api/a.txt")
	if got := r.git(r.dirs["a"], "diff", "--stat"); got != "" {
		t.Errorf("a has handed in all, and git shows it\n%s", got)
	}
	if got := r.result("ui/b.txt") + r.result("api/a.txt"); got != "by b\nby a\n" {
		t.Errorf("the result has %q", got)
	}
}

// The index is the one file of the repository that an agent can replace. Git
// writes through a link when it brings the index up to date.
func TestAnIndexThatIsALinkIsNotWrittenThrough(t *testing.T) {
	r := newTreeRig(t, "a")
	wt, err := r.tree.worktree(r.dirs["a"])
	if err != nil {
		t.Fatal(err)
	}
	index, victim := filepath.Join(wt.gitDir, "index"), filepath.Join(t.TempDir(), "victim")
	raw, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Dir(victim), "victim", string(raw), 0o644)
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, index); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(-time.Hour) // the index says something else about the file
	if err := os.Chtimes(filepath.Join(wt.dir, "api/a.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.app.openFilesIn(t.Context(), wt); err != nil {
		t.Fatal(err)
	}
	put(t, wt.dir, "api/a.txt", "x\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	if now, err := os.ReadFile(victim); err != nil || string(now) != string(raw) {
		t.Errorf("kode wrote to %s: %v", victim, err)
	}
}

// must ends the test at an error.
// The ways in which a worktree of an agent stops being one that git can use.
// A directory that its command made read-only or closed keeps no worktree.
func TestAPlaceInUseIsNotTakenAway(t *testing.T) {
	r := newTreeRig(t, "a")
	put(t, r.dirs["a"], "ui/b.txt", "mine\n", 0o644)
	r.tree.Suspend()
	unlock, err := config.TryLockDir(r.dirs["a"])
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	r.open()
	if _, err := r.tree.Place(t.Context(), "a"); err == nil || r.read(r.dirs["a"], "ui/b.txt") != "mine\n" {
		t.Errorf("another kode uses it: %v", err)
	}
	if _, err := r.tree.Place(t.Context(), "result"); err == nil {
		t.Error("an agent works in the result itself")
	}
}

func TestPruningKeepsWhatATeamHas(t *testing.T) {
	r := newTreeRig(t, "a", "b", "c")
	seen := func() string {
		return r.git(r.repo, "branch", "--all") + r.git(r.repo, "tag") + r.git(r.repo, "log", "--all", "--oneline", "--decorate")
	}
	before := seen()
	put(t, r.dirs["a"], "api/a.txt", "one\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	if err := r.tree.Update(t.Context(), "b"); err != nil { // b has this state from now on
		t.Fatal(err)
	}
	put(t, r.dirs["a"], "ui/b.txt", "two\n", 0o644)
	r.submit("a", anything, "ui/b.txt")
	if after := seen(); after != before {
		t.Errorf("the user sees\n%s\ninstead of\n%s", after, before)
	}
	r.git(r.repo, "gc", "--prune=now", "-q")

	r.nextProcess("a", "b", "c")
	put(t, r.dirs["b"], "old.txt", "three\n", 0o644)
	r.submit("b", anything, "old.txt")
	if got := r.result("api/a.txt") + r.result("ui/b.txt") + r.result("old.txt"); got != "one\ntwo\nthree\n" {
		t.Errorf("the result has %q", got)
	}
	for _, name := range []string{"a", "b", "c"} {
		if err := r.tree.Drop(t.Context(), name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	dir, err := r.tree.Close(t.Context())
	if err != nil || dir == "" {
		t.Fatalf("closed: %q, %v", dir, err)
	}
	if refs := r.git(r.repo, "for-each-ref", "refs/kode"); refs != "" {
		t.Errorf("left behind:\n%s", refs)
	}
	if _, err := os.Lstat(r.file); err == nil {
		t.Error("the record of a team that is over is still there")
	}
	if got := r.read(dir, "old.txt"); got != "three\n" {
		t.Errorf("the result has %q", got)
	}
	r.git(r.repo, "gc", "--prune=now", "-q")
	r.term.picks = []string{"Apply"}
	r.run("apply " + filepath.Base(dir))
	if got := r.read(r.repo, "api/a.txt") + r.read(r.repo, "old.txt"); got != "one\nthree\n" {
		t.Errorf("applied to the checkout: %q", got)
	}
}

// host is the teamHost of a run, as every process that runs it has one.
