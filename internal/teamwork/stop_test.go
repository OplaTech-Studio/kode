package teamwork

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// badCart makes every work on cart/sum wrong, so that check cart never passes.
func (w *world) badCart() {
	bad := func(_ context.Context, job Job) (Result, error) {
		w.write(job, "bad")
		return says(workerAnswer{Status: workerDone, Summary: "everything passes now", Claims: []string{"check cart exits with 0"}}), nil
	}
	for _, name := range []string{"M1.T2.worker", "M1.T2.r1.worker", "M1.T2.r2.worker"} {
		w.on[name] = bad
	}
}

func TestClaimsWithoutEvidenceNeverPass(t *testing.T) {
	t.Parallel()
	t.Run("the command fails whatever is claimed", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.badCart()
		p := w.process()
		id := p.approved(testSpec)
		st := p.mustRun(id, RunBlocked)
		if m := st.Milestones[0]; m.State != MilestoneBlocked || m.Round != 2 {
			t.Errorf("M1 is %s in round %d, want it blocked after two repairs", m.State, m.Round)
		}
		has(t, "reason", st.Reason, "2 repair rounds", "check cart must exit with 0")
		if slices.Contains(w.names(), "M2.orchestrator") {
			t.Error("M2 started although M1 did not pass")
		}
		if !w.told("You can: raise the limits (/teamwork raise usd=<n> tokens=<n> minutes=<n> rounds=<n>); accept the risk (/teamwork accept <reason>); change the scope (/teamwork revise <what>); cancel it (/teamwork cancel)") {
			t.Errorf("the user was not told the choices: %q", w.lines)
		}
	})
	t.Run("nothing changed and nothing to run", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.plan = planAnswer{Milestones: []milestonePlan{{ID: "M1", Goal: "it reads well", Requirements: []string{"R3"}}}}
		w.tasks["M1"] = []taskPlan{testTask("T1", nil, "docs")}
		idle := func(context.Context, Job) (Result, error) {
			return says(workerAnswer{Status: workerDone, Summary: "it was fine already"}), nil
		}
		for _, name := range []string{"M1.T1.worker", "M1.T1.r1.worker", "M1.T1.r2.worker"} {
			w.on[name] = idle
		}
		p := w.process()
		spec := strings.NewReplacer("  - {id: R1, text: The cart adds up, command: check cart}\n", "",
			"  - {id: R2, text: The checkout works, command: check checkout}\n", "").Replace(testSpec)
		st := p.mustRun(p.approved(spec), RunBlocked)
		has(t, "reason", st.Reason, "there is no evidence for it")
		if slices.Contains(w.names(), "M1.critic.r0") {
			t.Error("a review took place without evidence")
		}
		if err := p.Accept(t.Context(), st.ID, "it did read well"); err != nil {
			t.Fatal(err)
		}
		if st = p.mustRun(st.ID, RunCompleted); !slices.Contains(w.names(), "M1.critic.r2") {
			t.Errorf("the reviews were skipped: %q", w.names())
		}
		has(t, "report", p.state(st.ID).report(), "accepted by the user (it did read well): No file was changed")
	})
	t.Run("the final auditor cannot overrule a command", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.on["M2.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
			w.mu.Lock()
			w.files["cart/sum/T2.txt"] = "broken by M2"
			w.mu.Unlock()
			return w.usual(ctx, job)
		}
		p := w.process()
		id := p.approved(testSpec)
		st := p.mustRun(id, RunBlocked)
		has(t, "reason", st.Reason, "requirement R1", "check cart did not succeed (exit code 1), whatever the auditor said")
		has(t, "report", p.state(id).report(), "R1, NOT MET", "R2, met", "check cart: exit code 1", "The run is not completed.")
	})
}

// stuck is a run that has used up its repairs.
func stuck(t *testing.T) (*world, *process, string) {
	t.Helper()
	w := newWorld(t)
	w.badCart()
	p := w.process()
	id := p.approved(testSpec)
	p.mustRun(id, RunBlocked)
	return w, p, id
}

func TestABlockedRunStartsNoAgentWhileNothingHasChanged(t *testing.T) {
	t.Parallel()
	w, p, id := stuck(t)
	before := len(w.names())
	p.mustRun(id, RunBlocked)
	if more := w.names()[before:]; len(more) != 0 {
		t.Errorf("agents ran although nothing had changed: %q", more)
	}
}

func TestRaisingTheLimitsAllowsMoreRepairs(t *testing.T) {
	t.Parallel()
	w, p, id := stuck(t)
	if err := p.Raise(t.Context(), id, Limits{RepairRounds: 1}); err == nil {
		t.Error("a lower limit was taken for a higher one")
	}
	if err := p.Raise(t.Context(), id, Limits{RepairRounds: 3}); err != nil {
		t.Fatal(err)
	}
	st := p.mustRun(id, RunCompleted)
	if st.Milestones[0].Round != 3 || !slices.Contains(w.names(), "M1.T2.r3.worker") {
		t.Errorf("M1 passed in round %d with %q", st.Milestones[0].Round, w.names())
	}
}

