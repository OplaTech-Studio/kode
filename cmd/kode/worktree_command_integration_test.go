//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// scriptedChanges answers the questions of /worktrees the way a user would:
// it chooses the rows whose labels start with picks, in turn, and comments on
// the first line of the diff that holds commentOn.
type scriptedChanges struct {
	absent    bool // no terminal
	picks     []string
	yes       bool
	answers   []bool // to the first questions, before yes
	commentOn string
	send      bool   // the comment, instead of closing the viewer
	apply     bool   // the diff, from the viewer
	meanwhile func() // what happens while a question stands there
	asked     []string
	shown     string
	status    string // what stands over the diff, and behind the key that closes it
}

func (s *scriptedChanges) CanAnswer() bool { return !s.absent }

func (s *scriptedChanges) Pick(_ context.Context, title string, items []ui.PickItem) (int, bool, error) {
	var labels []string
	for i, it := range items {
		labels = append(labels, it.Label)
		if len(s.picks) > 0 && strings.HasPrefix(it.Label, s.picks[0]) {
			s.picks = s.picks[1:]
			s.asked = append(s.asked, title)
			return i, true, nil
		}
	}
	s.asked = append(s.asked, title+": "+strings.Join(labels, " | "))
	return 0, false, nil
}

func (s *scriptedChanges) Confirm(_ context.Context, question string) (bool, error) {
	s.asked = append(s.asked, question)
	if s.meanwhile != nil {
		s.meanwhile()
	}
	if len(s.answers) > 0 {
		yes := s.answers[0]
		s.answers = s.answers[1:]
		return yes, nil
	}
	return s.yes, nil
}

func (s *scriptedChanges) ViewArtifact(_ context.Context, src ui.ArtifactSource, _ bool) (ui.ArtifactDecision, error) {
	text, err := src.Content(0)
	s.shown = text
	if info, infoErr := src.Info(); infoErr == nil {
		s.status = info.Status + info.Closing
		if info.Applies {
			s.status += ", a applies"
		}
	}
	if s.commentOn != "" {
		for i, line := range strings.Split(text, "\n") {
			if strings.Contains(line, s.commentOn) {
				err = errors.Join(err, src.AddComment(ui.ArtifactComment{LineStart: i + 1, LineEnd: i + 1, Body: "why this?"}))
				break
			}
		}
	}
	switch {
	case s.send:
		return ui.ArtifactDecision{Action: ui.ArtifactSendComments}, err
	case s.apply:
		return ui.ArtifactDecision{Action: ui.ArtifactApply}, err
	}
	return ui.ArtifactDecision{}, err
}

// changesRig is an app in a real repository with the /worktrees command.
type changesRig struct {
	*changesUI
	t    *testing.T
	term *scriptedChanges
	repo string
	git  func(dir string, args ...string) string
}

func newChangesRig(t *testing.T) *changesRig {
	t.Helper()
	return newChangesRigWith(t, "http://127.0.0.1:1/v1", "")
}

func newChangesRigWith(t *testing.T, modelURL, settings string) *changesRig {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir()) // on macOS it is named by a link, and kode shows where that leads
	if err != nil {
		t.Fatal(err)
	}
	redirectUserCacheDir(t, base)
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "test", "GIT_AUTHOR_EMAIL": "test@example.com",
		"GIT_COMMITTER_NAME": "test", "GIT_COMMITTER_EMAIL": "test@example.com",
	} {
		t.Setenv(k, v)
	}
	homeDir, repoDir := filepath.Join(base, "home"), filepath.Join(base, "repo")
	git := initWorktreeTestRepo(t, repoDir)
	writeTestProviderConfig(t, homeDir, modelURL)
	appendConfig(t, homeDir, settings)
	return openChangesRig(t, homeDir, repoDir, git)
}

