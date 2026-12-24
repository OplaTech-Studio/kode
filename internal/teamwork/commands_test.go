package teamwork

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestACommandThatCanNeverRunGoesBackToThePlanner(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.never = map[string]string{"curl shop": "the run has no network", "check cart": "only those of the plan are judged"}
	w.on["plan.v1"] = func(ctx context.Context, job Job) (Result, error) {
		if job.FollowUp {
			has(t, "correction", job.Prompt, `the command "curl shop" of milestone M2 can never run here: the run has no network`)
			if strings.Contains(job.Prompt, "check cart") {
				t.Errorf("a command of the specification was sent back: %s", job.Prompt)
			}
			return w.usual(ctx, job)
		}
		plan := testPlan()
		plan.Milestones[1].Commands = append(plan.Milestones[1].Commands, "curl shop")
		return says(plan), nil
	}
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)
	if n := len(slices.DeleteFunc(w.names(), func(n string) bool { return !strings.HasPrefix(n, "plan.") })); n != 2 || slices.Contains(w.ran, "curl shop") {
		t.Errorf("the plan was made in %d messages, and these commands ran: %q", n, w.ran)
	}
}

// refusing is a run that waits for the user, because a command of the plan was
// refused when M1 was to be verified. rounds is how many repairs it may have.
func refusing(t *testing.T, rounds string) (*world, *process, string) {
	t.Helper()
	w := newWorld(t)
	w.plan.Milestones[0].Commands = append(w.plan.Milestones[0].Commands, "curl shop")
	w.command["curl shop"] = func(map[string]string) (int, string) { return 0, "ok" }
	w.refused = map[string]string{"curl shop": "the user said no"}
	p := w.process()
	id := p.approved(strings.Replace(testSpec, "max_repair_rounds: 2", "max_repair_rounds: "+rounds, 1))
	st := p.mustRun(id, RunBlocked)
	has(t, "reason", st.Reason, "M1", "The command curl shop could not run: the user said no", "/teamwork resume", "/teamwork accept")
	if !slices.Equal(st.Choices, []Choice{ChoiceAccept, ChoiceResume, ChoiceReduce, ChoiceCancel}) {
		t.Errorf("choices: %q", st.Choices)
	}
	return w, p, id
}

// runs is how often a command was to run.
func (w *world) runs(command string) int {
	return len(slices.DeleteFunc(slices.Clone(w.ran), func(c string) bool { return c != command }))
}

func TestARefusedCommandIsTriedAgainOnResume(t *testing.T) {
	t.Parallel()
	w, p, id := refusing(t, "0") // which takes no repair
	before := len(w.names())
	p.mustRun(id, RunBlocked)
	if more := w.names()[before:]; w.runs("curl shop") != 2 || w.runs("check cart") != 1 || len(more) != 0 {
		t.Errorf("after resuming, these commands ran: %q, and these agents: %q", w.ran, more)
	}
	delete(w.refused, "curl shop") // the user says yes now
	p.mustRun(id, RunCompleted)
}

func TestARunGoesOnWithoutARefusedCommand(t *testing.T) {
	t.Parallel()
	w, p, id := refusing(t, "2")
	w.on["M1.critic.r0"] = func(context.Context, Job) (Result, error) { return fails(blocking("cart/add/T1.txt", "breaks")), nil }
	w.on["M1.T1.r1.worker"] = func(ctx context.Context, job Job) (Result, error) {
		w.put(job.Place, "cart/add/more.txt", "good")
		return w.usual(ctx, job)
	}
	if err := p.Accept(t.Context(), id, "the shop is not online yet"); err != nil {
		t.Fatal(err)
	}
	st := p.mustRun(id, RunCompleted)
	if n := w.runs("curl shop"); n != 1 || st.Milestones[0].Round != 1 {
		t.Errorf("the user was asked %d times about it, in %d repair rounds", n, st.Milestones[0].Round)
	}
	has(t, "review of the round", w.job("M1.critic.r0").Prompt, "curl shop (could not run: the user said no)", "The user accepts that this command fails: the shop is not online yet")
	if prompt := w.job("M1.critic.r1").Prompt; strings.Contains(prompt, "curl shop") {
		t.Errorf("a later review misses the evidence of a command that nobody waits for:\n%s", prompt)
	}
	has(t, "report", p.state(id).report(), "M1, accepted by the user (the shop is not online yet): The command curl shop could not run: the user said no")
}

// The user is asked about what could not run alone. What else is open has not
// been shown to them.
func TestAcceptingARefusedCommandAcceptsNothingElse(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.plan.Milestones[0].Commands = append(w.plan.Milestones[0].Commands, "curl shop")
	w.command["curl shop"] = func(map[string]string) (int, string) { return 0, "ok" }
	w.on["M1.critic.r0"] = func(context.Context, Job) (Result, error) {
		w.refused = map[string]string{"curl shop": "the user said no"}
		return fails(blocking("cart/sum/T2.txt", "adds up wrongly")), nil
	}
	w.on["M1.T2.r1.worker"] = func(context.Context, Job) (Result, error) {
		w.command["check cart"] = func(map[string]string) (int, string) { return 1, "broken" }
		return says(workerAnswer{Status: workerDone, Summary: "the finding is wrong"}), nil
	}
	w.on["M1.T2.r2.worker"] = func(ctx context.Context, job Job) (Result, error) {
		has(t, "faults", job.Prompt, "The command check cart must exit with 0 but exits with 1")
		w.command["check cart"] = func(map[string]string) (int, string) { return 0, "ok" }
		return says(workerAnswer{Status: workerDone, Summary: "repaired it"}), nil
	}
	w.on["M1.T1.r2.worker"] = w.on["M1.T2.r2.worker"]
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunBlocked)
	if strings.Contains(st.Reason, "check cart") || st.Milestones[0].Round != 1 {
		t.Errorf("in round %d the user is asked about %s", st.Milestones[0].Round, st.Reason)
	}
	if err := p.Accept(t.Context(), id, "fine"); err != nil {
		t.Fatal(err)
	}
	p.mustRun(id, RunCompleted)
	if names := w.names(); !slices.Contains(names, "M1.critic.r2") {
		t.Errorf("the finding of the critic was accepted with the command: %q", names)
	}
}

// Nobody is asked about a command of the specification, so it is tried again
// whenever it is due, and its requirement is not met without it.
func TestACommandOfTheSpecificationThatCannotRunIsAccepted(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.refused = map[string]string{"check cart": "no sandbox"}
	p := w.process()
	id := p.approved(testSpec)
	p.mustRun(id, RunBlocked)
	if err := p.Accept(t.Context(), id, "checked by hand"); err != nil {
		t.Fatal(err)
	}
	st := p.mustRun(id, RunBlocked)
	has(t, "reason", st.Reason, "the final audit", "requirement R1", "check cart", "could not run: no sandbox")
	if !slices.Contains(st.Choices, ChoiceAccept) || !slices.Contains(st.Choices, ChoiceResume) {
		t.Errorf("choices: %q", st.Choices)
	}
	delete(w.refused, "check cart")
	p.mustRun(id, RunCompleted)
	has(t, "report", p.state(id).report(), "R1, met", "check cart: exit code 0")
}