// While nobody is there a run does not stand still for what only the challenger
// still finds. What it leaves open is in the report, and is not called accepted by
// the user. For a command that fails or another review it stops all the same.
func TestARunLeavesOpenWhatOnlyTheChallengerFinds(t *testing.T) {
	t.Parallel()
	finds := func(w *world, m, role string) {
		for round := range 4 {
			w.on[fmt.Sprintf("%s.%s.r%d", m, role, round)] = func(context.Context, Job) (Result, error) {
				return fails(blocking("cart/sum/T2.txt", fmt.Sprintf("fault %d", round))), nil
			}
		}
	}
	w := newWorld(t)
	finds(w, "M1", "challenger")
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunBlocked)
	has(t, "reason", st.Reason, "M1 has 1 problem left after 2 repair rounds")
	p.alone.Store(true)
	p.mustRun(id, RunCompleted)
	has(t, "last line", w.lines[len(w.lines)-1], "every requirement is met", "The report names 1 problem left open")
	report := p.state(id).report()
	has(t, "report", report, "left open, as nobody was there to decide: 1 problem after 2 repair rounds, challenger: cart/sum/T2.txt:1: fault 2")
	if strings.Contains(report, "accepted by the user") || strings.Contains(report, "fault 1") {
		t.Errorf("the report says:\n%s", report)
	}

	w = newWorld(t)
	finds(w, "M1", "auditor")
	p = w.process()
	p.alone.Store(true)
	p.mustRun(p.approved(testSpec), RunBlocked)
}

func TestTheLimitsOfARunAtWorkCanBeRaised(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec) // which allows 100 USD
	w.on["M1.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
		if err := p.Raise(ctx, id, Limits{USD: 500}); err != nil {
			t.Errorf("Raise: %v", err)
		}
		w.clock.advance(7 * time.Minute)
		if st, err := p.Status(ctx, id); err != nil || st.Active != 7*time.Minute {
			t.Errorf("after 7 minutes the run has worked for %s, %v", st.Active, err)
		}
		job.Spent(Usage{InputTokens: 1})
		if kept := p.state(id).Active; kept != 7*time.Minute { // for a kode that ends now
			t.Errorf("%s of 7 minutes are saved with what an agent used", kept)
		}
		if err := p.Accept(ctx, id, "a reason"); err == nil || !strings.Contains(err.Error(), "is at work: /teamwork pause first") {
			t.Errorf("Accept: %v", err)
		}
		res, err := w.usual(ctx, job)
		res.Usage.CostUSD = 200
		return res, err
	}
	if st := p.mustRun(id, RunCompleted); st.Limits.USD != 500 {
		t.Errorf("the limits are %+v", st.Limits)
	}
}

func TestLimitsThatCannotBeCountedAreRefused(t *testing.T) {
	t.Parallel()
	_, p, id := stuck(t)
	for _, to := range []Limits{{USD: math.Inf(1)}, {USD: math.NaN()}, {USD: 1e300}, {Tokens: math.MaxInt64}, {Minutes: math.MaxInt}, {Messages: math.MaxInt}, {RepairRounds: math.MaxInt}} {
		if err := p.Raise(t.Context(), id, to); err == nil {
			t.Errorf("%+v was taken", to)
		}
	}
	if st, err := p.Status(t.Context(), id); err != nil || st.Limits != mustSpec(t, testSpec).limits() {
		t.Errorf("the run is %+v, %v", st.Limits, err)
	}
}

func TestAcceptingARiskSkipsNoReview(t *testing.T) {
	t.Parallel()
	w, p, id := stuck(t)
	if err := p.Accept(t.Context(), id, " "); err == nil {
		t.Error("a risk was accepted without a reason")
	}
	if err := p.Accept(t.Context(), id, "the sum is replaced next week"); err != nil {
		t.Fatal(err)
	}
	if now, err := p.Status(t.Context(), id); err != nil || !slices.Equal(now.Choices, []Choice{ChoiceResume, ChoiceReduce, ChoiceCancel}) {
		t.Errorf("choices after accepting: %q, %v", now.Choices, err)
	}
	if err := p.Accept(t.Context(), id, "once more"); err == nil {
		t.Error("the same fault was accepted twice")
	}
	// The reviews that never took place still do, and the final audit
	// still says what is not met, which needs the user's word again.
	st := p.mustRun(id, RunBlocked)
	if !slices.Contains(w.names(), "M1.critic.r2") {
		t.Errorf("the reviews were skipped: %q", w.names())
	}
	has(t, "reason", st.Reason, "the final audit", "requirement R1")
	if err := p.Accept(t.Context(), id, "known"); err != nil {
		t.Fatal(err)
	}
	p.mustRun(id, RunCompleted)
	has(t, "report", p.state(id).report(), "R1, NOT MET", "The user accepted what is not met: known", "the sum is replaced next week")
	if err := p.Accept(t.Context(), id, "again"); !errors.Is(err, ErrEnded) {
		t.Errorf("Accept on a completed run: %v, want ErrEnded", err)
	}
}