// openChangesRig is a kode that the user starts in repoDir.
func openChangesRig(t *testing.T, homeDir, repoDir string, git func(dir string, args ...string) string) *changesRig {
	t.Helper()
	inst, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	if err := inst.attachTools(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	sess, _, err := inst.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatal(err)
	}
	term := &scriptedChanges{yes: true}
	return &changesRig{
		changesUI: &changesUI{app: inst, prompter: term, session: sess, active: newActiveSession(), now: time.Now, next: new(string)},
		t:         t, term: term, repo: repoDir, git: git,
	}
}

// task makes a worktree the way a task gets one, and returns its name.
func (r *changesRig) task() (name, dir string) {
	r.t.Helper()
	time.Sleep(2 * time.Millisecond) // the names are times in milliseconds
	wt, err := r.app.addTaskWorktree(context.Background(), "general")
	if err != nil {
		r.t.Fatal(err)
	}
	return filepath.Base(wt.dir), wt.dir
}

func (r *changesRig) run(args string) string {
	r.t.Helper()
	out, err := r.worktrees(context.Background(), args)
	if err != nil {
		r.t.Fatalf("/worktrees %s: %v", args, err)
	}
	return out
}

func (r *changesRig) refused(args, want string) {
	r.t.Helper()
	out, err := r.worktrees(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), want) {
		r.t.Fatalf("/worktrees %s = %q, %v; want an error with %q", args, out, err, want)
	}
}

// hasAll applies a worktree of which everything is in the folder.
func (r *changesRig) hasAll(name string) {
	r.t.Helper()
	if out := r.run("apply " + name); !strings.HasSuffix(out, " has all of its changes already, so nothing had to be applied") {
		r.t.Fatalf("/worktrees apply %s = %q", name, out)
	}
}

func put(t *testing.T, dir, name, text string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// filesOf reads every file under dir but git's own, with whether it can be
// run.
func filesOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.Name() == ".git" && d.IsDir():
			return filepath.SkipDir
		case d.Name() == ".git" || d.IsDir():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var text []byte
		if d.Type()&fs.ModeSymlink != 0 {
			var target string
			target, err = os.Readlink(path)
			text = []byte("-> " + target)
		} else {
			text, err = os.ReadFile(path)
		}
		rel, _ := filepath.Rel(dir, path)
		got[rel] = fmt.Sprintf("%v %q", info.Mode()&0o111 != 0, text)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func sameFiles(t *testing.T, got, want map[string]string) {
	t.Helper()
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("%s = %.80s, want %.80s", name, got[name], want[name])
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s is extra", name)
		}
	}
}

