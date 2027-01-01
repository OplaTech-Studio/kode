package teamwork

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// crashWorld has everything a run can go through: tasks side by side and one
// behind the other, an explorer, a task that is replaced, an answer that has to
// be corrected, and a repair.
func crashWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.tasks["M1"][0].Question = "where?"
	w.tasks["M2"] = append(w.tasks["M2"], testTask("T2", []string{"T1"}, "checkout"))
	w.on["M1.challenger.r0"] = func(context.Context, Job) (Result, error) {
		return fails(blocking("cart/sum/T2.txt", "adds up wrongly")), nil
	}
	w.on["M2.T2.worker"] = needs("docs")
	w.on["M2.T2.orchestrator"] = replaces(testTask("T3", []string{"T1"}, "checkout", "docs"))
	w.on["M2.critic.r0"] = func(_ context.Context, job Job) (Result, error) {
		if !job.FollowUp {
			return Result{Answer: "It looks fine to me.", Finished: true, Blocked: []string{"read solutions/a.go"}}, nil
		}
		return passes(), nil
	}
	return w
}

// outcome is what a run has come to, without what a crash may change: times,
// costs, and which attempt of a task it was that changed the files.
func (w *world) outcome(st *state) string {
	out := fmt.Sprintf("%s\n%v\n", st.State, w.files)
	for _, m := range st.milestones {
		out += fmt.Sprintf("%s %s %d %+v\n", m.ID, m.State, m.Round, *m.Handoff)
	}
	for _, k := range st.tasks {
		out += fmt.Sprintf("%s %s %s %+v\n", k.Milestone, k.ID, k.State, k.Result)
	}
	for _, e := range st.evidence {
		out += fmt.Sprintf("%s %d %q %d %s\n", e.Milestone, e.Round, e.Command, e.ExitCode, e.Output)
	}
	for _, g := range st.gates {
		out += fmt.Sprintf("%s %d %s %v %+v %+v\n", g.Milestone, g.Round, g.Name, g.Passed, g.Answer, g.Audit)
	}
	return out
}

// The process is killed at every call it makes to the outside: to an agent, to
// the workspace, and to the clock, which it asks right before each change of
// the database. Between two such calls nothing happens that could be lost or
// done twice, so together they are all the places where a crash can matter.
func TestARunKilledAnywhereEndsTheSame(t *testing.T) {
	t.Parallel()
	whole := crashWorld(t)
	p := whole.process()
	id := p.approved(testSpec)
	start := whole.calls
	p.mustRun(id, RunCompleted)
	want, last := whole.outcome(p.state(id)), whole.calls
	if last-start < 100 {
		t.Fatalf("the run makes only %d calls to the outside", last-start)
	}

	died := make([]int64, last+1) // the revision of the run at each death
	t.Run("killed", func(t *testing.T) {
		for at := start + 1; at <= last; at++ {
			t.Run(fmt.Sprint(at-start), func(t *testing.T) {
				t.Parallel()
				died[at] = killed(t, want, func(w *world, _ func() int64) { w.dies = func() bool { return w.calls == at } })
			})
		}
	})
	if t.Failed() {
		return
	}
	ends := whole.lines[len(whole.lines)-1]
	killed(t, want, func(w *world, _ func() int64) { w.dies = func() bool { return slices.Contains(w.lines, ends) } })
	// Every change but the last has to be the last one before some death. Tasks
	// run side by side, so the same call can come after another change in each
	// run, and a change may have been left out.
	for change, end := int64(1), p.state(id).Revision; change < end; change++ {
		if !slices.Contains(died, change) && killed(t, want, func(w *world, revision func() int64) {
			w.dies = func() bool { return revision() == change }
		}) != change {
			t.Errorf("no process died after change %d of %d", change, end)
		}
	}
}

// A run that is stopped in the middle of a change says that it was stopped, and not what
// became of the transaction.
func TestAStopInTheMiddleOfAChangeIsAStop(t *testing.T) {
	t.Parallel()
	p := crashWorld(t).process()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	s, _, release, err := p.open(ctx, p.approved(testSpec))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	err = s.commit(func(tx *txn) error {
		stop()
		for { // until the transaction was ended, which only its commit tells
			if _, err := tx.tx.ExecContext(t.Context(), "SELECT 1;"); errors.Is(err, sql.ErrTxDone) {
				return nil
			}
		}
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the change ended with %v, want %v", err, context.Canceled)
	}
}

// killed runs a project whose process dies when arm wants it to, and lets a new
// process finish it. It returns how many changes the first one left.
func killed(t *testing.T, want string, arm func(w *world, revision func() int64)) int64 {
	t.Helper()
	w := crashWorld(t)
	first := w.process()
	id := first.approved(testSpec)
	ctx, kill := context.WithCancel(t.Context())
	defer kill()
	w.kill = kill
	arm(w, func() int64 { return first.state(id).Revision })
	said, err := first.Engine.Run(ctx, id)
	if ctx.Err() == nil || err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("the process was not killed: %v", err)
	}
	left := first.state(id)
	if left.State == RunCompleted && (err != nil || said.State != RunCompleted) { // the next process finds nothing to tell
		t.Errorf("the run had ended, and nobody hears of it: %q, %v", said.State, err)
	}
	done := map[string]bool{}
	for _, a := range left.agents {
		if a.Outcome == "done" {
			done[a.Name] = true
		}
	}
	for _, k := range left.tasks {
		if k.State == TaskFailed { // its orchestrator is next, and not the worker again
			done[k.Milestone+"."+k.ID+".worker"] = true
		}
	}
	jobs, ran, evidence := len(w.jobs), len(w.ran), len(left.evidence)

	w.mu.Lock() // a goroutine of the first process may still ask for the time
	w.dies = nil
	w.mu.Unlock()
	second := w.process()
	w.clock.advance(time.Hour) // the time nobody worked is not counted
	if left.State != RunCompleted {
		second.mustRun(id, RunCompleted)
	}
	st := second.state(id)
	if got := w.outcome(st); got != want {
		t.Errorf("the run ended differently:\n%s\nwant:\n%s", got, want)
	}
	for _, j := range w.jobs[jobs:] {
		if done[j.Name] {
			t.Errorf("%s had finished and ran again", j.Name)
		}
	}
	if again := len(w.ran[ran:]) + evidence - len(st.evidence); again > 0 {
		t.Errorf("%d commands ran again although their evidence was kept", again)
	}
	if st.Active >= time.Hour {
		t.Errorf("the run worked for %s, which counts the time it was dead", st.Active)
	}
	for _, a := range st.agents {
		if a.Outcome == "" {
			t.Errorf("%s still counts as running", a.Name)
		}
	}
	return left.Revision
}