func TestANewVersionOfTheSpecificationReducesTheScope(t *testing.T) {
	t.Parallel()
	w, p, id := stuck(t)
	smaller := strings.Replace(testSpec, "  - {id: R1, text: The cart adds up, command: check cart}\n", "", 1)
	version, err := p.Propose(t.Context(), id, smaller)
	if err != nil || version != 2 {
		t.Fatalf("Propose = %d, %v", version, err)
	}
	// Until it is approved, the run stays with version 1 and is stuck.
	if st := p.mustRun(id, RunBlocked); st.SpecVersion != 1 {
		t.Fatalf("the run works from version %d, which nobody approved", st.SpecVersion)
	}
	if err := p.Approve(t.Context(), id, 2); err != nil {
		t.Fatal(err)
	}
	w.on["plan.v2"] = func(context.Context, Job) (Result, error) {
		return says(planAnswer{Milestones: []milestonePlan{{ID: "N1", Goal: "checkout only", Requirements: []string{"R2", "R3"}, Commands: []string{"check checkout"}}}}), nil
	}
	w.tasks["N1"] = w.tasks["M2"]
	st := p.mustRun(id, RunCompleted)
	if len(st.Milestones) != 3 || st.Milestones[0].State != MilestoneCancelled || st.Milestones[2].State != MilestonePassed {
		t.Errorf("milestones after the change: %+v", st.Milestones)
	}
	has(t, "new plan", w.job("plan.v2").Prompt, "Plan milestones for these requirements: R2, R3.", "Milestone M1 was cancelled")
}

func TestCancellingABlockedRunReportsWhatIsOpen(t *testing.T) {
	t.Parallel()
	_, p, id := stuck(t)
	if err := p.Cancel(t.Context(), id, "too expensive"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Engine.Run(t.Context(), id); !errors.Is(err, ErrEnded) {
		t.Errorf("a cancelled run started again: %v", err)
	}
	st := p.state(id)
	has(t, "report", st.report(), "was cancelled before it was completed", "too expensive", "M1 is not done", "R1, NOT VERIFIED")
}

func TestPassedMilestonesStayWhenTheScopeChanges(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.handoff"] = func(context.Context, Job) (Result, error) {
		return says(handoffAnswer{Next: "ask", StopCondition: "the budget is half used"}), nil
	}
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunPaused)
	has(t, "reason", st.Reason, "stop condition", "the budget is half used")
	if _, err := p.Propose(t.Context(), id, strings.Replace(testSpec, "The checkout works", "The checkout is quick", 1)); err != nil {
		t.Fatal(err)
	}
	if err := p.Approve(t.Context(), id, 1); err == nil {
		t.Error("an old version was approved again")
	}
	if err := p.Approve(t.Context(), id, 2); err != nil {
		t.Fatal(err)
	}
	w.on["plan.v2"] = func(context.Context, Job) (Result, error) {
		return says(planAnswer{Milestones: []milestonePlan{{ID: "N1", Goal: "quick checkout", DependsOn: []string{"M1"}, Requirements: []string{"R2", "R3"}, Commands: []string{"check checkout"}}}}), nil
	}
	w.tasks["N1"] = w.tasks["M2"]
	p.mustRun(id, RunCompleted)
	has(t, "new plan", w.job("plan.v2").Prompt, "for these requirements: R2, R3.", "Milestone M1: the cart is there")
	if n := len(slices.DeleteFunc(w.names(), func(n string) bool { return n != "M1.T1.worker" })); n != 1 {
		t.Errorf("work of the passed milestone was done %d times", n)
	}
}

