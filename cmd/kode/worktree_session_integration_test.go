//go:build integration

package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// openTo waits until the worktree of a session can be read, or only the session has it.
func (r *fleetRig) openTo(row fleet.Session, read bool) {
	r.t.Helper()
	r.wait(row.ID, "sharing its worktree as it should", func(row fleet.Session) bool {
		release, err := config.TryReadDir(row.Worktree)
		if err == nil {
			release()
		}
		return (err == nil) == read
	})
}

// What a session in the background has done is applied while the session stays, and what it does
// after that once more.
func TestIntegrationTheChangesOfASessionThatWaitsAreApplied(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id := r.start("WRITE the file", acceptEdits)
	row := r.waitState(id, fleet.Completed)
	r.openTo(row, true)
	name := sessionWorktreeName(id)
	c := openChangesRig(t, r.home, r.repo, r.gitIn)

	// The list names the session, and nobody takes its worktree away under it.
	w := r.webOf()
	if got := r.webRow(w, id); got.CopyFiles != 1 {
		t.Errorf("before apply: copyFiles = %d, want 1", got.CopyFiles)
	}
	if out := c.run(name); !strings.Contains(c.term.asked[0], "Apply it to "+r.repo+" | End the session and remove the copy | Leave it") {
		t.Errorf("asked %q, said %q", c.term.asked, out)
	}
	c.term.yes = false
	if out := c.run("remove " + name); out != "cancelled" || !strings.Contains(c.term.asked[len(c.term.asked)-1], "End the session "+row.Name+", and remove its copy for good, with its branch (1 file not committed · ") {
		t.Errorf("asked %q, said %q", c.term.asked, out)
	}
	c.term.yes = true
	if now := r.row(id); !now.Alive {
		t.Errorf("a no ended the session: %+v", now)
	}
	if out := c.run("apply " + name); !strings.Contains(out, "✓ applied 1 file") || !strings.Contains(out, "done with it? /worktrees remove "+name+" ends it and removes the copy") {
		t.Errorf("applied: %q", out)
	}
	if raw, err := os.ReadFile(filepath.Join(r.repo, "out.txt")); string(raw) != "written\n" {
		t.Errorf("the checkout has %q, %v", raw, err)
	}
	c.hasAll(name)
	if got := r.webRow(w, id); got.CopyFiles != 0 {
		t.Errorf("after apply: copyFiles = %d, want 0", got.CopyFiles)
	}

	// It says so wherever it says where its changes are: in the conversation, in the list, and in
	// /recap, on the page too.
	r.follow(r.webOf(), id).wait("that they are applied", func(all []fleet.Entry, _ sessionStatus) bool {
		return slices.ContainsFunc(all, func(e fleet.Entry) bool { return strings.HasPrefix(e.Text, "its changes were applied at ") })
	})
	recap := func(want string) {
		t.Helper()
		w := r.webOf()
		if _, err := w.Send(t.Context(), id, web.Message{Text: "/recap all"}); err != nil {
			t.Fatal(err)
		}
		r.follow(w, id).wait(want, func(all []fleet.Entry, _ sessionStatus) bool {
			if len(all) == 0 || all[len(all)-1].What != "/recap all" {
				return false
			}
			said := all[len(all)-1].Text
			return regexp.MustCompile(want).MatchString(said) && !strings.Contains(said, "not in the folder itself yet")
		})
	}
	listed := func(want string) {
		t.Helper()
		c.term.absent = true
		defer func() { c.term.absent = false }()
		if out := c.run(""); !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("the list has %q, want %q", out, want)
		}
	}
	listed(`1 file not committed · applied at \d\d:\d\d, nothing new since`)
	recap(`applied at \d\d:\d\d: out.txt; nothing new since`)

	// What no tool has edited was made by its commands.
	put(t, row.Worktree, "done.txt", "", 0o644)
	recap(`1 file edited: out.txt \+1 -0 · by its commands: done.txt`)
	if err := os.Remove(filepath.Join(row.Worktree, "done.txt")); err != nil {
		t.Fatal(err)
	}

	// While a turn runs, nobody gets at it.
	release := r.model.holdAnswers()
	r.send(id, "look again")
	r.waitAsked("look again")
	r.openTo(row, false)
	for _, verb := range []string{"apply", "commits", "remove"} {
		c.refused(verb+" "+name, "the session "+row.Name+" is working in it; it can be applied as soon as its turn is over, and kode stop "+id+" ends it now")
	}
	put(t, row.Worktree, "out.txt", "written\nand more\n", 0o644)
	put(t, row.Worktree, "a.txt", "short now\n", 0o644)
	release()
	r.waitState(id, fleet.Completed)
	r.openTo(row, true)
	if got := r.webRow(w, id); got.CopyFiles != 2 {
		t.Errorf("after two more changes: copyFiles = %d, want 2", got.CopyFiles)
	}
	listed(`2 files not committed · applied at \d\d:\d\d, new since then: a.txt, out.txt`)
	recap(`applied at \d\d:\d\d: out.txt; new since then: a.txt, out.txt · /worktrees in a terminal applies that to /`)

	// What is there from the first time makes room, whether it was committed or not.
	r.git("add", "-A")
	r.git("commit", "-qm", "the first part")
	if out := c.run("apply " + name); !strings.Contains(out, "✓ applied 2 files") {
		t.Errorf("applied again: %q", out)
	}
	sameFiles(t, filesOf(t, r.repo), filesOf(t, row.Worktree))
	if got := r.webRow(w, id); got.CopyFiles != 0 {
		t.Errorf("after second apply: copyFiles = %d, want 0", got.CopyFiles)
	}

	// One command ends it and takes its worktree away, and with that what was noted of it. What was said
	// stays, and belongs to the folder now.
	if out := c.run("remove " + id); out != "✓ ended the session "+row.Name+" and removed its copy · /resume "+memory.ShortSessionID(row.SessionID)+" opens its conversation" {
		t.Errorf("removed: %q", out)
	}
	for _, path := range []string{c.app.appliedPath(name), row.Worktree} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
	if _, err := r.s.store.Find(t.Context(), id); !errors.Is(err, fleet.ErrNotFound) {
		t.Errorf("it is still on the list: %v", err)
	}
	if _, err := c.app.Sessions.Find(t.Context(), c.app.Workspace.CWD, row.SessionID); err != nil {
		t.Errorf("its conversation: %v", err)
	}
}

