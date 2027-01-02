//go:build integration

package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shopThatMoves is a session with a run of /teamwork in auto mode that stands at its second milestone
// until the block of the model is closed.
func shopThatMoves(t *testing.T) (model *projectModel, r *fleetRig, k *kodeAt) {
	t.Helper()
	model, home, repo, _ := newShop(t)
	model.block = make(chan struct{})
	r = &fleetRig{t: t, home: home, repo: repo}
	r.supervise()
	r.trusts()
	k = startKode(t, home, repo, func(o *cliOptions) { o.LaunchSession, o.after = r.launch, &afterwards{} })
	k.submitShop()
	k.approve()
	model.waits(t, "m2-t1-worker", 2)
	return model, r, k
}

// The user has chosen the mode of the run for it alone. In that of the session, here plan, its workers
// could change nothing there, and it was given up after all its rounds of repair. Nor is the user told to
// resume what goes on by itself.
func TestATeamworkRunKeepsItsModeWhenItMoves(t *testing.T) {
	t.Parallel()
	model, r, k := shopThatMoves(t)
	_, _ = k.in.Write([]byte("\x1b[Z"))
	k.sees("plan:")
	k.say("/bg")
	k.sees("is done again")
	k.answers("1", "goes on in the background as", 1)
	if err := <-k.done; err != nil {
		t.Fatal(err)
	}
	close(model.block)
	rows, err := r.s.store.List(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("sessions: %+v, %v", rows, err)
	}
	a := r.attach(rows[0].ID)
	waitForReport(t, a.seen)
	if strings.Contains(plainOutput(a.seen.String()), "is not finished: /teamwork status") {
		t.Error("the user is told to resume the run")
	}
}

// waitForReport waits for the end of a run that is at its last milestone. Each step has a time of its
// own, and a long one: before the first, a worker, a reviewer and an auditor have had their turns.
func waitForReport(t *testing.T, seen *lockedTestBuf) {
	t.Helper()
	for _, step := range []string{"the auditor passed it", "Milestone M2 passed", "the report is /artifacts"} {
		for end := time.Now().Add(90 * time.Second); time.Now().Before(end) && !strings.Contains(plainOutput(seen.String()), step); {
			time.Sleep(50 * time.Millisecond)
		}
		waitForPlain(t, seen, step)
	}
}

// A run that ends while the question of the move stands open ends here, with its report, or where the
// session goes on when the move came before that it had ended was written down.
func TestTheReportOfARunIsNotLostBehindTheQuestion(t *testing.T) {
	t.Parallel()
	model, r, k := shopThatMoves(t)
	k.say("/bg")
	k.sees("is done again")
	close(model.block)
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if made, _ := filepath.Glob(filepath.Join(r.home, "projects", "*", "teamwork", "*", "final-report.md")); len(made) > 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the run does not end")
		}
	}
	k.answers("1", "Let this session work without asking you?", 1)
	k.answers("1", "goes on in the background as", 1)
	if err := <-k.done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plainOutput(k.out.String()), "the report is /artifacts") {
		return
	}
	rows, err := r.s.store.List(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("nobody hears of the report: %+v, %v\n%s", rows, err, plainOutput(k.out.String()))
	}
	waitForPlain(t, r.attach(rows[0].ID).seen, "the report is /artifacts")
}