func TestLimitsStopTheRunAndRaisingThemGoesOn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason string
		use          func(w *world, job Job) // what T1 of M1 does while T2 runs
		raise        Limits
	}{
		{"cost", "cost limit", func(_ *world, job Job) { job.Spent(Usage{CostUSD: 100}) }, Limits{USD: 300}},
		{"tokens", "token limit", func(_ *world, job Job) { job.Spent(Usage{InputTokens: 2000000}) }, Limits{Tokens: 9000000}},
		{"output", "token limit", func(_ *world, job Job) { job.Spent(Usage{OutputTokens: 900000000}) }, Limits{Tokens: 2000000000}},
		{"time", "time limit", func(w *world, _ Job) { w.clock.advance(601 * time.Minute) }, Limits{Minutes: 6000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			started := make(chan struct{})
			w.on["M1.T2.worker"] = func(ctx context.Context, _ Job) (Result, error) {
				close(started)
				<-ctx.Done() // a long task, which the limit has to end
				return Result{Usage: Usage{InputTokens: 7}}, ctx.Err()
			}
			w.on["M1.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
				<-started
				w.write(job, "half")
				w.clock.asked(ctx, 600*time.Minute) // else the time could pass before the run watches it
				tc.use(w, job)
				<-ctx.Done()
				return Result{Usage: Usage{InputTokens: 5}}, ctx.Err()
			}
			p := w.process()
			id := p.approved(testSpec)
			st := p.mustRun(id, RunBlocked)
			has(t, "reason", st.Reason, tc.reason)
			if !slices.Equal(st.Choices, []Choice{ChoiceRaise, ChoiceReduce, ChoiceCancel}) {
				t.Errorf("choices at the limit: %q", st.Choices)
			}
			if tc.name == "cost" && st.Usage.CostUSD < 100 {
				t.Errorf("the run has cost %.2f USD, less than the 100 its agent had told", st.Usage.CostUSD)
			}
			if got := len(w.names()); got != 4 || len(st.Running) != 0 {
				t.Errorf("%d agents were started and %q still run", got, st.Running)
			}
			if again := p.mustRun(id, RunBlocked); !strings.Contains(again.Reason, tc.reason) || len(w.names()) != 4 {
				t.Errorf("resumed at the limit, the run is blocked by %q after %q", again.Reason, w.names())
			}
			if err := p.Raise(t.Context(), id, tc.raise); err != nil {
				t.Fatal(err)
			}
			delete(w.on, "M1.T1.worker")
			delete(w.on, "M1.T2.worker")
			p.mustRun(id, RunCompleted)
			// What was paid for is not done again from the beginning.
			job := w.job("M1.T1.worker")
			has(t, "the prompt after the stop", job.Prompt, "were stopped in the middle", "cart/add/T1.txt")
			w.closed()
		})
	}
	t.Run("messages", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		p := w.process()
		id := p.approved(testSpec)
		if _, err := p.sql().ExecContext(t.Context(), `UPDATE teamwork_runs SET limits_json = replace(limits_json, '"Messages":200', '"Messages":5');`); err != nil {
			t.Fatal(err)
		}
		st := p.mustRun(id, RunBlocked)
		has(t, "reason", st.Reason, "message limit", "5 messages")
		if len(w.names()) != 5 {
			t.Errorf("%d messages were sent, want 5", len(w.names()))
		}
		if err := p.Raise(t.Context(), id, Limits{Messages: 100}); err != nil {
			t.Fatal(err)
		}
		if st = p.mustRun(id, RunCompleted); st.Messages != 15 {
			t.Errorf("%d messages in the end, want 15: something was done twice", st.Messages)
		}
	})
}

func TestTimeSpentWaitingForTheUserDoesNotCount(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	w.on["M1.orchestrator"] = func(ctx context.Context, job Job) (Result, error) {
		pass := func(waiting bool, minutes int) {
			p.waits.Store(waiting)
			for range minutes * int(time.Minute/waitingTick) {
				w.clock.asked(ctx, waitingTick)
				w.clock.advance(waitingTick)
			}
			w.clock.asked(ctx, waitingTick)
		}
		pass(false, 10)
		pass(true, 40) // longer than the run may take
		pass(false, 10)
		return w.usual(ctx, job)
	}
	st := p.mustRun(p.approved(strings.Replace(testSpec, "minutes: 600", "minutes: 30", 1)), RunCompleted)
	if st.Active != 20*time.Minute {
		t.Errorf("the run worked for %s, want 20m", st.Active)
	}
}

func TestTimeIsCheckedBeforeEveryPrompt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.clock.late = true
	for _, name := range []string{"M1.orchestrator", "M1.critic.r0"} {
		w.on[name] = func(ctx context.Context, job Job) (Result, error) {
			w.clock.advance(350 * time.Minute)
			return w.usual(ctx, job)
		}
	}
	p := w.process()
	st := p.mustRun(p.approved(testSpec), RunBlocked)
	has(t, "reason", st.Reason, "time limit", "600 minutes")
	if names := w.names(); names[len(names)-1] != "M1.critic.r0" || st.Active != 700*time.Minute {
		t.Errorf("the last agent was %s after %s", names[len(names)-1], st.Active)
	}
}

func TestACommandKilledByAPauseIsNoEvidence(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	good := w.command["check cart"]
	w.command["check cart"] = func(map[string]string) (int, string) {
		if err := p.Pause(t.Context(), id); err != nil {
			t.Error(err)
		}
		return 137, "killed"
	}
	p.mustRun(id, RunPaused)
	w.command["check cart"] = good
	if st := p.mustRun(id, RunCompleted); st.Milestones[0].Round != 0 {
		t.Errorf("M1 was repaired %d times because of a pause", st.Milestones[0].Round)
	}
}

