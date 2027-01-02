package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// lockDB keeps every other writer out of a database until the func it returns
// runs, as a slow disk or a long transaction does.
func lockDB(t *testing.T, path string, migrations []sqlite.Migration) (unlock func()) {
	t.Helper()
	lazy := sqlite.NewLazy(path, migrations)
	db, err := lazy.DB(t.Context())
	var tx *sql.Tx
	if err == nil {
		tx, err = db.BeginTx(t.Context(), nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	unlock = sync.OnceFunc(func() { _, _ = tx.Rollback(), lazy.Close() })
	t.Cleanup(unlock)
	return unlock
}

func answerTo(row fleet.Session, choice string) fleet.Message {
	part := row.Question.Parts[0]
	raw, _ := json.Marshal([]ui.AskAnswer{{Header: part.Header, Question: part.Text, Selected: []string{choice}}})
	return fleet.Message{Text: string(raw), QuestionID: row.Question.ID}
}

// Whatever a session is at, its next process goes on with the turn. One that
// waits for the user does not have to be waited for.
func TestRespawnInAnyStepGoesOnWithTheTurn(t *testing.T) {
	t.Parallel()
	t.Run("at a dialog", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, "")
		id := r.start("WRITE a file")
		r.waitState(id, fleet.NeedsInput)
		began := time.Now()
		if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > stopTimeout {
			t.Errorf("it took %s", took)
		}
		row := r.wait(id, "asked again", func(row fleet.Session) bool {
			return row.State == fleet.NeedsInput && len(r.model.requests("WRITE")) == 2
		})
		if row.Waiting != fleet.WaitPermission || !row.Alive {
			t.Errorf("it is %+v", row)
		}
	})
	t.Run("in a step that takes long", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, "")
		r.s.patience = 300 * time.Millisecond
		release := r.model.holdAnswers()
		id := r.start("walk steps=3")
		r.waitAsked("walk")
		if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
			t.Fatal(err)
		}
		release()
		r.waitState(id, fleet.Completed)
		var results []int
		for _, ask := range r.model.requests("walk") {
			results = append(results, ask.results)
			if len(ask.users) != 1 {
				t.Errorf("the model got the messages %q", ask.users)
			}
		}
		if !slices.Equal(results, []int{0, 0, 1, 2, 3}) {
			t.Errorf("requests after %v results", results)
		}
	})
}

// Between the last save of a turn and the word that it is over a process can die.
func TestATurnThatWasOverIsNotAtWorkForEver(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "agents:\n  idle_exit: 1s\n")
	id := r.start("begin")
	row := r.wait(id, "without a process", func(row fleet.Session) bool { return row.State == fleet.Completed && !row.Alive })
	if err := r.s.store.Publish(t.Context(), id, fleet.Report{State: fleet.Working, InTurn: true, Summary: "Thinking", Usage: row.Usage}); err != nil {
		t.Fatal(err)
	}
	if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
	if row := r.waitState(id, fleet.Completed); row.InTurn || row.Summary != "Did: begin" {
		t.Errorf("it is %+v", row)
	}
	r.wait(id, "without a process", func(row fleet.Session) bool { return !row.Alive })
}

// /bg in a session that is in the background already leaves it there.
func TestBgInABackgroundSessionLeavesIt(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	r.waitState(id, fleet.Completed)
	for line, want := range map[string]string{"/bg\r": "", "/background do the second thing\r": "Did: do the second thing"} {
		a := r.attach(id)
		waitForOutput(t, a.seen, "Did: begin")
		a.typed <- line
		a.leaves()
		row := r.row(id)
		if want != "" {
			row = r.wait(id, "done", func(row fleet.Session) bool { return row.Summary == want })
		}
		if !row.Alive {
			t.Errorf("%q ended the session", line)
		}
	}
	if n := len(r.model.requests("second thing")); n != 1 {
		t.Errorf("%d requests for the instruction", n)
	}
}