// Nothing goes that the user was not asked about.
func TestIntegrationACopyThatHasChangedSinceTheQuestionStays(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id := r.start("WRITE the file", acceptEdits)
	row := r.waitState(id, fleet.Completed)
	r.openTo(row, true)
	c := openChangesRig(t, r.home, r.repo, r.gitIn)
	c.term.meanwhile = func() { put(t, row.Worktree, "out.txt", "late\n", 0o644) }
	c.refused("remove "+sessionWorktreeName(id), "has ended, and its copy stays: it has changed since you were asked")
	if raw, err := os.ReadFile(filepath.Join(row.Worktree, "out.txt")); string(raw) != "late\n" {
		t.Errorf("the copy has %q, %v", raw, err)
	}
}

// What the user has taken out of the folder again may be their will or a clean-up. kode asks, and says
// of no file that it is applied whose change is not there.
func TestIntegrationWorktreesAskAboutWhatWasTakenOut(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	put(t, r.repo, "cart.txt", "1\n2\n3\n4\n5\n6\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-qm", "more")
	name, dir := r.task()
	put(t, dir, "cart.txt", "1\n2\n2 of the task\n3\n4\n5\n6\n", 0o644)
	put(t, dir, "done.txt", "", 0o644)
	r.run("apply " + name)
	list := func(want string) {
		t.Helper()
		r.term.absent = true
		defer func() { r.term.absent = false }()
		if out := r.run(""); !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("the list has %q, want %q", out, want)
		}
	}
	apply := func(again bool, want string) {
		t.Helper()
		r.term.answers, r.term.asked = []bool{true, again}, nil
		if out := r.run("apply " + name); !strings.Contains(out, want) {
			t.Errorf("applied: %q, want %q", out, want)
		}
	}
	list(`applied at \d\d:\d\d, nothing new since`)

	r.git(r.repo, "checkout", "-q", "--", "cart.txt")
	if err := os.Remove(filepath.Join(r.repo, "done.txt")); err != nil {
		t.Fatal(err)
	}
	put(t, r.repo, "cart.txt", "1\n2\n3\n4\n5\n6\n7 of the user\n", 0o644)
	const gone = `not committed · applied at \d\d:\d\d, and not all of it is in the folder now: cart.txt, done.txt\n`
	list(gone)
	before := filesOf(t, r.repo)
	apply(false, "nothing was changed: cart.txt, done.txt stay as you have made them")
	if len(r.term.asked) != 2 || r.term.asked[1] != "Something that was applied before is not in cart.txt, done.txt any more. Put it in again? What you have changed there stays." {
		t.Errorf("asked %q", r.term.asked)
	}
	sameFiles(t, filesOf(t, r.repo), before)
	list(gone)

	// What is new comes without it, and nothing is said that is not so.
	put(t, dir, "new.txt", "new\n", 0o644)
	apply(false, "✓ applied 1 file · +1 -0")
	apply(false, "nothing was changed: cart.txt, done.txt stay")
	list(`applied at \d\d:\d\d, not all of it is in the folder now: cart.txt, done.txt\n`)

	apply(true, "✓ applied 2 files · +1 -0")
	if got := filesOf(t, r.repo); got["cart.txt"] != `false "1\n2\n2 of the task\n3\n4\n5\n6\n7 of the user\n"` || got["done.txt"] == "" {
		t.Errorf("files = %v", got)
	}
	list(`applied at \d\d:\d\d, nothing new since`)

	// With nothing left to apply it stays at the time when that was done.
	then := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(r.app.appliedPath(name), then, then); err != nil {
		t.Fatal(err)
	}
	r.hasAll(name)
	if info, err := os.Stat(r.app.appliedPath(name)); err != nil || !info.ModTime().Equal(then) {
		t.Errorf("the note of what was applied is of %v, %v; want %v", info.ModTime(), err, then)
	}
}