func TestEvidenceOfAFinalAuditIsNotUsedAfterTheScopeChanged(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	good := w.command["check checkout"]
	w.command["check checkout"] = func(files map[string]string) (int, string) {
		if len(w.ran) == 4 { // the final audit has the evidence of check cart
			if err := p.Pause(t.Context(), id); err != nil {
				t.Error(err)
			}
		}
		return good(files)
	}
	p.mustRun(id, RunPaused)
	equal(t, "commands", w.ran[2:], []string{"check cart", "check checkout"})
	if _, err := p.Propose(t.Context(), id, strings.Replace(testSpec, "The code reads well", "The code reads very well", 1)); err != nil {
		t.Fatal(err)
	}
	if err := p.Approve(t.Context(), id, 2); err != nil {
		t.Fatal(err)
	}
	w.on["plan.v2"] = func(context.Context, Job) (Result, error) {
		return says(planAnswer{Milestones: []milestonePlan{{ID: "N1", Goal: "it reads well", Requirements: []string{"R3"}}}}), nil
	}
	w.tasks["N1"] = []taskPlan{testTask("T1", nil, "docs")}
	p.mustRun(id, RunCompleted)
	equal(t, "commands after the change", w.ran[4:], []string{"check cart", "check checkout"})
}

func TestAChangedRequirementIsPlannedAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.handoff"] = func(context.Context, Job) (Result, error) {
		return says(handoffAnswer{Next: "ask", StopCondition: "the budget is half used"}), nil
	}
	p := w.process()
	id := p.approved(testSpec)
	p.mustRun(id, RunPaused)
	if _, err := p.Propose(t.Context(), id, strings.Replace(testSpec, "The cart adds up", "The cart adds up with tax", 1)); err != nil {
		t.Fatal(err)
	}
	if err := p.Approve(t.Context(), id, 2); err != nil {
		t.Fatal(err)
	}
	w.on["plan.v2"] = func(context.Context, Job) (Result, error) { return Result{}, errors.New("enough seen") }
	p.mustRun(id, RunBlocked)
	has(t, "new plan", w.job("plan.v2").Prompt, "for these requirements: R1, R2, R3.")
}

func TestWorkFinishedWhenALimitIsReachedIsKept(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M2.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
		res, err := w.usual(ctx, job)
		res.Usage = Usage{CostUSD: 100}
		return res, err
	}
	p := w.process()
	id := p.approved(testSpec)
	p.mustRun(id, RunBlocked)
	if task := p.state(id).tasks[2]; task.State != TaskDone || w.files["checkout/T1.txt"] != "good" {
		t.Errorf("the finished task is %s and its file %q", task.State, w.files["checkout/T1.txt"])
	}
}

func TestPauseResumeAndCancel(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	w.on["M1.T1.worker"] = func(ctx context.Context, _ Job) (Result, error) {
		if err := p.Pause(ctx, id); err != nil {
			t.Error(err)
		}
		<-ctx.Done()
		return Result{}, ctx.Err()
	}
	st := p.mustRun(id, RunPaused)
	if st.Reason != "paused by the user" || st.Milestones[0].State != MilestoneInProgress || st.Milestones[0].Tasks[0].State != TaskPending {
		t.Errorf("paused run: %+v", st)
	}
	if err := p.Pause(t.Context(), id); err == nil {
		t.Error("a paused run was paused again")
	}
	w.on["M1.T1.worker"] = w.usual
	w.on["M2.critic.r0"] = func(ctx context.Context, _ Job) (Result, error) {
		if err := p.Cancel(ctx, id, "not needed any more"); err != nil {
			t.Error(err)
		}
		<-ctx.Done()
		return Result{}, ctx.Err()
	}
	st = p.mustRun(id, RunCancelled)
	if st.Milestones[0].State != MilestonePassed || st.Milestones[1].State != MilestoneCancelled {
		t.Errorf("milestones of the cancelled run: %+v", st.Milestones)
	}
	has(t, "report", p.state(id).report(), "M1, passed", "M2, cancelled", "not needed any more")
}