// Everything a task did to files, in whatever state it left them, is in the
// diff and arrives in the checkout; what git ignores is in neither.
func TestIntegrationWorktreesApplyBringsEveryChange(t *testing.T) {
	r := newChangesRig(t)
	put(t, r.repo, ".gitignore", "*.log\n", 0o644)
	put(t, r.repo, "old name.txt", strings.Repeat("a line that stays\n", 20), 0o644)
	put(t, r.repo, "gone.txt", "bye\n", 0o644)
	put(t, r.repo, "run.sh", "#!/bin/sh\n", 0o644)
	put(t, r.repo, "crlf.txt", "one\r\ntwo\r\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "more files")
	r.git(r.repo, "config", "diff.renames", "copies") // a user may have set it
	name, dir := r.task()

	put(t, dir, "crlf copy.txt", "one\r\ntwo\r\n", 0o644)
	put(t, dir, "committed.txt", "in a commit\n", 0o644)
	r.git(dir, "add", "-A")
	r.git(dir, "commit", "-m", "part one")
	put(t, dir, "staged.txt", "staged\n", 0o644)
	r.git(dir, "add", "staged.txt")
	put(t, dir, "staged.txt", "staged, then edited", 0o644) // no newline at the end
	put(t, dir, "new dir/tệp b/mới.txt", "tiếng Việt\n  \n\n", 0o644)
	put(t, dir, ":!odd.txt", "a name git could read as a rule\n", 0o644)
	put(t, dir, "with\ttab.txt", "tab\n", 0o644)
	put(t, dir, "empty.txt", "", 0o644)
	put(t, dir, "image.bin", "\x00\x01\x02\nnot text\xff", 0o644)
	put(t, dir, "tool.sh", "#!/bin/sh\necho hi\n", 0o755)
	put(t, dir, "run.sh", "#!/bin/sh\n", 0o755)
	put(t, dir, "crlf.txt", "one\r\n2\r\n", 0o644)
	put(t, dir, "debug.log", "ignored\n", 0o644)
	if err := errors.Join(os.Remove(filepath.Join(dir, "gone.txt")),
		os.Rename(filepath.Join(dir, "old name.txt"), filepath.Join(dir, "new name.txt")),
		os.Symlink("README.md", filepath.Join(dir, "link"))); err != nil {
		t.Fatal(err)
	}
	statusBefore := r.git(dir, "status", "--porcelain")
	objectsBefore := filesOf(t, filepath.Join(r.repo, ".git", "objects"))

	r.term.picks = []string{name, "Apply it"}
	out := r.run("")
	if !strings.HasSuffix(r.term.status, " for other choices, a applies") {
		t.Errorf("with the diff stands %q", r.term.status)
	}

	if !strings.Contains(out, "✓ applied 14 files") {
		t.Errorf("answer = %q", out)
	}
	for _, want := range []string{
		"committed.txt · new file · +1 -0", "staged.txt · new file", "new dir/tệp b/mới.txt · new file · +3 -0",
		`with\ttab.txt`, "empty.txt · new file\n", "image.bin · new file · binary", "tool.sh · new executable file",
		"run.sh · was file, now executable file", "gone.txt · deleted · +0 -1", "link · new symbolic link",
		"new name.txt", "+tiếng Việt", ":!odd.txt · new file · +1 -0", "crlf copy.txt · new file",
	} {
		if !strings.Contains(r.term.shown, want) {
			t.Errorf("the diff lacks %q", want)
		}
	}
	if strings.Contains(r.term.shown, "debug.log") || strings.Contains(r.term.shown, "literal ") {
		t.Errorf("the diff shows an ignored file or binary data:\n%s", r.term.shown)
	}
	want := filesOf(t, dir)
	delete(want, "debug.log")
	sameFiles(t, filesOf(t, r.repo), want)
	if after := r.git(dir, "status", "--porcelain"); after != statusBefore {
		t.Errorf("looking at the worktree changed its index:\n%s\nwas\n%s", after, statusBefore)
	}
	objects := filesOf(t, filepath.Join(r.repo, ".git", "objects"))
	delete(objects, "e6/9de29bb2d1d6434b8b29ae775ad8c2e48c5391") // the empty file
	sameFiles(t, objects, objectsBefore)
	if log := r.git(r.repo, "log", "--oneline"); strings.Contains(log, "part one") {
		t.Error("applying made a commit")
	}
	if told := lastUserMessage(r.session); !strings.Contains(told, "applied the changes of task worktree "+name) {
		t.Errorf("the agent was told %q", told)
	}
}

// What the user has changed in the same places stays as it is. They hear which files that is about
// and how they come together, and can have the others.
func TestIntegrationWorktreesApplyWhatFits(t *testing.T) {
	r := newChangesRig(t)
	put(t, r.repo, "close.txt", "1\n2\n3\n4\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-qm", "more")
	name, dir := r.task()
	has := func(file, want string) {
		t.Helper()
		if raw, err := os.ReadFile(filepath.Join(r.repo, file)); string(raw) != want {
			t.Errorf("%s has %q, %v, want %q", file, raw, err, want)
		}
	}
	put(t, dir, "README.md", "from the task\n", 0o644)
	put(t, r.repo, "README.md", "the user's own edit\n", 0o644)
	before := filesOf(t, r.repo)
	way := `to get it, tell kode: "work the rest of ` + name + ` into our files"`
	r.refused("apply "+name, "README.md does not fit what is in "+r.repo+" by now, and nothing was changed there\n"+way)
	sameFiles(t, filesOf(t, r.repo), before)
	if told := r.session.History()[0].Content; !strings.Contains(told, "+from the task") {
		t.Errorf("kode is to work it in, and knows only %q", told)
	}

	put(t, dir, "a-new-file.txt", "new\n", 0o644)
	put(t, dir, "close.txt", "1\n2 of the task\n3\n4\n", 0o644)
	put(t, r.repo, "close.txt", "1\n2\n3\n4 of the user\n", 0o644)
	before = filesOf(t, r.repo)
	r.term.answers = []bool{true, false}
	if out := r.run("apply " + name); !strings.HasPrefix(out, "nothing was applied\n"+way) {
		t.Errorf("without the rest: %q", out)
	}
	if got, want := r.term.asked[len(r.term.asked)-1], "README.md does not fit what is in "+r.repo+" by now. Apply the rest (a-new-file.txt, close.txt)?"; got != want {
		t.Errorf("asked %q, want %q", got, want)
	}
	sameFiles(t, filesOf(t, r.repo), before)

	if out := r.run("apply " + name); !strings.Contains(out, "✓ applied 2 files · +2 -1 to "+r.repo+", merged with what was there\nnot applied: README.md\n"+way) || strings.Contains(out, "remove") {
		t.Errorf("the rest: %q", out)
	}
	has("README.md", "the user's own edit\n")
	has("a-new-file.txt", "new\n")
	has("close.txt", "1\n2 of the task\n3\n4 of the user\n")
	r.term.absent = true
	if out := r.run(""); !strings.Contains(out, "new since then: README.md") {
		t.Errorf("the list has %q", out)
	}
	r.term.absent = false

	// Once somebody has brought the two together, it fits, and what the task did to its mode comes too.
	put(t, dir, "README.md", "the user's own edit\nfrom the task\n", 0o755)
	if out := r.run("apply " + name); !strings.Contains(out, "✓ applied 1 file · +1 -0 to "+r.repo+", merged with what was there") {
		t.Errorf("brought together: %q", out)
	}
	has("README.md", "the user's own edit\nfrom the task\n")
	if info, err := os.Stat(filepath.Join(r.repo, "README.md")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("README.md cannot be run: %v, %v", info, err)
	}
	has("close.txt", "1\n2 of the task\n3\n4 of the user\n")
	r.hasAll(name)
}

func TestIntegrationWorktreesTakeCommits(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	r.refused("commits "+name, "no commits of its own")
	put(t, dir, "one.txt", "1\n", 0o644)
	r.git(dir, "add", "-A")
	r.git(dir, "commit", "-m", "task commit one")
	put(t, dir, "two.txt", "2\n", 0o644)
	r.refused("commits "+name, "uncommitted changes")
	r.run(name)
	if asked := r.term.asked[len(r.term.asked)-1]; !strings.Contains(asked, "Apply it") || strings.Contains(asked, "Apply its") {
		t.Errorf("with uncommitted changes in it the user is asked %q", asked)
	}
	r.git(dir, "add", "-A")
	r.git(dir, "commit", "-m", "task commit two")
	put(t, r.repo, "mine.txt", "user\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.refused("commits "+name, "commit them first")
	r.git(r.repo, "commit", "-m", "user commit")
	put(t, r.repo, "untracked.txt", "stays\n", 0o644)

	r.term.yes = false
	if out := r.run("commits " + name); out != "cancelled" {
		t.Errorf("answered no: %q", out)
	}
	if log := r.git(r.repo, "log", "--format=%s"); strings.Contains(log, "task commit") {
		t.Fatalf("answering no took the commits:\n%s", log)
	}
	r.term.yes = true
	r.term.picks = []string{"Apply its 2 commits"}
	if out := r.run(name[:len(name)-1]); !strings.Contains(out, "✓ applied 2 commits") {
		t.Errorf("answer = %q", out)
	}
	if log := r.git(r.repo, "log", "--format=%s"); log != "task commit two\ntask commit one\nuser commit\ninit\n" {
		t.Errorf("history:\n%s", log)
	}
	if got := filesOf(t, r.repo); got["one.txt"] == "" || got["two.txt"] == "" || got["untracked.txt"] == "" {
		t.Errorf("files = %v", got)
	}
}

// A file that the worktree has renamed takes along what the user changed in it, and is known by its
// new name from then on.
func TestIntegrationWorktreesApplyARenameOnce(t *testing.T) {
	r := newChangesRig(t)
	put(t, r.repo, "old.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-qm", "more")
	name, dir := r.task()
	r.git(dir, "mv", "old.txt", "new.txt")
	put(t, dir, "new.txt", "1\n2\n3\n4 of the task\n5\n6\n7\n8\n9\n", 0o644)
	put(t, r.repo, "old.txt", "1\n2\n3\n4\n5\n6 of the user\n7\n8\n9\n", 0o644)
	if out := r.run("apply " + name); !strings.Contains(out, "merged with what was there") {
		t.Errorf("applied: %q", out)
	}
	files := filesOf(t, r.repo)
	if got, want := files["new.txt"], filesOf(t, dir)["new.txt"]; got != strings.Replace(want, `6\n`, `6 of the user\n`, 1) || files["old.txt"] != "" {
		t.Errorf("new.txt is %q, and old.txt %q", got, files["old.txt"])
	}
	r.hasAll(name)
	sameFiles(t, filesOf(t, r.repo), files)
}

// git takes the last line of a file without a newline for the same one in the middle of a longer
// file, and would put what the user wrote behind it on that line.
func TestIntegrationWorktreesKeepLinesApart(t *testing.T) {
	r := newChangesRig(t)
	put(t, r.repo, "open.txt", "1\n2\n3\n4\n5\n6", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-qm", "more")
	name, dir := r.task()
	put(t, dir, "open.txt", "1\n2\n3 of the task\n4\n5\n6", 0o644)
	put(t, r.repo, "open.txt", "1\n2\n3\n4\n5\n6\n7 of the user\n", 0o644)
	kept, err := r.app.worktreesWithWork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	changes, err := r.app.changesSince(t.Context(), kept[0].taskWorktree, kept[0].start)
	if err != nil {
		t.Fatal(err)
	}
	before := filesOf(t, r.repo)
	if err := r.app.applyPatch(t.Context(), changes.patch); err == nil || !strings.Contains(err.Error(), "open.txt goes on behind what was its last line") {
		t.Errorf("the patch alone: %v", err)
	}
	sameFiles(t, filesOf(t, r.repo), before)
	r.run("apply " + name)
	if raw, err := os.ReadFile(filepath.Join(r.repo, "open.txt")); string(raw) != "1\n2\n3 of the task\n4\n5\n6\n7 of the user\n" {
		t.Errorf("open.txt is %q, %v", raw, err)
	}
}

// What kode has worked into the folder by hand is there, in whatever words.
func TestIntegrationWorktreesSeeWhatCameByHand(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "README.md", "from the task\n", 0o644)
	put(t, r.repo, "README.md", "the user's own edit\nfrom the task\n", 0o644)
	before := filesOf(t, r.repo)
	r.hasAll(name)
	sameFiles(t, filesOf(t, r.repo), before)
	r.term.absent = true
	if out := r.run(""); !strings.Contains(out, "nothing new since") {
		t.Errorf("the list has %q", out)
	}
}

// A conflict puts the branch back as it was, and never touches a cherry-pick
// the user has under way.
func TestIntegrationWorktreesTakeCommitsGoesBackOnConflict(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "fits.txt", "fits\n", 0o644)
	r.git(dir, "add", "-A")
	r.git(dir, "commit", "-m", "fits")
	put(t, dir, "README.md", "from the task\n", 0o644)
	r.git(dir, "commit", "-am", "does not fit")
	put(t, r.repo, "README.md", "from the user\n", 0o644)
	r.git(r.repo, "commit", "-am", "user commit")
	head, files := r.git(r.repo, "rev-parse", "HEAD"), filesOf(t, r.repo)

	r.refused("commits "+name, "which is as it was")
	if now := r.git(r.repo, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved from %s to %s", head, now)
	}
	if status := r.git(r.repo, "status", "--porcelain"); status != "" {
		t.Errorf("left behind:\n%s", status)
	}
	sameFiles(t, filesOf(t, r.repo), files)

	// The user stands in a cherry-pick of their own that turned out empty: git
	// status is clean and only CHERRY_PICK_HEAD tells.
	if _, err := r.app.runGit(context.Background(), "cherry-pick", "HEAD"); err == nil {
		t.Fatal("the repeated commit was picked; the test needs one that stops")
	}
	picked := r.git(r.repo, "rev-parse", "CHERRY_PICK_HEAD")
	r.refused("commits "+name, "commit them first")
	if now := r.git(r.repo, "rev-parse", "CHERRY_PICK_HEAD"); now != picked {
		t.Errorf("the user's cherry-pick is now %s, was %s", now, picked)
	}
}

// A task starts from the default branch of the remote, which can be ahead of
// the branch the user is on. What others did there is not the task's work.
func TestIntegrationWorktreesShowOnlyTheTasksWork(t *testing.T) {
	r := newChangesRig(t)
	main := strings.TrimSpace(r.git(r.repo, "branch", "--show-current"))
	r.git(r.repo, "branch", "feature")
	put(t, r.repo, "colleague.txt", "theirs\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "colleague")
	r.git(r.repo, "update-ref", "refs/remotes/origin/"+main, "HEAD")
	r.git(r.repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+main)
	r.git(r.repo, "switch", "feature")
	name, dir := r.task()
	put(t, dir, "task.txt", "mine\n", 0o644)
	r.git(dir, "add", "-A")
	r.git(dir, "commit", "-m", "task commit")

	r.term.picks = []string{"Apply its 1 commit"}
	r.run(name)
	if strings.Contains(r.term.shown, "colleague") || !strings.Contains(r.term.shown, "task.txt") {
		t.Errorf("diff:\n%s", r.term.shown)
	}
	if log := r.git(r.repo, "log", "--format=%s"); log != "task commit\ninit\n" {
		t.Errorf("history:\n%s", log)
	}
}

func TestIntegrationWorktreesRemoveAsks(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "work.txt", "work\n", 0o644)
	r.term.yes = false
	r.run("remove " + name)
	if len(r.term.asked) != 1 || !strings.Contains(r.term.asked[0], "1 file not committed · just now") {
		t.Errorf("asked %q", r.term.asked)
	}
	if _, err := os.Stat(filepath.Join(dir, "work.txt")); err != nil {
		t.Fatalf("answering no removed the worktree: %v", err)
	}
	r.term.yes = true
	r.run("remove " + name)
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the worktree is still there: %v", err)
	}
	if got := r.git(r.repo, "branch", "--list", "worktree-*"); got != "" {
		t.Errorf("branches left: %s", got)
	}
	if out := r.run(""); !strings.Contains(out, "no copies of "+r.repo) {
		t.Errorf("after removing: %q", out)
	}
}