// Another session has made the same changes in the folder itself, or a part of them. kode wrote nothing
// then, or only the rest, and took all of it out once the copy went back on it.
func TestIntegrationWhatWasThereBeforeIsNotTakenBack(t *testing.T) {
	r := newChangesRig(t)
	const lines = "1\n2\n3\n4\n5\n6\n7\n8\n9\n"
	put(t, r.repo, "both.txt", lines, 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-qm", "both")
	name, dir := r.task()
	half := strings.Replace(lines, "1\n", "1\nof another session\n", 1)
	put(t, r.repo, "same.txt", "same\n", 0o644)
	put(t, r.repo, "both.txt", half, 0o644)
	put(t, dir, "same.txt", "same\n", 0o644)
	put(t, dir, "both.txt", half+"10\n", 0o644)
	put(t, dir, "own.txt", "own\n", 0o644)
	if out := r.run("apply " + name); !strings.Contains(out, "✓ applied 2 files · +2 -0") {
		t.Errorf("applied: %q", out)
	}
	r.git(dir, "checkout", "-q", "--", ".")
	r.git(dir, "clean", "-fdq")
	r.term.absent = true
	if out := r.run(""); !regexp.MustCompile(`no changes · applied at \d\d:\d\d, new since then: own.txt`).MatchString(out) {
		t.Errorf("the list has %q", out)
	}
	r.term.absent = false
	r.term.answers, r.term.asked = []bool{true}, nil
	if out := r.run("apply " + name); !strings.Contains(out, "what was applied: 1 file · +0 -1") {
		t.Errorf("taken back: %q", out)
	}
	if got := filesOf(t, r.repo); got["own.txt"] != "" || got["same.txt"] != `false "same\n"` || !strings.Contains(got["both.txt"], "of another session") {
		t.Errorf("files = %v", got)
	}
	r.refused("apply "+name, "changes nothing")

	// The same when there was nothing to write at all.
	put(t, dir, "same.txt", "same\n", 0o644)
	r.hasAll(name)
	r.git(dir, "clean", "-fdq")
	r.refused("apply "+name, "changes nothing")
	if got := filesOf(t, r.repo); got["same.txt"] == "" {
		t.Errorf("files = %v", got)
	}
}

// A file that the session has deleted since reads like one that it has made, unless it says so.
func TestIntegrationADeletedFileIsNamedAsSuch(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "new.txt", "new\n", 0o644)
	r.run("apply " + name)
	if err := os.Remove(filepath.Join(dir, "README.md")); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "second.txt", "new\n", 0o644)
	r.term.absent = true
	if out := r.run(""); !regexp.MustCompile(`applied at \d\d:\d\d, new since then: README.md \(deleted\), second.txt`).MatchString(out) {
		t.Errorf("the list has %q", out)
	}
}