// A run whose process died is still marked as running. Whoever opens it next can
// also stop it without driving it first.
func TestARunLeftByADeadProcessCanBeStopped(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	first := w.process()
	id := first.approved(testSpec)
	ctx, kill := context.WithCancel(t.Context())
	w.on["M1.T1.worker"] = func(ctx context.Context, _ Job) (Result, error) {
		kill()
		return Result{}, ctx.Err()
	}
	if _, err := first.Engine.Run(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
	p := w.process()
	if st, err := p.Status(t.Context(), id); err != nil || st.State != RunRunning || len(st.Running) == 0 {
		t.Fatalf("the dead run is %+v, %v", st, err)
	}
	if err := p.Pause(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	st, err := p.Status(t.Context(), id)
	if err != nil || st.State != RunPaused || len(st.Running) != 0 || st.Milestones[0].Tasks[0].State != TaskPending {
		t.Errorf("after the pause: %+v, %v", st, err)
	}
	if err := p.Cancel(t.Context(), id, ""); err != nil {
		t.Fatal(err)
	}
	if st, err = p.Status(t.Context(), id); err != nil || st.State != RunCancelled {
		t.Errorf("after the cancellation: %+v, %v", st, err)
	}
}

// What an agent failed to do is tried again when the user resumes the run, in
// whatever part of a milestone that was.
func TestAFailedAgentIsTriedAgainOnResume(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"M1.orchestrator", "M1.T2.worker", "M1.critic.r0", "M1.T1.r1.worker", "M1.handoff", "success_auditor.r0"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.on["M1.challenger.r0"] = func(context.Context, Job) (Result, error) {
				return fails(blocking("cart/add/T1.txt", "breaks")), nil
			}
			w.on[name] = func(context.Context, Job) (Result, error) { return Result{Answer: "no idea", Finished: true}, nil }
			p := w.process()
			id := p.approved(testSpec)
			st := p.mustRun(id, RunBlocked)
			has(t, "reason", st.Reason, name+" gave no usable answer")
			if !slices.Contains(st.Choices, ChoiceResume) {
				t.Errorf("choices: %q", st.Choices)
			}
			before := w.names()
			delete(w.on, name)
			p.mustRun(id, RunCompleted)
			after := w.names()[len(before):]
			if after[0] != name {
				t.Errorf("the run went on with %q, want %s", after[0], name)
			}
			for _, again := range after[1:] {
				if slices.Contains(before, again) {
					t.Errorf("%s had finished and ran again", again)
				}
			}
		})
	}
}

func TestNothingRunsBeforeApproval(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id, err := p.Create(t.Context(), testSpec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Engine.Run(t.Context(), id); !errors.Is(err, ErrNotApproved) {
		t.Errorf("Run = %v, want ErrNotApproved", err)
	}
	if st, err := p.Status(t.Context(), id); err != nil || st.State != RunDraft || st.SpecVersion != 0 || len(w.names()) != 0 {
		t.Errorf("status %+v, %v after %q", st, err, w.names())
	}
	if _, err := p.Engine.Run(t.Context(), "tw-nothing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Run of an unknown run = %v, want ErrNotFound", err)
	}
}

func TestOneRunIsDrivenByOneEngine(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p, other := w.process(), w.process()
	id := p.approved(testSpec)
	w.on["M1.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
		if _, err := other.Engine.Run(ctx, id); !errors.Is(err, ErrRunning) || err.Error() != "another kode works on "+id {
			t.Errorf("a second engine: %v, want ErrRunning", err)
		}
		if err := other.Cancel(ctx, id, ""); !errors.Is(err, ErrRunning) {
			t.Errorf("Cancel from a second engine: %v, want ErrRunning", err)
		}
		if st, err := other.Status(ctx, id); err != nil || st.State != RunRunning || len(st.Running) == 0 {
			t.Errorf("a second engine sees %+v, %v", st, err)
		}
		return w.usual(ctx, job)
	}
	p.mustRun(id, RunCompleted)
	if ids, err := other.Runs(t.Context()); err != nil || !slices.Equal(ids, []string{id}) {
		t.Errorf("Runs = %q, %v", ids, err)
	}

	// Even an engine that lost its lock cannot write over what another did.
	s, _, release, err := p.open(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	s.revision--
	if err := s.change(func(*txn) error { return nil }, event{Kind: "late"}); !errors.Is(err, errChanged) {
		t.Errorf("a change on an old revision: %v, want errChanged", err)
	}
}

func TestAFailedCallIsTriedAgainAfterGrowingPauses(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	failing := 2
	w.on["M1.critic.r0"] = func(ctx context.Context, job Job) (Result, error) {
		if failing == 0 {
			return w.usual(ctx, job)
		}
		failing--
		return Result{}, errors.New("HTTP 529: overloaded")
	}
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunCompleted)
	if !slices.Equal(w.clock.waited, retryPauses[:2]) || !slices.IsSorted(retryPauses) {
		t.Errorf("it waited %v of %v", w.clock.waited, retryPauses)
	}
	if !w.told("M1.critic.r0 could not run (HTTP 529: overloaded); it is tried again in 30s") {
		t.Errorf("the user was told %q", w.lines)
	}
	if n := len(slices.DeleteFunc(w.names(), func(n string) bool { return n != "M1.critic.r0" })); n != 3 || st.Messages != 17 {
		t.Errorf("the critic was called %d times, in %d messages", n, st.Messages)
	}

}