// A message counts as arrived once the transcript that holds it is saved, and not
// before.
func TestAMessageArrivesWithTheSaveThatHoldsIt(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	row := r.waitState(id, fleet.Completed)
	ws, err := config.ResolveWorkspace(row.CWD, r.home)
	if err != nil {
		t.Fatal(err)
	}
	waits := func() int {
		t.Helper()
		// What a process that starts now would find.
		if err := r.s.store.Recover(t.Context(), id, 1); err != nil {
			t.Fatal(err)
		}
		n, err := r.s.store.Waiting(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	unlock := lockDB(t, ws.StateDBPath, allStateMigrations())
	defer r.model.holdAnswers()()
	r.send(id, "the reply that matters")
	r.waitAsked("the reply that matters")
	if n := waits(); n != 1 {
		t.Errorf("%d messages would arrive after a crash, want the one that is not saved", n)
	}
	unlock()
}

// A registry that is busy for a while does not leave a question without answer.
func TestAnAnswerArrivesAfterTheRegistryWasBusy(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("ASK the user")
	row := r.waitState(id, fleet.NeedsInput)
	unlock := lockDB(t, filepath.Join(r.home, "fleet.db"), fleet.Migrations())
	time.Sleep(6 * time.Second) // longer than SQLite waits for the lock
	unlock()
	if err := r.s.send(t.Context(), row, answerTo(row, "No")); err != nil {
		t.Fatal(err)
	}
	if row := r.waitState(id, fleet.Completed); !strings.Contains(row.Result, `"No"`) {
		t.Errorf("it went on with %q", row.Result)
	}
}

// The user answers at the terminal while somebody's answer from outside is on its
// way: one counts, and the other one is told so.
func TestOneOfTwoAnswersCounts(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("ASK the user")
	row := r.waitState(id, fleet.NeedsInput)
	a := r.attach(id)
	waitForOutput(t, a.seen, "Retry on 429?")
	time.Sleep(dialogQuiet + 200*time.Millisecond)
	a.typed <- "1"
	if err := r.s.store.Send(t.Context(), id, answerTo(row, "No")); err == nil {
		_, err = r.s.awaitArrival(t.Context(), id, row.Question.ID, r.s.patience)
		result := r.waitState(id, fleet.Completed).Result
		if took := strings.Contains(result, `"No"`); took != (err == nil) || err != nil && !errors.Is(err, fleet.ErrAnswered) {
			t.Errorf("it went on with %q, and the one who said No was told: %v", result, err)
		}
	} else if !errors.Is(err, fleet.ErrAnswered) {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := len(r.model.requests("You asked")); n != 0 {
		t.Errorf("the other answer began %d turns", n)
	}
}

// However many report at once, the last word of the registry is the last one.
func TestAnOpenDialogShowsWhateverElseReports(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	if _, err := r.s.stop(t.Context(), r.waitState(id, fleet.Completed)); err != nil {
		t.Fatal(err)
	}
	a, err := newApp(cliOptions{HomeDir: r.home, CWD: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	free, err := r.s.store.Hold(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer free()
	b := &bgSession{id: id, store: r.s.store, ctx: t.Context(), life: t.Context(), errs: io.Discard, repl: &repl{app: a, active: newActiveSession()}}
	for i := range 60 {
		var all sync.WaitGroup
		for n := range 12 {
			all.Go(func() { b.working(fleet.Working, fmt.Sprint("sub-agent ", n)) })
		}
		var done func()
		all.Go(func() { _, done = b.onWait(ui.Wait{Title: "a command"}) })
		all.Wait()
		if row := r.row(id); row.State != fleet.NeedsInput || row.Summary != "asks for permission: a command" {
			t.Fatalf("round %d: a dialog is open and the session is %s: %s", i, row.State, row.Summary)
		}
		done()
	}
}

// A sub-agent that goes on after the turn is work of the session.
func TestWorkBesideTheConversationCounts(t *testing.T) {
	t.Parallel()
	const settings = "agents:\n  max_running: 1\nagent:\n  background_tasks: true\n"
	delegate := func(d *dispatch) { d.opts.PermissionMode = "plan" } // where a sub-agent needs no worktree
	t.Run("until it is done", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, settings)
		id := r.start("DELEGATE it", delegate)
		row := r.wait(id, "at work beside", func(row fleet.Session) bool { return strings.HasPrefix(row.Summary, "at work: task-1") })
		if row.State != fleet.Working || row.InTurn || row.Result != "Did: DELEGATE it" {
			t.Errorf("it is %+v", row)
		}
		other := r.start("the other one")
		r.wait(other, "in the queue", func(row fleet.Session) bool { return strings.HasPrefix(row.Summary, "waits") })
		r.wait(id, "counting", func(now fleet.Session) bool { return now.Usage.InputTokens > row.Usage.InputTokens })
		r.send(id, "/bashes kill task-1")
		if row := r.waitState(id, fleet.Completed); row.Summary != "Did: DELEGATE it" {
			t.Errorf("then it says %q", row.Summary)
		}
		r.waitState(other, fleet.Completed)
	})
	t.Run("as long as it may", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, settings)
		id := r.start("DELEGATE it", delegate, func(d *dispatch) { d.limits.Time = 2 * time.Second })
		row := r.waitState(id, fleet.NeedsInput)
		if row.Waiting != fleet.WaitLimit || !strings.Contains(row.Summary, "for as long as it may") {
			t.Errorf("it waits for %q: %q", row.Waiting, row.Summary)
		}
		before := len(r.model.requests("digging"))
		time.Sleep(time.Second)
		if after := len(r.model.requests("digging")); before == 0 || after != before {
			t.Errorf("%d requests, and %d a second later", before, after)
		}
	})
}

// The user goes on with the conversation in an ordinary kode while a message
// waits that a process took and never saved.
func TestAMessageOutlivesAConversationThatWentOnElsewhere(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	row := r.waitState(id, fleet.Completed)
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	a, err := newApp(cliOptions{HomeDir: r.home, CWD: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	saved, err := a.Sessions.Revision(t.Context(), row.SessionID)
	if err == nil {
		err = r.s.store.Send(t.Context(), id, fleet.Message{Text: "the reply that matters"})
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.s.store.Take(t.Context(), id, "", saved); !ok || err != nil { // and the process dies
		t.Fatal(ok, err)
	}
	var out, errOut strings.Builder
	resume := cliOptions{HomeDir: r.home, CWD: r.repo, ResumeSession: row.SessionID, PrintPrompt: "hello in between"}
	if err := runApp(t.Context(), resume, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatal(err, errOut.String())
	}
	if _, err := r.s.run(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.wait(id, "done", func(row fleet.Session) bool { return row.Summary == "Did: the reply that matters" })
	if got := r.model.requests("the reply that matters"); len(got) != 1 || !slices.Equal(got[0].users, []string{"begin", "hello in between", "the reply that matters"}) {
		t.Errorf("the model got %+v", got)
	}
}

// After a crash the number of the process in the registry may be that of a
// stranger, and the user may have the conversation open in an ordinary kode.
func TestAConversationThatIsOpenElsewhereGetsNoSignal(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "") // a signal fails the test
	id := r.start("begin")
	row := r.waitState(id, fleet.Completed)
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	if err := r.s.store.Up(t.Context(), id, fleet.Process{PID: os.Getpid(), Birth: "long ago", Socket: "gone", Key: "key"}); err != nil {
		t.Fatal(err)
	}
	_, screen, end := openSession(t, cliOptions{HomeDir: r.home, CWD: r.repo, ResumeSession: row.SessionID})
	waitForOutput(t, screen, "resumed session")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := r.s.stop(ctx, r.row(id)); err == nil || !strings.Contains(err.Error(), "open in another terminal") {
		t.Errorf("stop: %v", err)
	}
	if err := r.s.send(ctx, r.row(id), fleet.Message{Text: "hello"}); err == nil || !strings.Contains(err.Error(), "open in another terminal") {
		t.Errorf("a reply: %v", err)
	}
	end()
}

// A conversation that is open in an ordinary kode is not taken from it by the list
// of sessions. A second kode may open it as before, and says what that means.
func TestAConversationThatIsOpenStaysWhereItIs(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	first := r.open()
	first.send("remember 7\r")
	waitForOutput(t, first.out, "Did: remember 7")

	a, err := newApp(cliOptions{HomeDir: r.home, CWD: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	saved, err := a.Sessions.ListByCWD(t.Context(), r.repo, 5)
	for until := time.Now().Add(30 * time.Second); err == nil && len(saved) == 0 && time.Now().Before(until); { // it is saved after it is shown
		time.Sleep(20 * time.Millisecond)
		saved, err = a.Sessions.ListByCWD(t.Context(), r.repo, 5)
	}
	if err != nil || len(saved) != 1 {
		t.Fatal(saved, err)
	}
	if _, err := os.Stat(a.openMark(saved[0].ID)); err != nil {
		t.Errorf("it is saved and not marked as open: %v", err)
	}
	v := &fleetView{supervisor: r.s, app: a}
	if said, err := v.bring(t.Context(), saved[0]); err == nil || !strings.Contains(err.Error(), "/bg there") || !r.s.store.Empty() {
		t.Errorf("brought back: %q, %v", said, err)
	}

	second := r.open(func(o *cliOptions) { o.ResumeSession = saved[0].ID })
	waitForOutput(t, second.out, "open in another terminal")
	second.send("add 1\r")
	waitForOutput(t, second.out, "Did: add 1")
	// It goes on in a copy, and the first one is not turned out of its own.
	first.send("add 2\r")
	waitForOutput(t, first.out, "Did: add 2")
	for _, s := range []*leavingSession{second, first} {
		s.send("\x04")
		s.ends()
	}
	if both, err := a.Sessions.ListByCWD(t.Context(), r.repo, 5); err != nil || len(both) != 2 || strings.Contains(first.out.String(), "as a copy") ||
		!slices.ContainsFunc(both, func(s memory.SessionSummary) bool { return strings.HasPrefix(s.Title, forkPrefix) }) {
		t.Errorf("both wrote: %+v, %v", both, err)
	}
	if said, err := v.bring(t.Context(), saved[0]); err != nil || r.s.store.Empty() {
		t.Errorf("closed, and not brought back: %q, %v", said, err)
	}
	if left, err := os.ReadDir(filepath.Dir(a.openMark("x"))); err != nil || len(left) != 0 {
		t.Errorf("%d marks are left, %v", len(left), err)
	}
}

// The first turn may take hours, and another terminal lists the conversation as soon as it is
// saved. It is marked as open by then, so that nobody takes it from this one.
func TestAConversationIsMarkedBeforeItsFirstSave(t *testing.T) {
	t.Parallel()
	seen := make(chan string, 9)
	var other *app
	srv := newFakeSSEServer(t, func(int, int) []string {
		saved, err := other.Sessions.ListByCWD(context.Background(), other.Workspace.CWD, 5)
		if err == nil && len(saved) == 1 {
			_, err = os.Stat(other.openMark(saved[0].ID))
		}
		seen <- fmt.Sprintf("%d saved, %v", len(saved), err)
		return sseAnswerFrames("All done.")
	})
	home, repo := newTUITestRepo(t, srv.URL, "")
	other, err := newApp(cliOptions{HomeDir: home, CWD: repo})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	send, out, end := openSession(t, cliOptions{HomeDir: home, CWD: repo})
	send("begin\r")
	waitForOutput(t, out, "All done.")
	end()
	if got := <-seen; got != "1 saved, <nil>" {
		t.Errorf("during the first turn: %s", got)
	}
}

// A terminal can go away in the middle of a paste. What the next one types is not
// the rest of it.
func TestAPasteEndsWithTheTerminalItCameFrom(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	r.waitState(id, fleet.Completed)
	a := r.attach(id)
	waitForOutput(t, a.seen, "Did: begin")
	a.typed <- "\x1b[200~half a paste\nand more"
	time.Sleep(300 * time.Millisecond)
	if row := r.row(id); row.State != fleet.Completed {
		t.Errorf("a paste was sent: %s", row.Summary)
	}
	a.goes()
	a.leaves()
	r.wait(id, "left alone", func(row fleet.Session) bool { return row.AttachedBy == "" })
	a = r.attach(id)
	waitForOutput(t, a.seen, "half a paste")
	a.typed <- " typed later\r"
	r.waitAsked("half a paste\nand more typed later")
	a.typed <- pressLeft
	a.leaves()
}

// A message for a session that a replaced kode still runs is not read before the
// next start, and whoever sent it is told how to get there.
func TestAMessageForAnotherVersionIsKeptAndSaysSo(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	row, release := r.comingUp(0)
	self, err := procgroup.Inspect(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "kv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Read(make([]byte, 1<<10))
			_, _ = conn.Write(append([]byte{'R', 0, 0, 0, 13}, `{"version":0}`...))
			_ = conn.Close()
		}
	}()
	if err := r.s.store.Up(t.Context(), row.ID, fleet.Process{PID: os.Getpid(), Birth: self.Started, Socket: ln.Addr().String(), Key: "key"}); err != nil {
		t.Fatal(err)
	}
	err = r.s.send(t.Context(), r.row(row.ID), fleet.Message{Text: "hello"})
	if err == nil || !strings.Contains(err.Error(), "kept for the next start") || !strings.Contains(err.Error(), "kode respawn "+row.ID) {
		t.Errorf("sent: %v", err)
	}
	if n, err := r.s.store.Waiting(t.Context(), row.ID); n != 2 || err != nil { // with its first one
		t.Errorf("%d messages wait, %v", n, err)
	}
	release()
	if err := r.s.store.Down(t.Context(), row.ID); err != nil {
		t.Fatal(err)
	}
}

// refuses puts a provider in front of the model of the rig that does not answer the first request
// for task with a model.
func (r *fleetRig) refuses(task string, answer func(w http.ResponseWriter)) {
	r.t.Helper()
	var asked atomic.Bool
	model := r.model.Config.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		raw, _ := io.ReadAll(q.Body)
		if bytes.Contains(raw, []byte(task)) && !asked.Swap(true) {
			answer(w)
			return
		}
		q.Body = io.NopCloser(bytes.NewReader(raw))
		model.ServeHTTP(w, q)
	}))
	r.t.Cleanup(srv.Close)
	writePricedProviderConfig(r.t, r.home, srv.URL)
}

// A goal whose provider fails goes on by itself: until then it has not failed, and the list says
// when. Once the user ends it, it has.
func TestAGoalThatWaitsForItsProviderIsAtWork(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.refuses("name every flag", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<p>this is no model</p>")
	})
	id := r.start("/goal name every flag")
	row := r.wait(id, "waiting for the provider", func(row fleet.Session) bool { return row.State != fleet.Queued && !row.InTurn })
	if row.State != fleet.Working || row.Waiting != fleet.WaitProvider || !regexp.MustCompile(`^goes on at \d\d:\d\d: .`).MatchString(row.Summary) {
		t.Errorf("it is %s, waits for %q: %q", row.State, row.Waiting, row.Summary)
	}
	r.send(id, "/goal stop")
	if row = r.waitState(id, fleet.Failed); row.Waiting != "" || strings.Contains(row.Summary, "goes on") {
		t.Errorf("after its end it waits for %q: %q", row.Waiting, row.Summary)
	}
}

// What comes back at a time is at work until then, and says what it has found so far.
func TestALoopBetweenTwoRunsIsAtWork(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("/loop 1h x3 look at it")
	row := r.wait(id, "between two runs", func(row fleet.Session) bool { return strings.Contains(row.Summary, "next") })
	if row.State != fleet.Working || row.InTurn || !regexp.MustCompile(`^loop 1/3, next \d\d:\d\d · Did: look at it$`).MatchString(row.Summary) {
		t.Errorf("it is %s, in a turn %v: %q", row.State, row.InTurn, row.Summary)
	}
	r.send(id, "/loop stop")
	if row = r.waitState(id, fleet.Completed); row.Summary != "Did: look at it" {
		t.Errorf("after its end: %q", row.Summary)
	}
}

// The page counts down to the next try, also over midnight.
func TestWhenAProviderIsAskedAgain(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 2, 23, 59, 50, 0, time.Local)
	for summary, want := range map[string]time.Duration{"asks again at 23:59:55: x": 5 * time.Second, "asks again at 00:00:10: x": 20 * time.Second} {
		if got := time.UnixMilli(nextTry(summary, now)).Sub(now); got != want {
			t.Errorf("%q is in %s, want %s", summary, got, want)
		}
	}
	if got := time.UnixMilli(nextTry("asks again at 23:59:55: x", now.Add(time.Minute))).Sub(now); got != 5*time.Second {
		t.Errorf("a try that is over was %s after the first look", got)
	}
	if got := nextTry("asks again: at 23:59:55: x", now); got != 0 {
		t.Errorf("one without a time is at %d", got)
	}
}

// While kode asks a provider again that refuses, the list says so, and no longer than that.
func TestTheListSaysThatTheProviderRefuses(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.refuses("walk", func(w http.ResponseWriter) {
		http.Error(w, `{"error":{"message":"slow down"}}`, http.StatusTooManyRequests)
	})
	release := r.model.holdAnswers() // to the second try, or that is over before anybody has looked
	id := r.start("walk")
	row := r.wait(id, "asking again", func(row fleet.Session) bool { return row.Waiting != "" || row.State == fleet.Completed })
	if row.State != fleet.Working || row.Waiting != fleet.WaitProvider || !row.InTurn || row.Summary != "asks again: the provider had too many requests (HTTP 429)" {
		t.Errorf("it is %s, waits for %q: %q", row.State, row.Waiting, row.Summary)
	}
	release()
	if row = r.waitState(id, fleet.Completed); row.Waiting != "" || row.Summary != "Did: walk" {
		t.Errorf("after the answer it waits for %q: %q", row.Waiting, row.Summary)
	}
}