// Without a terminal the command prints and changes nothing.
// Enter takes the first row, so that is the one that the user most likely means.
func TestIntegrationWorktreesBeginWithWhatIsNew(t *testing.T) {
	r := newChangesRig(t)
	old, oldDir := r.task()
	nothing, _ := r.task()
	late, lateDir := r.task()
	put(t, oldDir, "old.txt", "old\n", 0o644)
	put(t, lateDir, "late.txt", "late\n", 0o644)
	if err := os.Chtimes(oldDir, time.Time{}, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	order := func(when string, want ...string) {
		t.Helper()
		kept, err := r.app.worktreesWithWork(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, wt := range kept {
			got = append(got, wt.name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	order("before", late, old, nothing)
	r.run("apply " + late)
	order("with the last one applied", old, late, nothing)

	kept := []workedWorktree{{open: 1}, {own: true}}
	slices.SortStableFunc(kept, byNews)
	if !kept[0].own {
		t.Error("the worktree of this session is not the first")
	}
}

// Who reads the diff applies it from there, and is not asked once more what to do with it.
func TestIntegrationWorktreesApplyFromTheDiff(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "new.txt", "new\n", 0o644)
	r.term.picks, r.term.apply = []string{name}, true
	if out := r.run(""); !strings.Contains(out, "✓ applied 1 file") || len(r.term.asked) != 1 {
		t.Errorf("%q, asked %q", out, r.term.asked)
	}
	if raw, err := os.ReadFile(filepath.Join(r.repo, "new.txt")); string(raw) != "new\n" {
		t.Errorf("the folder has %q, %v", raw, err)
	}
}

func TestIntegrationWorktreesWithoutATerminal(t *testing.T) {
	r := newChangesRig(t)
	r.term.absent = true
	first, dir := r.task()
	put(t, dir, "first.txt", "\x1b]0;title\a evil\n", 0o644)
	second, _ := r.task()
	r.git(r.repo, "worktree", "add", filepath.Join(filepath.Dir(r.repo), "the-users-own"))

	list := r.run("")
	if !strings.Contains(list, first+"  1 file not committed") || !strings.Contains(list, second) || strings.Contains(list, "the-users-own") {
		t.Errorf("list:\n%s", list)
	}
	if out := r.run(first); !strings.Contains(out, "first.txt · new file · +1 -0") || strings.ContainsRune(out, '\x1b') {
		t.Errorf("diff: %q", out)
	}
	if out := r.run(second); !strings.Contains(out, "changes nothing") {
		t.Errorf("clean worktree: %q", out)
	}
	r.refused("general-", "2 copies are named")
	r.refused("the-users-own", "0 copies are named")
	for _, verb := range []string{"apply ", "commits ", "remove "} {
		r.refused(verb+first, "needs a terminal")
	}
	r.refused("merge "+first, "usage")
	if _, err := os.Stat(filepath.Join(r.repo, "first.txt")); err == nil {
		t.Error("a file was applied without asking")
	}
}

func TestIntegrationWorktreesCommentsReachTheAgent(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "README.md", "base\nadded line\n", 0o644)
	put(t, dir, "z.txt", "last\n", 0o644)
	r.term.commentOn = "added line"
	if out := r.run(name); !strings.Contains(out, "1 comment for kode with your next message") {
		t.Errorf("answer = %q", out)
	}
	told := lastUserMessage(r.session)
	for _, want := range []string{"<diff_comments>", "the copy " + name, "- README.md\n  > +added line\n  why this?"} {
		if !strings.Contains(told, want) {
			t.Errorf("the agent reads %q, without %q", told, want)
		}
	}
	if !slices.ContainsFunc(r.term.asked, func(q string) bool { return strings.Contains(q, "Apply it") && !strings.Contains(q, "Apply its") }) {
		t.Errorf("asked %q", r.term.asked)
	}

	// Sent, it starts the work, and nothing is asked about the worktree before.
	r.term.send, r.term.asked = true, nil
	if out := r.run(name); out != "" || len(r.term.asked) > 0 || *r.next != "Address my comments on the diff of the copy "+name+"." {
		t.Errorf("answer = %q, asked %q, %q is sent", out, r.term.asked, *r.next)
	}
}

// The programs a diff can start are set in git's config; reading a diff for
// the user starts none of them.
func TestIntegrationWorktreesRunNoDiffPrograms(t *testing.T) {
	r := newChangesRig(t)
	scripts := t.TempDir()
	mark := filepath.Join(scripts, "ran")
	put(t, scripts, "conv.sh", "#!/bin/sh\ntouch '"+mark+"'\necho converted\n", 0o755)
	r.git(r.repo, "config", "diff.evil.textconv", filepath.Join(scripts, "conv.sh"))
	r.git(r.repo, "config", "diff.external", filepath.Join(scripts, "conv.sh"))
	name, dir := r.task()
	put(t, dir, ".gitattributes", "* diff=evil\n", 0o644)
	put(t, dir, "README.md", "changed\n", 0o644)
	r.term.absent = true
	if out := r.run(name); !strings.Contains(out, "+changed") {
		t.Errorf("diff:\n%s", out)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("a program from the git config ran")
	}
}

func TestIntegrationWorktreesReadLargeAndNestedRepositories(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "a.txt", "small\n", 0o644)
	put(t, dir, "big.txt", strings.Repeat("0123456789abcdef\n", 100_000), 0o644)
	put(t, dir, "z.txt", "after it\n", 0o644)
	nested := filepath.Join(dir, "nested")
	put(t, nested, "inner.txt", "x\n", 0o644)
	r.git(nested, "init")
	r.run(name)
	for _, want := range []string{"+small", "big.txt · new file · +100000 -0\n (too long to show here)", "+after it"} {
		if !strings.Contains(r.term.shown, want) {
			t.Errorf("the diff lacks %q", want)
		}
	}
	r.run("apply " + name)
	if raw, err := os.ReadFile(filepath.Join(r.repo, "big.txt")); err != nil || !bytes.HasSuffix(raw, []byte("abcdef\n")) || len(raw) != 1_700_000 {
		t.Errorf("big.txt = %d bytes, %v", len(raw), err)
	}

	put(t, dir, "huge.txt", strings.Repeat("0123456789abcdef\n", 700_000), 0o644)
	asked := len(r.term.asked)
	r.refused("apply "+name, "too large to apply")
	if len(r.term.asked) != asked {
		t.Errorf("asked %q for what it cannot do", r.term.asked[asked:])
	}
}

func TestIntegrationWorktreeOfARunningTaskIsLeftAlone(t *testing.T) {
	srv := newTaskServer(t)
	r := newChangesRigWith(t, srv.URL, "agent:\n  background_tasks: true\n")
	res, err := r.app.Subagents.Execute(t.Context(), "task", json.RawMessage(`{"description":"d","prompt":"p","worktree":true,"background":true}`))
	if err != nil || res.IsError {
		t.Fatalf("task = %+v, %v", res, err)
	}
	dir := r.app.Subagents.BackgroundTasks()[0].Worktree
	name := filepath.Base(dir)
	put(t, dir, "half.txt", "half\n", 0o644)

	for _, verb := range []string{"apply", "commits", "remove"} {
		r.refused(verb+" "+name, "task-1 is still working in it (/bashes kill task-1 stops it)")
	}
	if out := r.run(name); !strings.Contains(r.term.shown, "+half") || !strings.Contains(out, "task-1 is still working in it") || len(r.term.asked) != 0 {
		t.Errorf("shown %q, answered %q, asked %q", r.term.shown, out, r.term.asked)
	}
	r.term.absent = true
	if out := r.run(""); !strings.Contains(out, name+"  task-1 is still working in it") {
		t.Errorf("list = %q", out)
	}
	r.term.absent = false

	if _, err := (appBackgroundAdapter{app: r.app}).KillBackground(t.Context(), "task-1"); err != nil {
		t.Fatal(err)
	}
	// What it did so far is kept, and is the user's to take or remove.
	if results := r.app.Subagents.TakeBackgroundResults(); len(results) != 1 || !strings.Contains(results[0], "worktree kept at "+dir) {
		t.Errorf("results = %q", results)
	}
	r.run("apply " + name)
	if raw, err := os.ReadFile(filepath.Join(r.repo, "half.txt")); err != nil || string(raw) != "half\n" {
		t.Errorf("half.txt = %q, %v", raw, err)
	}
	r.run("remove " + name)
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the worktree is still there: %v", err)
	}
}

// A new project has no commit yet, and git's own words for that help nobody.
func TestIntegrationAWorktreeNeedsACommit(t *testing.T) {
	t.Parallel()
	for name, repo := range map[string]bool{"a repository without a commit": true, "no repository": false} {
		base := t.TempDir()
		homeDir, dir := filepath.Join(base, "home"), filepath.Join(base, "new")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")
		inst, err := newApp(cliOptions{CWD: dir, HomeDir: homeDir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close() })
		if repo {
			if _, err := inst.runGit(t.Context(), "init", "-q"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := inst.addTaskWorktree(t.Context(), "general"); err == nil || !strings.Contains(err.Error(), "Make the first commit") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