// A run goes on when its provider comes back, also after days, and after it refused the key.
// What it waited does not count as time in which it worked.
func TestAProviderThatIsAwayForDaysDoesNotEndARun(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err   error
		first time.Duration
	}{
		"it is down":          {errors.New("HTTP 529"), retryPauses[0]},
		"it refuses the key":  {llm.NewAPIError(&httpclient.StatusError{StatusCode: 401}, "m"), 15 * time.Minute},
		"there is no key now": {fmt.Errorf("main: %w", llm.ErrNoAPIKey), 15 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			var jobs []Job
			w.on["M1.critic.r0"] = func(ctx context.Context, job Job) (Result, error) {
				if jobs = append(jobs, job); len(jobs) > 60 {
					return w.usual(ctx, job)
				}
				job.Spent(Usage{CostUSD: 0.01}) // it got somewhere
				return Result{}, tc.err
			}
			p := w.process()
			st := p.mustRun(p.approved(testSpec), RunCompleted)
			if waited := w.clock.waited; len(waited) != 60 || waited[0] != tc.first || waited[59] != time.Hour {
				t.Errorf("it waited %v", waited)
			}
			if st.Active > time.Hour {
				t.Errorf("it says that it worked for %s", st.Active)
			}
			if again := jobs[60]; again.FollowUp == llm.Refused(tc.err) { // the conversation may be what was refused
				t.Errorf("it is asked again with %+v", again)
			}
		})
	}
}

func TestAFailedCallGoesOnWhereItWas(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	var jobs []Job
	w.on["M1.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
		jobs = append(jobs, job)
		switch len(jobs) {
		case 1: // it never got through
			return Result{}, errors.New("HTTP 529")
		case 2: // half of the work is done
			w.write(job, "half")
			job.Spent(Usage{CostUSD: 4})
			return Result{}, errors.New("connection reset")
		case 3:
			return Result{}, errors.New("HTTP 529")
		}
		if got := w.read(job.Place, "cart/add/T1.txt"); got != "half" {
			t.Errorf("its file holds %q, want what it had written before", got)
		}
		return w.usual(ctx, job)
	}
	st := p.mustRun(p.approved(testSpec), RunCompleted)
	if len(jobs) != 4 {
		t.Fatalf("the worker was called %d times, want 4", len(jobs))
	}
	if jobs[1].FollowUp || jobs[1].Prompt != jobs[0].Prompt {
		t.Error("a call that got nowhere was not simply made again")
	}
	for i, job := range jobs[2:] {
		if !job.FollowUp || strings.Contains(job.Prompt, "<specification>") {
			t.Errorf("call %d begins the work again: %.200s", i+3, job.Prompt)
		}
		has(t, "prompt", job.Prompt, "connection", "go on where you were")
	}
	if st.Usage.CostUSD < 4 || st.Usage.CostUSD > 5 {
		t.Errorf("the run has cost %.2f USD, want the 4 only once", st.Usage.CostUSD)
	}
}

func TestALimitOfTheUserIsNotTriedAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	w.on["M1.critic.r0"] = func(context.Context, Job) (Result, error) {
		return Result{}, fmt.Errorf("call the model: %w", LastingError{errors.New("stopped by the spend cap")})
	}
	st := p.mustRun(id, RunBlocked)
	has(t, "reason", st.Reason, "M1.critic.r0 could not run", "stopped by the spend cap")
	if len(w.clock.waited) != 0 || !slices.Contains(st.Choices, ChoiceResume) {
		t.Errorf("it waited %v and offers %q", w.clock.waited, st.Choices)
	}
	delete(w.on, "M1.critic.r0")
	p.mustRun(id, RunCompleted)
}

func TestAPauseEndsTheWaitForAnotherTry(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.clock.late = true
	p := w.process()
	id := p.approved(testSpec)
	w.on["plan.v1"] = func(ctx context.Context, _ Job) (Result, error) {
		go func() { // once the wait has begun
			for !w.told("tried again") {
				time.Sleep(time.Millisecond)
			}
			if err := p.Pause(ctx, id); err != nil {
				t.Error(err)
			}
		}()
		return Result{}, errors.New("HTTP 529")
	}
	p.mustRun(id, RunPaused)
}

