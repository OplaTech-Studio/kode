//go:build integration

package main

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/web"
)

const fleetSecret = "sk-integration-0123456789abcdefghij"

// newProcessRig has background sessions that are processes of their own, in a
// real git repository.
func newProcessRig(t *testing.T, extra string) *fleetRig {
	t.Helper()
	r := newFleetRig(t, extra)
	// The test binary is kode for the processes that it starts.
	if err := os.WriteFile(filepath.Join(r.home, ".env"), []byte("KODE_API_KEY=sk-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.s.extraEnv = []string{execMainEnv + "=1", "KODE_HOME=" + r.home, "GORACE=atexit_sleep_ms=0"}
	r.s.launch, r.s.kill = r.s.startProcess, syscall.Kill
	r.git("init", "-q", "-b", "main")
	r.git("add", "-A")
	r.git("commit", "-qm", "one")
	return r
}

func (r *fleetRig) git(args ...string) string {
	r.t.Helper()
	return r.gitIn(r.repo, args...)
}

func (r *fleetRig) gitIn(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %q: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func acceptEdits(d *dispatch) { d.opts.PermissionMode = "acceptEdits" }

func TestIntegrationSessionsWorkInWorktreesOfTheirOwn(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	one, two := r.start("WRITE as one", acceptEdits), r.start("WRITE as two", acceptEdits)
	a, b := r.waitState(one, fleet.Completed), r.waitState(two, fleet.Completed)
	if a.Worktree == b.Worktree || a.Branch != "worktree-session-"+one || filepath.Dir(a.Worktree) != filepath.Dir(b.Worktree) {
		t.Fatalf("worktrees %s and %s, branch %s", a.Worktree, b.Worktree, a.Branch)
	}
	for _, row := range []fleet.Session{a, b} {
		if raw, err := os.ReadFile(filepath.Join(row.Worktree, "out.txt")); string(raw) != "written\n" {
			t.Errorf("%s has %q, %v", row.Worktree, raw, err)
		}
	}
	if status := r.git("status", "--porcelain"); status != "" {
		t.Errorf("the checkout changed: %s", status)
	}
	const inCopyOnly = "out.txt changed, in the copy only. To apply it, type /worktrees in kode on the computer."
	r.follow(r.webOf(), one).wait("where its changes are", func(all []fleet.Entry, _ sessionStatus) bool {
		if len(all) == 0 {
			return false
		}
		last := all[len(all)-1]
		return last.Kind == fleet.EntryNote && last.Text == inCopyOnly
	})
	if folders, err := r.webOf().Folders(t.Context()); err != nil || len(folders) != 1 || !folders[0].Copy {
		t.Errorf("the page is told of %+v, %v", folders, err)
	}
	if _, err := r.webOf().Send(t.Context(), one, web.Message{Text: "/recap all"}); err != nil {
		t.Fatal(err)
	}
	r.follow(r.webOf(), one).wait("the words for somebody without a terminal", func(all []fleet.Entry, _ sessionStatus) bool {
		if len(all) == 0 || all[len(all)-1].What != "/recap all" {
			return false
		}
		return all[0].Text == "kode works in a copy of "+r.repo+". Nothing changes in the folder itself until you apply it." &&
			strings.Contains(all[len(all)-1].Text, recapPlace+"\n  "+inCopyOnly)
	})
	terminal := r.attach(one)
	waitForPlain(t, terminal.seen, "1 changed file (out.txt) in a copy of ") // and the folder, which may be longer than a line
	waitForPlain(t, terminal.seen, "and not in the folder itself yet · /diff shows it · /worktrees applies it")
	terminal.typed <- "!"
	waitForPlain(t, terminal.seen, "bash mode in the copy of ")
	terminal.typed <- "\x7f" // esc and the next key would be one
	if seen := terminal.seen.String(); strings.Contains(stripANSI(seen), filepath.Dir(a.Worktree)) {
		t.Errorf("the place of kode's copy is no help:\n%s", seen)
	}
	terminal.typed <- pressLeft
	terminal.leaves()

	// What was not committed survives the row, and so does what was.
	if _, err := r.s.remove(t.Context(), r.row(one)); err == nil || !strings.Contains(err.Error(), "still runs") {
		t.Errorf("removed while it runs: %v", err)
	}
	r.gitIn(b.Worktree, "add", "-A")
	r.gitIn(b.Worktree, "commit", "-qm", "two")
	for id, why := range map[string]string{one: "1 file not committed", two: "1 commit of its own"} {
		row := r.row(id)
		if _, err := r.s.stop(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		said, err := r.s.remove(t.Context(), r.row(id))
		if err != nil || !strings.Contains(said, why) || !strings.Contains(said, row.Worktree) {
			t.Errorf("removed: %q, %v; want %q", said, err, why)
		}
		if _, err := os.Stat(filepath.Join(row.Worktree, "out.txt")); err != nil {
			t.Errorf("work is lost: %v", err)
		}
	}
	if rows, err := r.s.store.List(t.Context()); len(rows) != 0 || err != nil {
		t.Errorf("%d rows are left, %v", len(rows), err)
	}
}

func TestIntegrationACleanWorktreeGoesAndTheConversationStays(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	sub := filepath.Join(r.repo, "deep", "er")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r.git("add", "-A")
	r.git("commit", "-qm", "deep")
	id := r.start("just look", func(d *dispatch) { d.opts.CWD = sub })
	row := r.waitState(id, fleet.Completed)
	if row.CWD != filepath.Join(row.Worktree, "deep", "er") || row.Origin != sub {
		t.Errorf("it works in %s, from %s", row.CWD, row.Origin)
	}
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	if said, err := r.s.remove(t.Context(), r.row(id)); err != nil || strings.Contains(said, "worktree") {
		t.Errorf("removed: %q, %v", said, err)
	}
	if _, err := os.Stat(row.Worktree); !os.IsNotExist(err) || strings.Contains(r.git("branch"), row.Branch) {
		t.Errorf("the worktree or its branch is left: %v", err)
	}
	ws, err := config.ResolveWorkspace(sub, r.home)
	if err != nil {
		t.Fatal(err)
	}
	db := sqlite.NewLazy(ws.StateDBPath, allStateMigrations())
	defer func() { _ = db.Close() }()
	if found, err := memory.NewSessionStore(db).Find(t.Context(), sub, row.SessionID); err != nil || found.MessageCount != 2 {
		t.Errorf("the conversation is not where the session was started: %+v, %v", found, err)
	}
}

func TestIntegrationARepositoryWithoutACommitStartsNothing(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	empty := filepath.Join(filepath.Dir(r.repo), "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	r.gitIn(empty, "init", "-q")
	d := dispatch{opts: cliOptions{CWD: empty}, prompt: "do it"}
	if _, err := r.s.start(t.Context(), d); err == nil || !strings.Contains(err.Error(), "no commit") || !r.s.store.Empty() {
		t.Errorf("started: %v", err)
	}
}

func (r *fleetRig) killAt(id, task string, requests int) {
	r.t.Helper()
	r.wait(id, "at work", func(fleet.Session) bool { return len(r.model.requests(task)) >= requests })
	row := r.row(id)
	if !isUp(row) {
		r.t.Fatalf("no process to kill: %+v", row)
	}
	if err := syscall.Kill(row.PID, syscall.SIGKILL); err != nil {
		r.t.Fatal(err)
	}
	r.wait(id, "dead", func(row fleet.Session) bool { return !row.Alive })
}

func TestIntegrationAKilledSessionGoesOnFromItsTranscript(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id := r.start("walk steps=8")
	other := r.start("another one steps=8")
	r.killAt(id, "walk", 3)
	if row := r.row(id); row.State != fleet.Stopped || !row.CutOff || !strings.HasPrefix(row.Summary, "its process ended in the middle of a turn") {
		t.Errorf("a killed session is %s: %q", row.State, row.Summary)
	}
	r.waitState(other, fleet.Completed) // it does not notice
	before := len(r.model.requests("walk"))
	r.opens(id)
	r.waitState(id, fleet.Completed)
	asks := r.model.requests("walk")
	var results []int
	for _, a := range asks {
		results = append(results, a.results)
		if len(a.users) != 1 {
			t.Errorf("the model got the messages %q", a.users)
		}
	}
	// Only the request that was under way is made again.
	if !slices.IsSorted(results) || results[len(results)-1] != 8 || len(results) > 10 || len(results) <= before {
		t.Errorf("requests after %v results, %d of them before the kill", results, before)
	}
}

// A process that is killed while the session waits has no last word. What it waited for is on
// the disk, and the next one waits on, or sees that the time has passed.
func TestIntegrationWhatWaitsOutlivesAKilledProcess(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	waits := func(id, what string) fleet.Session {
		t.Helper()
		return r.wait(id, what, func(row fleet.Session) bool {
			return row.State == fleet.Working && !row.InTurn && strings.HasPrefix(row.Summary, what)
		})
	}
	id := r.start("WAKE me")
	row := waits(id, "looks again at ")
	r.killAt(id, "WAKE", 2)
	r.opens(id)
	waits(id, "looks again at ")
	r.killAt(id, "WAKE", 2)
	r.keeper().keep(keptWake, row.SessionID, savedWake{Why: "the build", Due: time.Now().Add(-time.Minute)})
	r.opens(id)
	r.wait(id, "awake", func(fleet.Session) bool { return r.model.heard("You wait for: the build") })

	id = r.start("/goal name every flag")
	waits(id, "goes on at ") // the model only talks, so its turns come slowly by now
	r.killAt(id, "name every flag", 1)
	before := len(r.model.requests(""))
	r.opens(id)
	r.wait(id, "at its goal", func(fleet.Session) bool { return len(r.model.requests("")) > before })
}

// A logout or a shutdown ends every process with a signal. Nobody asked for the end
// of the turn, so the next process goes on with it.
func TestIntegrationASignalDoesNotEndTheTurn(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("walk steps=3")
	r.waitAsked("walk")
	if err := syscall.Kill(r.row(id).PID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	r.wait(id, "ended", func(row fleet.Session) bool { return !row.Alive })
	if row := r.row(id); row.State != fleet.Stopped || !row.InTurn {
		t.Errorf("it is %s, in a turn %v: %s", row.State, row.InTurn, row.Summary)
	}
	release()
	if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
	r.waitState(id, fleet.Completed)
	asks := r.model.requests("walk")
	if last := asks[len(asks)-1]; last.results != 3 || len(last.users) != 1 || len(asks) != 5 {
		t.Errorf("%d requests, the last with %d results and the messages %q", len(asks), last.results, last.users)
	}
}

// A session that hangs is stopped with a signal. It was the user who stopped it, so
// nothing goes on with its turn.
func TestIntegrationAStopEndsTheTurnOfASessionThatHangs(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	r.s.patience = 500 * time.Millisecond
	defer r.model.holdAnswers()()
	id := r.start("walk steps=3")
	r.waitAsked("walk")
	if err := syscall.Kill(r.row(id).PID, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if said, err := r.s.stop(t.Context(), r.row(id)); err != nil || !strings.HasPrefix(said, "stopped") {
		t.Fatal(said, err)
	}
	if row := r.row(id); row.Alive || row.InTurn || row.State != fleet.Stopped || row.Summary != "stopped by you" {
		t.Errorf("it is %+v", row)
	}
	if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := len(r.model.requests("walk")); n != 1 {
		t.Errorf("%d requests, the turn went on", n)
	}
}

// A reply is taken by a process that dies before it saved, and one more waits.
func TestIntegrationNoReplyIsLostOrRepeated(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id := r.start("begin")
	r.waitState(id, fleet.Completed)
	release := r.model.holdAnswers()
	r.send(id, "the first reply")
	r.killAt(id, "the first reply", 1)
	if err := r.s.store.Send(t.Context(), id, fleet.Message{Text: "the second reply"}); err != nil {
		t.Fatal(err)
	}
	release()
	for range 3 { // however often it is started
		if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
			t.Fatal(err)
		}
	}
	r.wait(id, "done", func(row fleet.Session) bool {
		return row.State == fleet.Completed && len(r.model.requests("the second reply")) > 0
	})
	last := r.model.requests("the second reply")
	users := strings.Join(last[len(last)-1].users, "|")
	if strings.Count(users, "the first reply") != 1 || strings.Count(users, "the second reply") != 1 || !strings.HasPrefix(users, "begin|") {
		t.Errorf("the conversation has the messages %q", users)
	}
}

func TestIntegrationProcessesThatCompeteForASession(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	launch := r.s.launch
	r.s.launch = func(ctx context.Context, row fleet.Session) error {
		for range 4 {
			if err := launch(ctx, row); err != nil {
				return err
			}
		}
		return nil
	}
	id := r.start("once steps=3")
	r.waitState(id, fleet.Completed)
	time.Sleep(time.Second) // for those that came too late
	if n := len(r.model.requests("once")); n != 4 {
		t.Errorf("%d requests, want those of one process", n)
	}
	events, err := r.s.store.Events(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	started := 0
	for _, e := range events {
		if e.Kind == "started" {
			started++
		}
	}
	if started != 1 {
		t.Errorf("%d processes had the session", started)
	}
}

func TestIntegrationSecretsReachTheSessionAndNothingElse(t *testing.T) {
	r := newProcessRig(t, "")
	if err := os.Remove(filepath.Join(r.home, ".env")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KODE_API_KEY", fleetSecret)
	id := r.start("walk steps=3")
	row := r.waitState(id, fleet.Completed)
	r.model.mu.Lock()
	if !r.model.keys["Bearer "+fleetSecret] || len(r.model.keys) != 1 {
		t.Errorf("the model was given the keys %v", r.model.keys)
	}
	r.model.mu.Unlock()
	shown, err := exec.CommandContext(t.Context(), "ps", "eww", "-p", strconv.Itoa(row.PID)).CombinedOutput()
	if err != nil {
		t.Fatalf("ps: %v\n%s", err, shown)
	}
	if !strings.Contains(string(shown), sessionCommand+" "+id) || strings.Contains(string(shown), fleetSecret) {
		t.Errorf("the process shows %s", shown)
	}
	err = filepath.WalkDir(r.home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path)
		if strings.Contains(string(raw), fleetSecret) {
			t.Errorf("%s holds the secret", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(r.home, "fleet"), r.s.store.Dir(id)} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v", path, info.Mode(), err)
		}
	}
}

// Whoever cleans up by hand deletes directories. The commits of the session are
// on its branch then, and the next start works on from there.
func TestIntegrationADeletedWorktreeComesBackWithItsCommits(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id := r.start("WRITE as one", acceptEdits)
	row := r.waitState(id, fleet.Completed)
	r.gitIn(row.Worktree, "add", "-A")
	r.gitIn(row.Worktree, "commit", "-qm", "the work of an hour")
	commit := r.gitIn(row.Worktree, "rev-parse", "HEAD")
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(row.Worktree); err != nil {
		t.Fatal(err)
	}
	r.send(id, "look again")
	r.wait(id, "at work again", func(row fleet.Session) bool {
		return row.Summary == "Did: look again" || row.State == fleet.Failed
	})
	if now := r.row(id); now.State != fleet.Completed || r.gitIn(row.Worktree, "rev-parse", "HEAD") != commit {
		t.Errorf("it is %s: %s", now.State, now.Summary)
	}
	if on := r.git("branch", "--format=%(refname:short)", "--contains", commit); on != row.Branch {
		t.Errorf("the commit is on %q, want %s", on, row.Branch)
	}
}

// A branch that is in use elsewhere, or a directory in the way, stops the session
// and stays as it is.
func TestIntegrationNothingThatWasThereIsRemoved(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	a, err := newApp(cliOptions{HomeDir: r.home, CWD: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	r.git("switch", "-qc", "worktree-taken")
	r.git("commit", "-q", "--allow-empty", "-m", "elsewhere")
	if wt, err := a.addWorktree(t.Context(), "taken", "HEAD"); err == nil {
		t.Errorf("a branch is checked out twice, also in %s", wt.dir)
	}
	r.git("switch", "-q", "main")
	if on := r.git("log", "-1", "--format=%s", "worktree-taken"); on != "elsewhere" {
		t.Errorf("the branch has %q", on)
	}
	base, err := a.worktreesDir()
	if err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(base, "full", "mine")
	if err := os.MkdirAll(mine, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := a.addWorktree(t.Context(), "full", "HEAD"); err == nil {
		t.Error("a worktree was made over a directory")
	}
	if _, err := os.Stat(mine); err != nil || strings.Contains(r.git("branch"), "worktree-full") {
		t.Errorf("the directory: %v, branches %s", err, r.git("branch"))
	}
}

// What stays after a session left the list is resumed as the message says, from
// wherever the user is.
func TestIntegrationTheConversationIsResumedAsItIsSaid(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	for name, tc := range map[string]struct {
		prompt string
		before func(row fleet.Session)
		where  func(row fleet.Session) string
	}{
		"with work in its worktree": {"WRITE it", func(fleet.Session) {}, func(row fleet.Session) string { return " --cwd " + row.CWD }},
		"without its worktree": {"look at it", func(row fleet.Session) {
			if err := os.RemoveAll(row.Worktree); err != nil {
				t.Fatal(err)
			}
		}, func(row fleet.Session) string { return " --cwd " + row.Origin }}, // the shell is somewhere else
	} {
		id := r.start(tc.prompt, acceptEdits)
		row := r.waitState(id, fleet.Completed)
		if _, err := r.s.stop(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		tc.before(row)
		said, err := r.s.remove(t.Context(), r.row(id))
		want := "kode" + tc.where(row) + " --resume " + memory.ShortSessionID(row.SessionID) + " "
		if err != nil || !strings.Contains(said, want) {
			t.Errorf("%s: %q, %v; want %q", name, said, err, want)
			continue
		}
		opts, err := parseFlags(strings.Fields(want)[1:])
		if err != nil {
			t.Fatal(err)
		}
		opts.HomeDir, opts.PrintPrompt = r.home, "hello again"
		if opts.CWD == "" {
			opts.CWD = r.repo
		}
		var out, errOut strings.Builder
		if err := runApp(t.Context(), opts, strings.NewReader(""), &out, &errOut); err != nil {
			t.Errorf("%s: %q does not work: %v", name, want, err)
		}
	}
}

// A session that works in a worktree is found from the folder that it was started for, and opened
// where it runs, as its files are there.
func TestIntegrationResumeFindsASessionInAWorktree(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	r.trusts()
	id := r.start("WRITE the file", acceptEdits)
	row := r.waitState(id, fleet.Completed)
	if row.Worktree == "" {
		t.Fatal("it has no worktree, so this shows nothing")
	}
	for name, open := range map[string]func(s *leavingSession){
		"from the list": func(s *leavingSession) {
			s.send("/resume\r")
			waitForPlain(t, s.out, "Resume a session")
			waitForPlain(t, s.out, "WRITE the file")
			s.send("\r")
		},
		"by its words": func(s *leavingSession) {
			s.send("/resume search the file\r")
			waitForPlain(t, s.out, "Sessions with the file")
			s.send("\r")
		},
		"by its id": func(s *leavingSession) { s.send("/resume " + row.SessionID + "\r") },
	} {
		s := r.open()
		open(s)
		s.ends()
		if s.after != (afterwards{attach: id, list: true}) {
			t.Errorf("%s: afterwards %+v", name, s.after)
		}
	}
	s := r.open()
	s.send("/resume delete " + row.SessionID + "\r")
	waitForPlain(t, s.out, "1. Yes")
	s.answer("1", "kode rm "+id)
	s.send("\x04")
	s.ends()
}

// What another session has made comes into the folder of the user too, and not into the worktree of
// the session in which it is asked for.
func TestIntegrationASessionBringsTheChangesOfAnotherHome(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id, other := r.start("WRITE the file", acceptEdits), r.start("WRITE as another one", acceptEdits)
	here, there := r.waitState(id, fleet.Completed), r.waitState(other, fleet.Completed)
	put(t, there.Worktree, "two.txt", "two\n", 0o644)
	if err := os.Remove(filepath.Join(there.Worktree, "out.txt")); err != nil {
		t.Fatal(err)
	}
	r.openTo(there, true)
	a := r.attach(id)
	waitForPlain(t, a.seen, "/worktrees applies it")
	a.typed <- "/worktrees apply " + filepath.Base(there.Worktree) + "\r"
	waitForPlain(t, a.seen, "Apply the changes of "+there.Name+" (1 file · +1 -0) to")
	time.Sleep(dialogQuiet + 200*time.Millisecond) // a key that comes earlier is not meant for it
	a.typed <- "1"
	waitForPlain(t, a.seen, "✓ applied 1 file")
	a.typed <- pressLeft
	a.leaves()
	if raw, err := os.ReadFile(filepath.Join(r.repo, "two.txt")); string(raw) != "two\n" {
		t.Errorf("the folder has %q, %v", raw, err)
	}
	if status := r.gitIn(here.Worktree, "status", "--porcelain"); status != "?? out.txt" {
		t.Errorf("the worktree of the session that it was asked in has changed: %q", status)
	}

	// Who starts kode in such a worktree has no folder that it could mean.
	c := openChangesRig(t, r.home, here.Worktree, r.gitIn)
	c.refused("apply "+filepath.Base(there.Worktree), "type /worktrees in your own folder")
	if status := r.gitIn(here.Worktree, "status", "--porcelain"); status != "?? out.txt" {
		t.Errorf("the worktree that kode was started in has changed: %q", status)
	}
}

// Who has the session open brings its changes into their folder right there, with a yes of their own.
// The session goes on in its worktree.
func TestIntegrationASessionBringsItsChangesHome(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id := r.start("WRITE the file", acceptEdits)
	row := r.waitState(id, fleet.Completed)
	out := filepath.Join(r.repo, "out.txt")
	a := r.attach(id)
	waitForPlain(t, a.seen, "/worktrees applies it")
	apply := "/worktrees apply " + filepath.Base(row.Worktree) + "\r"
	question := "Apply the changes of this session (1 file · +1 -0) to"

	a.typed <- apply
	waitForPlain(t, a.seen, question)
	time.Sleep(dialogQuiet + 200*time.Millisecond) // a key that comes earlier is not meant for it
	a.typed <- "2"
	waitForPlain(t, a.seen, "cancelled")
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("it came without a yes: %v", err)
	}
	a.typed <- apply
	found := false
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, second, _ := strings.Cut(plainOutput(a.seen.String()), "cancelled"); strings.Contains(second, question) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("the second apply question never appeared:\n%s", plainOutput(a.seen.String()))
	}
	time.Sleep(dialogQuiet + 200*time.Millisecond)
	a.typed <- "1"
	waitForPlain(t, a.seen, "✓ applied 1 file")
	if raw, err := os.ReadFile(out); string(raw) != "written\n" {
		t.Errorf("the folder has %q, %v", raw, err)
	}
	r.follow(r.webOf(), id).wait("that they are applied", func(all []fleet.Entry, _ sessionStatus) bool {
		return slices.ContainsFunc(all, func(e fleet.Entry) bool { return strings.HasPrefix(e.Text, "its changes were applied at ") })
	})
	if seen := plainOutput(a.seen.String()); strings.Contains(seen, "its changes were applied at ") {
		t.Errorf("the terminal says twice that they are applied:\n%s", seen)
	}
	a.typed <- "/worktrees remove " + filepath.Base(row.Worktree) + "\r"
	waitForPlain(t, a.seen, "this session works in it: in your own folder the same command ends the session")
	a.typed <- pressLeft
	a.leaves()
	if status := r.gitIn(row.Worktree, "status", "--porcelain"); status != "?? out.txt" {
		t.Errorf("the worktree has changed: %q", status)
	}
}

// Between two turns of a goal the work is half done. That it can be applied is said once, when the goal
// is over.
func TestIntegrationAGoalSaysAtItsEndWhereItsChangesAre(t *testing.T) {
	t.Parallel()
	r := newProcessRig(t, "")
	id := r.start("/goal x2 WRITE the file", acceptEdits)
	r.follow(r.webOf(), id).wait("its end", func(all []fleet.Entry, now sessionStatus) bool {
		end := slices.IndexFunc(all, func(e fleet.Entry) bool { return strings.HasPrefix(e.Text, "goal not reached") })
		place := slices.IndexFunc(all, func(e fleet.Entry) bool { return e.What == changesAre })
		if place >= 0 && (end < 0 || place < end) {
			t.Fatalf("it is offered before the goal is over: %+v", all)
		}
		return !now.InTurn && place > end
	})
}
