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
)

const fleetSecret = "sk-integration-0123456789abcdefghij"

// newProcessRig has background sessions that are processes of their own, in a
// real git repository.
func newProcessRig(t *testing.T, extra string) *fleetRig {
	t.Helper()
	r := newFleetRig(t, extra)
	// The test binary is kode for the processes that it starts.
	t.Setenv(execMainEnv, "1")
	t.Setenv("KODE_HOME", r.home)
	t.Setenv("KODE_API_KEY", fleetSecret)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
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
	terminal := r.attach(one)
	waitForOutput(t, terminal.seen, a.Branch)
	terminal.typed <- pressLeft
	terminal.leaves()

	// What was not committed survives the row, and so does what was.
	if _, err := r.s.remove(t.Context(), r.row(one)); err == nil || !strings.Contains(err.Error(), "still runs") {
		t.Errorf("removed while it runs: %v", err)
	}
	r.gitIn(b.Worktree, "add", "-A")
	r.gitIn(b.Worktree, "commit", "-qm", "two")
	for id, why := range map[string]string{one: "1 uncommitted file", two: "1 commit on no other branch"} {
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
	r := newProcessRig(t, "")
	id := r.start("walk steps=8")
	other := r.start("another one steps=8")
	r.killAt(id, "walk", 3)
	if row := r.row(id); row.State != fleet.Stopped || row.Summary != "its process ended in the middle of a turn" {
		t.Errorf("a killed session is %s: %q", row.State, row.Summary)
	}
	r.waitState(other, fleet.Completed) // it does not notice
	before := len(r.model.requests("walk"))
	if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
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

// A reply is taken by a process that dies before it saved, and one more waits.
func TestIntegrationNoReplyIsLostOrRepeated(t *testing.T) {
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