func TestAnAgentThatTheUserStoppedPausesTheRun(t *testing.T) {
	t.Parallel()
	for name, err := range map[string]error{"with an error": context.Canceled, "without": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.on["M1.T1.worker"] = func(context.Context, Job) (Result, error) { return Result{Stopped: true}, err }
			p := w.process()
			id := p.approved(testSpec)
			st := p.mustRun(id, RunPaused)
			if st.Reason != "you stopped M1.T1.worker" || !slices.Contains(st.Choices, ChoiceResume) || len(w.clock.waited) != 0 {
				t.Errorf("%q, %q after waiting %v", st.Reason, st.Choices, w.clock.waited)
			}
			if !w.told("You stopped M1.T1.worker: the run pauses") {
				t.Errorf("the user was told %q", w.lines)
			}
			if tasks := st.Milestones[0].Tasks; tasks[0].State != TaskPending || tasks[1].State != TaskDone {
				t.Errorf("tasks: %+v", tasks)
			}
			delete(w.on, "M1.T1.worker")
			p.mustRun(id, RunCompleted)
		})
	}
}

func TestARunCanBeStoppedWhileItIsBeingOpened(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		stop func(p *process, id string) error
		want RunState
	}{
		{"pause", func(p *process, id string) error { return p.Pause(p.w.t.Context(), id) }, RunPaused},
		{"cancel", func(p *process, id string) error { return p.Cancel(p.w.t.Context(), id, "") }, RunCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, fails := range []bool{true, false} { // whether opening notices it
				w := newWorld(t)
				p := w.process()
				id := p.approved(testSpec)
				p.opening = func(ctx context.Context) error {
					if err := tc.stop(p, id); err != nil {
						t.Error(err)
					}
					if fails {
						return ctx.Err()
					}
					return nil
				}
				p.mustRun(id, tc.want)
				if len(w.names()) != 0 {
					t.Errorf("agents ran: %q", w.names())
				}
			}
		})
	}
}

// The key ran out while a challenger tried things out. What it wrote is there for
// the next start, and goes when it has judged.
func TestAChallengerThatWasCutOffKeepsItsPlace(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	const name = "M1.challenger.r0"
	w.on[name] = func(_ context.Context, job Job) (Result, error) {
		w.put(job.Place, job.Place.ScratchDir+"/try.go", "a test")
		return Result{}, LastingError{errors.New("HTTP 403: no money left")}
	}
	p := w.process()
	id := p.approved(testSpec)
	has(t, "reason", p.mustRun(id, RunBlocked).Reason, "no money left")
	w.on[name] = func(_ context.Context, job Job) (Result, error) {
		if w.read(job.Place, job.Place.ScratchDir+"/try.go") != "a test" {
			t.Error("its test is gone")
		}
		return Result{Answer: `{"verdict":"pass","checked":["the test"],"findings":[]}`, Finished: true}, nil
	}
	p.mustRun(id, RunCompleted)
	w.closed()
}

func TestAWorkerThatCannotGoOnBlocksTheRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	w.on["M2.T1.worker"] = func(context.Context, Job) (Result, error) {
		return says(workerAnswer{Status: "blocked", Summary: "I need to change the payment"}), nil
	}
	st := p.mustRun(id, RunBlocked)
	has(t, "reason", st.Reason, "T1 cannot go on", "I need to change the payment")
	if m := st.Milestones[1]; m.State != MilestoneFailed || m.Tasks[0].State != TaskFailed {
		t.Errorf("M2 is %s and its task %s, want both failed", m.State, m.Tasks[0].State)
	}
	w.on["M2.T1.worker"] = w.usual
	p.mustRun(id, RunCompleted)
}

// A disk that is full for a while ends no run: nobody may be there to resume it.
func TestARunGoesOnWhenTheDiskHasRoomAgain(t *testing.T) {
	t.Parallel()
	for name, full := range map[string]func(t *testing.T, w *world, p *process) (again func()){
		"the run cannot be written down": func(t *testing.T, w *world, p *process) func() {
			closed := func(yes string) {
				db, err := p.db.DB(t.Context())
				if err == nil {
					_, err = db.ExecContext(t.Context(), "PRAGMA query_only = "+yes)
				}
				if err != nil {
					t.Error(err)
				}
			}
			first := true
			w.on["M1.T2.worker"] = func(_ context.Context, job Job) (Result, error) {
				if first {
					first = false
					closed("ON")
				}
				w.write(job, "good")
				return says(workerAnswer{Status: workerDone, Summary: "done"}), nil
			}
			return func() { closed("OFF") }
		},
		"no place can be opened for a task": func(_ *testing.T, w *world, _ *process) func() {
			w.full = errors.New("git add exited 128: fatal: unable to write loose object file: No space left on device")
			return func() {
				w.mu.Lock()
				defer w.mu.Unlock()
				w.full = nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			p := w.process()
			id := p.approved(testSpec)
			again, tries, notify := full(t, w, p), 0, p.opts.Notify
			p.opts.Notify = func(line string) {
				if notify(line); strings.HasPrefix(line, "The run cannot go on for now (") {
					if tries++; tries == 2 {
						again()
					}
				}
			}
			p.mustRun(id, RunCompleted)
			if tries != 2 {
				t.Errorf("it says %d times that it cannot go on: %q", tries, w.lines)
			}
		})
	}
}