// A session that goes back on what was applied from it takes it out of the folder the same way, and
// the user's own work there stays.
func TestIntegrationWorktreesTakeBackWhatWasApplied(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "README.md", "from the task\n", 0o644)
	put(t, dir, "new.txt", "new\n", 0o644)
	r.run("apply " + name)
	put(t, r.repo, "mine.txt", "mine\n", 0o644)
	r.git(dir, "checkout", "-q", "--", ".")
	r.git(dir, "clean", "-fdq")
	r.term.absent = true
	if out := r.run(""); !regexp.MustCompile(`no changes · applied at \d\d:\d\d, new since then: README.md, new.txt`).MatchString(out) {
		t.Errorf("the list has %q", out)
	}
	r.term.absent = false
	r.term.picks = []string{name, "Take back out of " + r.repo + " what was applied"}
	r.term.answers, r.term.asked = []bool{true}, nil
	if out := r.run(""); !strings.Contains(out, "✓ took back out of "+r.repo+" what was applied: 2 files · +1 -2") {
		t.Errorf("taken back: %q", out)
	}
	if !strings.HasSuffix(r.term.asked[len(r.term.asked)-1], " (README.md, new.txt)? What you have changed there stays.") {
		t.Errorf("asked %q", r.term.asked)
	}
	if status := r.git(r.repo, "status", "--porcelain"); status != "?? mine.txt\n" {
		t.Errorf("git status:\n%s", status)
	}
	r.refused("apply "+name, "changes nothing")
	r.term.absent = true
	if out := r.run(""); strings.Contains(out, "applied at") {
		t.Errorf("then the list has %q", out)
	}
}

