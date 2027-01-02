//go:build integration

package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/team"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// notices has the app print to the returned buffer what it tells the user.
func (r *treeRig) notices() *lockedTestBuf {
	var out lockedTestBuf
	r.app.activity = ui.NewActivity(ui.NewRenderer(&out, ui.NewStyles(true)), false, nil)
	return &out
}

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
	t.Parallel()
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
	t.Parallel()
	r := newTreeRig(t, "a", "b")
	put(t, r.dirs["b"], "ui/b.txt", "by b\n", 0o644)
	put(t, r.dirs["b"], "ui/new.txt", "by b too\n", 0o644)
	r.submit("b", anything, "ui/b.txt", "ui/new.txt")
	if came, err := r.tree.Update(t.Context(), "a"); err != nil || !slices.Equal(came, []string{"ui/b.txt", "ui/new.txt"}) {
		t.Fatalf("came %q, %v", came, err)
	}
	if came, err := r.tree.Update(t.Context(), "a"); err != nil || len(came) != 0 { // between all of its steps
		t.Fatalf("came again %q, %v", came, err)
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
	t.Parallel()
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

func TestFilesThatNobodyHandedInAreTakenBack(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a")
	put(t, r.dirs["a"], "api/a.txt", "good\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	result := r.tree.record.Result.Dir

	// Kode is killed after it put a hand-in there and before it was recorded.
	// The repository in it is the user's.
	put(t, result, "mine/x.txt", "x\n", 0o644)
	r.git(filepath.Join(result, "mine"), "init")
	r.git(filepath.Join(result, "mine"), "add", "-A")
	r.git(filepath.Join(result, "mine"), "commit", "-m", "mine")
	put(t, result, "api/a.txt", "nobody looked at it\n", 0o644)
	put(t, result, "new.txt", "nor at this\n", 0o644)
	if err := os.Remove(filepath.Join(result, "old.txt")); err != nil {
		t.Fatal(err)
	}
	out := r.notices()
	r.nextProcess("a")
	if got := r.result("api/a.txt") + r.result("new.txt") + r.result("old.txt") + r.result("mine/x.txt"); got != "good\n(none)old\nx\n" {
		t.Errorf("the result has %q", got)
	}
	said := out.String()
	_, after, _ := strings.Cut(said, "git restore --source=")
	state, _, ok := strings.Cut(after, " ")
	if !ok || !strings.Contains(said, "api/a.txt, new.txt, old.txt") {
		t.Fatalf("the user is told %q", said)
	}
	r.git(r.repo, "gc", "--prune=now", "-q")
	r.git(result, "restore", "--source="+state, "--", "new.txt")
	if got := r.result("new.txt"); got != "nor at this\n" {
		t.Errorf("it came back as %q", got)
	}

	if err := os.Remove(filepath.Join(result, "new.txt")); err != nil {
		t.Fatal(err)
	}
	out = r.notices()
	r.nextProcess("a")
	if out.String() != "" {
		t.Errorf("nothing was there to take back, and the user is told %q", out.String())
	}
}

// must ends the test at an error.
func (r *treeRig) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

// The ways in which a worktree of an agent stops being one that git can use.
var brokenPlaces = []struct {
	name  string
	spoil func(r *treeRig, dir string)
	lost  bool // what the agent had not handed in
}{
	{"removed by hand", func(r *treeRig, dir string) { r.must(os.RemoveAll(dir)) }, true},
	{"removed half way", func(r *treeRig, dir string) {
		put(r.t, dir, "locked/x.txt", "x\n", 0o644)
		r.must(os.Chmod(filepath.Join(dir, "locked"), 0o500))
		if err := r.app.removeWorktree(r.t.Context(), dir, r.tree.record.Places["a"].Branch); err == nil {
			r.t.Error("git removed it all")
		}
	}, true},
	{"another directory", func(r *treeRig, dir string) {
		r.must(os.RemoveAll(dir))
		put(r.t, dir, "x.txt", "x\n", 0o644)
	}, true},
	{"files closed", func(r *treeRig, dir string) {
		put(r.t, dir, "secret.txt", "s\n", 0o000)
		r.must(os.Chmod(filepath.Join(dir, "api/a.txt"), 0))
	}, false},
	{"directories closed", func(r *treeRig, dir string) {
		put(r.t, dir, "closed/x.txt", "x\n", 0o644)
		r.must(os.Chmod(filepath.Join(dir, "closed"), 0))
		r.must(os.Chmod(filepath.Join(dir, "ui"), 0)) // with what a changed
	}, false},
	{"all closed", func(r *treeRig, dir string) { r.must(os.Chmod(dir, 0)) }, false},
	{"broken index", func(r *treeRig, dir string) {
		wt, err := r.app.openTaskWorktree(r.t.Context(), dir)
		r.must(err)
		put(r.t, wt.gitDir, "index", "no index\n", 0o644)
		put(r.t, wt.gitDir, "index.lock", "", 0o644)
	}, false},
}

func TestABrokenPlaceIsMadeAnew(t *testing.T) {
	t.Parallel()
	for _, tc := range brokenPlaces {
		t.Run(tc.name, func(t *testing.T) {
			r := newTreeRig(t, "a", "b")
			dir := r.dirs["a"]
			put(t, dir, "ui/b.txt", "mine\n", 0o644)
			put(t, r.dirs["b"], "old.txt", "by b\n", 0o644)
			r.submit("b", anything, "old.txt")
			tc.spoil(r, dir)
			out := r.notices()
			r.nextProcess("a")
			if got := r.read(dir, "old.txt"); r.dirs["a"] != dir || got != "by b\n" {
				t.Errorf("a works in %q now, not in %q, and has %q of b", r.dirs["a"], dir, got)
			}
			want := map[bool]string{true: "b\n", false: "mine\n"}[tc.lost]
			if got := r.read(dir, "ui/b.txt"); got != want {
				t.Errorf("ui/b.txt has %q, want %q", got, want)
			}
			if said := out.String(); strings.Contains(said, "what a had not handed in is lost") != tc.lost {
				t.Errorf("the user is told %q", said)
			}
			put(t, dir, "ui/b.txt", "done\n", 0o644)
			files, err := r.tree.Submit(t.Context(), "a", anything)
			if err != nil || !strings.Contains(strings.Join(files, " "), "ui/b.txt") || r.result("ui/b.txt") != "done\n" {
				t.Errorf("handed in %q, %v", files, err)
			}
			if err := r.tree.Drop(t.Context(), "a"); err != nil || r.read(dir, "old.txt") != "(none)" {
				t.Errorf("a's worktree is not removed: %v", err)
			}
		})
	}
}

// A directory that its command made read-only or closed keeps no worktree.
func TestNothingOfAnAgentIsLeftBehind(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b")
	dir := r.dirs["a"]
	outside := t.TempDir()
	put(t, outside, "kept.txt", "x\n", 0o444)
	put(t, dir, "out.log", "x\n", 0o444) // git ignores it
	if err := os.Symlink(outside, filepath.Join(dir, "link.log")); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "deep.log/deeper/x", "x\n", 0o400)
	for _, name := range []string{"deep.log/deeper", "deep.log"} {
		if err := os.Chmod(filepath.Join(dir, name), 0o500); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.tree.Drop(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); err == nil {
		t.Error("the worktree is still there")
	}
	if err := os.RemoveAll(r.dirs["b"]); err != nil { // the user did it
		t.Fatal(err)
	}
	if err := r.tree.Drop(t.Context(), "b"); err != nil {
		t.Errorf("one that is gone: %v", err)
	}
	if list := r.git(r.repo, "worktree", "list") + r.git(r.repo, "branch"); strings.Contains(list, "run1-a") || strings.Contains(list, "run1-b") {
		t.Errorf("git still knows it:\n%s", list)
	}
	if info, err := os.Stat(filepath.Join(outside, "kept.txt")); err != nil || info.Mode().Perm() != 0o444 {
		t.Errorf("a link was followed: %v, %v", info, err)
	}
}

func TestAPlaceInUseIsNotTakenAway(t *testing.T) {
	t.Parallel()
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

func TestOldWorktreesOfAnUnfinishedTeamStay(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	old := func(dirs ...string) {
		long := time.Now().Add(-2 * worktreeSweepAge)
		for _, dir := range dirs {
			if err := os.Chtimes(dir, long, long); err != nil {
				t.Fatal(err)
			}
		}
	}
	there := func(dir string) bool {
		_, err := os.Lstat(dir)
		return err == nil
	}
	sweep := func() { r.app.sweepWorktrees(t.Context(), r.app.Workspace.WorktreesDir) }

	r.file = filepath.Join(r.app.Workspace.ProjectStateDir, "teams", "run2", "worktrees.json")
	if err := os.MkdirAll(filepath.Dir(r.file), 0o700); err != nil {
		t.Fatal(err)
	}
	tree, err := r.app.openTeamTree(t.Context(), "run2", r.file)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := tree.Place(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	result := tree.record.Result.Dir
	_, task := r.task()
	tree.Suspend()
	old(dir, result, task)
	sweep()
	if !there(dir) || !there(result) || there(task) {
		t.Errorf("after the sweep: the agent's %v, the result %v, that of an old task %v", there(dir), there(result), there(task))
	}
	raw, err := os.ReadFile(r.file)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Dir(r.file), "worktrees.json", "{", 0o600)
	sweep()
	if !there(dir) || !there(result) {
		t.Error("a record that cannot be read protects nothing")
	}
	put(t, filepath.Dir(r.file), "worktrees.json", string(raw), 0o600)

	r.app.taskWorktrees.Clear()
	if tree, err = r.app.openTeamTree(t.Context(), "run2", r.file); err != nil {
		t.Fatal(err)
	}
	put(t, result, "ignored by the test", "", 0o644)
	if err := os.Remove(filepath.Join(result, "ignored by the test")); err != nil {
		t.Fatal(err)
	}
	if left, err := tree.Close(t.Context()); left != "" || err != nil {
		t.Fatalf("closed: %q, %v", left, err)
	}
	old(dir)
	sweep()
	if there(dir) {
		t.Error("the worktree of a team that is over is never swept")
	}
}

func TestPruningKeepsWhatATeamHas(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "a", "b", "c")
	seen := func() string {
		return r.git(r.repo, "branch", "--all") + r.git(r.repo, "tag") + r.git(r.repo, "log", "--all", "--oneline", "--decorate")
	}
	before := seen()
	put(t, r.dirs["a"], "api/a.txt", "one\n", 0o644)
	r.submit("a", anything, "api/a.txt")
	if _, err := r.tree.Update(t.Context(), "b"); err != nil { // b has this state from now on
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
func (r *treeRig) host() *teamHost {
	r.t.Helper()
	r.app.taskWorktrees.Clear()
	dir := filepath.Join(r.app.Workspace.ProjectStateDir, "teams", "x1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.t.Fatal(err)
	}
	return &teamHost{app: r.app, run: team.Run{ID: "x1"}, dir: dir, wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
}

func TestATeamGoesOnInTheNextProcess(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	out := r.notices()
	owner := func(name string) team.Member {
		return team.Member{Name: name, Spec: team.MemberSpec{Role: "x", Worktree: true, Owns: []string{"api"}, Transcript: "x1-" + name}}
	}
	keep := func(tools agent.ToolExecutor) agent.ToolExecutor { return tools }
	h := r.host()
	for _, name := range []string{"a", "b"} {
		am, err := h.Open(t.Context(), owner(name), keep, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer am.Close(false, "")
	}
	put(t, h.tree.record.Places["a"].Dir, "api/a.txt", "by a\n", 0o644)
	put(t, h.tree.record.Places["b"].Dir, "api/a.txt", "by b\n", 0o644)
	if files, err := h.HandIn(t.Context(), owner("b")); err != nil || len(files) != 1 {
		t.Fatalf("handed in %q, %v", files, err)
	}
	h.suspend()

	// a starts all the same, and is told that both changed the file.
	h = r.host()
	am, err := h.Open(t.Context(), owner("a"), keep, nil)
	if am == nil || err == nil || !strings.Contains(err.Error(), "api/a.txt was changed by others too") {
		t.Fatalf("a starts with %v, %v", am, err)
	}
	put(t, h.tree.record.Places["a"].Dir, "api/a.txt", "by both\n", 0o644)
	if files, err := h.HandIn(t.Context(), owner("a")); err != nil || len(files) != 1 {
		t.Fatalf("handed in %q, %v", files, err)
	}
	am.Close(false, "")
	result := h.tree.record.Result.Dir
	h.suspend()

	// The user ends the team before any member begins again.
	put(t, result, "stray.txt", "x\n", 0o644)
	h = r.host()
	for _, name := range []string{"a", "b"} {
		if err := h.Leave(t.Context(), owner(name), nil, true); err != nil {
			t.Errorf("%s leaves: %v", name, err)
		}
	}
	said := h.Over(t.Context())
	if next := h.app.nextCommand.Load(); next == nil || *next != "/worktrees apply team-x1-result" {
		t.Errorf("the user is offered %v", next)
	}
	if !strings.Contains(said, "what the team changed is in the worktree team-x1-result") {
		t.Errorf("at the end the user is told %q", said)
	}
	if got := r.read(result, "api/a.txt") + r.read(result, "stray.txt"); got != "by both\n(none)" || !strings.Contains(out.String(), "stray.txt") {
		t.Errorf("the result has %q, and the user is told %q", got, out.String())
	}
	if list := r.git(r.repo, "worktree", "list"); strings.Contains(list, "team-x1-a") || strings.Contains(list, "team-x1-b") {
		t.Errorf("worktrees of members are left:\n%s", list)
	}
	if said := r.host().Over(t.Context()); said != "" {
		t.Errorf("it ends twice: %q", said)
	}
}

// What the index of an agent's worktree says is no reason for kode to take
// something into the result: only the files count.
func TestTheIndexOfAnAgentIsNotBelieved(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t, "api")
	dir := r.dirs["api"]
	object := r.git(dir, "rev-parse", "HEAD:ui/b.txt")
	r.git(dir, "update-index", "--add", "--cacheinfo", "100644,"+strings.TrimSpace(object)+",api/named.txt")
	r.git(dir, "update-index", "--skip-worktree", "api/named.txt")
	r.git(dir, "update-index", "--assume-unchanged", "api/a.txt")
	put(t, r.tree.dir, filepath.Base(dir)+".index.lock", "", 0o600) // of a git that was killed
	put(t, dir, "api/a.txt", "changed\n", 0o644)
	r.submit("api", below("api"), "api/a.txt")
	if got := r.read(r.tree.record.Result.Dir, "api/named.txt"); got != "(none)" {
		t.Errorf("the result has a file that is only in the index: %q", got)
	}
}

// halfWorktree leaves a worktree as git does when it is killed while it makes it: locked,
// without an index and without most files.
func halfWorktree(t *testing.T, r *treeRig, name string) (dir string) {
	t.Helper()
	dir = filepath.Join(r.app.Workspace.WorktreesDir, name)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	r.git(r.repo, "worktree", "add", "-b", "worktree-"+name, dir, "HEAD")
	wt, err := r.app.openTaskWorktree(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(filepath.Join(wt.gitDir, "locked"), []byte("initializing"), 0o600),
		os.Remove(filepath.Join(wt.gitDir, "index")), os.RemoveAll(filepath.Join(dir, "api"))); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The computer goes off while git makes a worktree, which takes long in a large repository.
// The team could never go on after that, and a session took the files that were missing for
// deleted ones.
func TestAWorktreeThatGitWasKilledAtIsMadeAnew(t *testing.T) {
	t.Parallel()
	whole := func(t *testing.T, r *treeRig, dir string, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if got := r.read(dir, "api/a.txt"); !strings.HasPrefix(got, "one\n") {
			t.Errorf("api/a.txt in %s is %q", dir, got)
		}
	}
	t.Run("result", func(t *testing.T) {
		r := newTreeRig(t)
		dir := halfWorktree(t, r, "run2-result")
		tree, err := r.app.openTeamTree(t.Context(), "run2", filepath.Join(t.TempDir(), "tree.json"))
		whole(t, r, dir, err)
		if left, err := tree.Close(t.Context()); left != "" || err != nil {
			t.Errorf("a result without changes: %q, %v", left, err)
		}
	})
	t.Run("member", func(t *testing.T) {
		r := newTreeRig(t)
		halfWorktree(t, r, "run1-ann")
		dir, err := r.tree.Place(t.Context(), "ann")
		whole(t, r, dir, err)
	})
	t.Run("session", func(t *testing.T) {
		r := newTreeRig(t)
		halfWorktree(t, r, sessionWorktreeName("abc"))
		wt, err := r.app.sessionWorktree(t.Context(), "abc")
		whole(t, r, wt.dir, err)
	})
	t.Run("nobody", func(t *testing.T) {
		r := newTreeRig(t)
		dir := halfWorktree(t, r, "general-1")
		if kept, err := r.app.worktreesWithWork(t.Context()); err != nil || slices.ContainsFunc(kept, func(wt workedWorktree) bool { return wt.name == "general-1" }) {
			t.Errorf("/worktrees offers %v, %v", kept, err)
		}
		r.app.sweepWorktrees(t.Context(), r.app.Workspace.WorktreesDir)
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("git may still be at it: %v", err)
		}
		old := time.Now().Add(-2 * halfMadeAge)
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		r.app.sweepWorktrees(t.Context(), r.app.Workspace.WorktreesDir)
		if list := r.git(r.repo, "worktree", "list") + r.git(r.repo, "branch"); strings.Contains(list, "general-1") {
			t.Errorf("it is still there:\n%s", list)
		}
	})
}