// git says nothing of a file in a submodule that is not there as a repository, as in a new worktree.
// Whoever takes over the rest has to hear of it before they remove the worktree.
func TestIntegrationWorktreesNameTheSubmodulesTheyLeaveOut(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	r.git(r.repo, "update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(r.git(r.repo, "rev-parse", "HEAD"))+",mô đun")
	put(t, r.repo, ".gitmodules", "[submodule \"m\"]\n\tpath = mô đun\n\turl = ./m\n", 0o644)
	r.git(r.repo, "add", ".gitmodules")
	r.git(r.repo, "commit", "-qm", "with a submodule")
	name, dir := r.task()
	put(t, dir, "mô đun/in.txt", "in it\n", 0o644)
	put(t, dir, "out.txt", "out of it\n", 0o644)
	out := r.run("apply " + name)
	if asked := r.term.asked[0]; !strings.Contains(asked, "(1 file · +1 -0 · kode does not look into 1 submodule)") {
		t.Errorf("asked %q", asked)
	}
	if !strings.Contains(out, "not applied: the files in mô đun, a submodule, which kode does not look into; they are in "+dir) || strings.Contains(out, "remove") {
		t.Errorf("applied: %q", out)
	}
	r.term.absent = true
	if out := r.run(""); !strings.Contains(out, "2 files not committed") || !strings.Contains(out, "nothing new since · kode does not look into mô đun") {
		t.Errorf("the list has %q", out)
	}
}

// A turn waits for somebody who just reads what the one before has left.
func TestIntegrationATurnWaitsForWhoReadsTheWorktree(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id := r.start("WRITE the file", acceptEdits)
	row := r.waitState(id, fleet.Completed)
	r.openTo(row, true)
	release, err := config.TryReadDir(row.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	r.send(id, "look again")
	time.Sleep(300 * time.Millisecond)
	if n := len(r.model.requests("look again")); n != 0 {
		t.Errorf("the turn began while somebody read: %d requests", n)
	}
	release()
	r.waitAsked("look again")
}

// What the user edited since keeps the changes of a session out, and nothing is lost.
func TestIntegrationWorktreesApplyAgainChangesNothingWhenItDoesNotFit(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "README.md", "from the task\n", 0o644)
	put(t, dir, "new.txt", "new\n", 0o644)
	r.run("apply " + name)

	// The first part can be taken out, and the second does not fit then.
	put(t, dir, "mine.txt", "the task has one now\n", 0o644)
	put(t, r.repo, "mine.txt", "and so has the user\n", 0o644)
	before := filesOf(t, r.repo)
	r.refused("apply "+name, "mine.txt does not fit what is in "+r.repo+" by now, and nothing was changed there")
	sameFiles(t, filesOf(t, r.repo), before)

	// The user has gone on with the first part. It is theirs now, and nothing new has come.
	put(t, r.repo, "mine.txt", "the task has one now\n", 0o644)
	put(t, r.repo, "README.md", "from the task, and better\n", 0o644)
	before = filesOf(t, r.repo)
	r.term.asked = nil // the line is not as it came, but would not fit there either, so there is nothing to ask about it
	if out := r.run("apply " + name); out != "nothing was changed: README.md stays as you have made it" || len(r.term.asked) != 1 {
		t.Errorf("with a better one: %q", out)
	}
	sameFiles(t, filesOf(t, r.repo), before)
	put(t, dir, "README.md", "from the task, in another way\n", 0o644)
	r.refused("apply "+name, "README.md does not fit what is in "+r.repo+" by now, and nothing was changed there")
	sameFiles(t, filesOf(t, r.repo), before)

	// The user has thrown it away: it comes as if for the first time.
	r.git(r.repo, "checkout", "-q", "--", ".")
	r.git(r.repo, "clean", "-fdq")
	if out := r.run("apply " + name); strings.Contains(out, "in place of") {
		t.Errorf("it took something for the changes: %q", out)
	}
	sameFiles(t, filesOf(t, r.repo), filesOf(t, dir))
}

// What was applied before makes room for what comes now, and the mode that the user has given a file
// since is not a part of it.
func TestIntegrationWorktreesApplyAgainKeepsModes(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "README.md", "from the task\n", 0o644)
	r.run("apply " + name)
	if err := os.Chmod(filepath.Join(r.repo, "README.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "README.md", "from the task, and better\n", 0o644)
	r.run("apply " + name)
	if got := filesOf(t, r.repo)["README.md"]; !strings.Contains(got, "better") || !strings.HasPrefix(got, "true") {
		t.Errorf("README.md is %s", got)
	}
}

// Commits that the checkout has are not taken twice, also when they are copies there.
func TestIntegrationWorktreesTakeOnlyTheNewCommits(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	name, dir := r.task()
	commit := func(dir, file string) {
		put(t, dir, file, file+"\n", 0o644)
		r.git(dir, "add", "-A")
		r.git(dir, "commit", "-m", file)
	}
	commit(dir, "one.txt")
	commit(dir, "two.txt")
	commit(r.repo, "mine.txt") // so that they arrive as copies
	r.git(r.repo, "switch", "-q", "--detach")
	r.refused("commits "+name, r.repo+" is on no branch, and commits that are on none get lost; git switch -c <name> makes one")
	r.git(r.repo, "switch", "-q", "-")
	r.git(r.repo, "-c", "sequence.editor=sed -i.bak 1s/pick/edit/", "rebase", "-q", "-i", "HEAD~1")
	r.refused("commits "+name, r.repo+" is in the middle of a rebase; finish it first, or apply the changes instead")
	r.git(r.repo, "rebase", "--quit")
	r.git(r.repo, "switch", "-q", "main")
	r.run("commits " + name)
	r.refused("commits "+name, "has all of its commits already")
	commit(dir, "three.txt")
	if out := r.run("commits " + name); !strings.Contains(out, "✓ applied 1 commit ") {
		t.Errorf("then: %q", out)
	}
	if log := r.git(r.repo, "log", "--format=%s", "-4"); log != "three.txt\ntwo.txt\none.txt\nmine.txt\n" {
		t.Errorf("the branch has\n%s", log)
	}
	// What is not in a commit yet comes with apply, without what the commits brought.
	put(t, dir, "four.txt", "4\n", 0o644)
	r.run("apply " + name)
	if status := r.git(r.repo, "status", "--porcelain"); status != "?? four.txt\n" {
		t.Errorf("git status:\n%s", status)
	}
}

// Who starts kode only to take over what a session did has had no conversation there, and kode -c
// goes on with the one before.
func TestIntegrationWorktreesBeginNoConversation(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "new.txt", "new\n", 0o644)
	r.run("apply " + name)
	if list, err := r.app.Sessions.ListByCWD(t.Context(), r.app.Workspace.CWD, 9); err != nil || len(list) != 0 {
		t.Errorf("saved: %+v, %v", list, err)
	}
	if hist := r.session.History(); len(hist) != 1 || !strings.Contains(hist[0].Content, "The user applied the changes") {
		t.Errorf("the model hears %+v", hist)
	}
}

// Nothing arrives that the user has not seen.
func TestIntegrationWorktreesApplyWhatWasShown(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	name, dir := r.task()
	put(t, dir, "new.txt", "new\n", 0o644)
	kept, err := r.app.worktreesWithWork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wt, err := findWorktree(kept, name)
	if err != nil {
		t.Fatal(err)
	}
	shown, err := r.app.changesSince(t.Context(), wt.taskWorktree, wt.start)
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "later.txt", "later\n", 0o644)
	if _, err := r.apply(t.Context(), wt, shown); err == nil || !strings.Contains(err.Error(), "has changed since you looked at it") {
		t.Errorf("apply: %v", err)
	}
	if status := r.git(r.repo, "status", "--porcelain"); status != "" {
		t.Errorf("git status:\n%s", status)
	}
}

// Work in the folder of the user is where they look for it, but nobody has committed it yet.
func TestIntegrationTheRecapSaysWhatIsNotCommitted(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	r.app.sessionID = func() string { return "one" }
	r.app.diary = &diary{dir: t.TempDir(), session: r.app.sessionID, clean: scrubSecretsOnly, now: time.Now}
	recap := func() string { return r.app.story(t.Context(), true, time.Now()).lay(100) }
	const heading = "where its changes are\n  "
	here := "in " + r.repo + ", not committed: "
	for _, name := range []string{"deep/one.txt", "two.txt", "gone.txt", ":!odd name.txt", "README.md", "/elsewhere/x.txt"} {
		r.app.diary.note(happened{Kind: diaryFile, What: name, Added: 1})
	}
	if got := recap(); strings.Contains(got, heading) {
		t.Errorf("with nothing to commit:\n%s", got)
	}
	put(t, r.repo, "deep/one.txt", "1\n", 0o644)
	put(t, r.repo, "two.txt", "2\n", 0o644)
	put(t, r.repo, "mine.txt", "of the user\n", 0o644)
	const others = " · changed meanwhile, by a command or by you: mine.txt" // kode cannot know which
	if got := recap(); !strings.Contains(got, heading+here+"deep/one.txt, two.txt"+others) {
		t.Errorf("with two new files:\n%s", got)
	}
	goal := &goalLoop{pin: noPin, app: r.app, sessionID: "one", goal: "all is well", began: time.Now().Add(-time.Minute), since: time.Now().Add(-time.Minute)}
	if got := goal.end("reached"); !strings.HasSuffix(got, "\nits changes are "+here+"deep/one.txt, two.txt"+others+" · /diff shows all changes") {
		t.Errorf("the goal ends with %q", got)
	}
	goal.goal, goal.began, goal.since = "one that has changed nothing", time.Now(), time.Now().Add(time.Minute)
	if got := goal.end("reached"); strings.Contains(got, "its changes") {
		t.Errorf("the next goal ends with %q", got)
	}
	r.app.diary.note(happened{Kind: diaryFile, What: "two.txt", Added: 1, Sum: fileSum([]byte("2\n"))})
	if got := recap(); strings.Contains(got, "changed again") {
		t.Errorf("with a file as kode has left it:\n%s", got)
	}
	put(t, r.repo, "two.txt", "of another session\n", 0o644)
	if got := recap(); !strings.Contains(got, here+"deep/one.txt, two.txt (changed again since its edit)"+others) {
		t.Errorf("with a file that is another now:\n%s", got)
	}
	r.app.diary.note(happened{Kind: diaryBack, What: "two.txt", Added: 1}) // put back to a state between two edits
	if got := recap(); strings.Contains(got, "changed again") {
		t.Errorf("after a rewind:\n%s", got)
	}
	put(t, r.repo, ":!odd name.txt", "3\n", 0o644)
	put(t, r.repo, "README.md", "changed\n", 0o644)
	if got := recap(); !strings.Contains(got, "not committed: README.md, :!odd name.txt, deep/one.txt and 1 more") {
		t.Errorf("with four files:\n%s", got)
	}
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-qm", "all of it")
	if got := recap(); strings.Contains(got, heading) {
		t.Errorf("once all is committed:\n%s", got)
	}

	// A folder that was added may have files of the same names.
	added := filepath.Join(filepath.Dir(r.repo), "added")
	put(t, added, "two.txt", "2\n", 0o644)
	put(t, added, "three.txt", "3\n", 0o644)
	r.app.diary.note(happened{Kind: diaryFile, What: filepath.Join(added, "two.txt"), Added: 1})
	r.app.diary.note(happened{Kind: diaryFile, What: filepath.Join(added, "three.txt"), Added: 1})
	r.app.diary.note(happened{Kind: diaryBack, What: filepath.Join(added, "three.txt")})
	outside := "outside " + r.repo + ": " + filepath.Join(added, "two.txt")
	if got := recap(); !strings.Contains(got, heading+outside) || strings.Contains(got, "three.txt") {
		t.Errorf("with a file in another folder:\n%s", got)
	}
	put(t, r.repo, "two.txt", "2 again\n", 0o644)
	goal.goal, goal.began, goal.since = "both", time.Now(), time.Now().Add(-time.Minute)
	if got := goal.end("reached"); !strings.HasSuffix(got, "\nits changes are "+here+"two.txt · "+outside+" · /diff session shows them") {
		t.Errorf("the goal with both ends with %q", got)
	}
}
