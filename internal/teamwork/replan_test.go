package teamwork

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func needs(what string) func(context.Context, Job) (Result, error) {
	return func(context.Context, Job) (Result, error) {
		return says(workerAnswer{Status: "blocked", Summary: "I need " + what}), nil
	}
}

func replaces(tasks ...taskPlan) func(context.Context, Job) (Result, error) {
	return func(context.Context, Job) (Result, error) {
		return says(replanAnswer{Decision: decisionChange, Reason: "the milestone needs it", Tasks: tasks}), nil
	}
}

func TestABlockedWorkerAsksItsOrchestratorBeforeTheUser(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.tasks["M1"] = append(w.tasks["M1"], testTask("T3", []string{"T1"}, "cart/all"))
	w.on["M1.T1.worker"] = needs("cart/shared as well")
	w.on["M1.T1.orchestrator"] = replaces(testTask("T4", nil, "cart/shared"), testTask("T5", []string{"T4"}, "cart/add", "cart/shared"))
	w.command["check cart"] = wants("cart/shared/T4.txt", "cart/add/T5.txt", "cart/sum/T2.txt", "cart/all/T3.txt")
	w.on["M1.T3.worker"] = func(ctx context.Context, job Job) (Result, error) {
		if w.places[job.Place.Name]["cart/add/T5.txt"] != "good" {
			t.Error("T3 waited for T1, and not for what replaced it")
		}
		return w.usual(ctx, job)
	}
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunCompleted)

	job := w.job("M1.T1.orchestrator")
	if job.Role != RoleOrchestrator || job.FollowUp || len(job.Access.Owned) != 0 {
		t.Errorf("who was asked: %+v", job)
	}
	has(t, "question", job.Prompt, "I need cart/shared as well", "the cart is there", "T2", "owns cart/sum", "Build a shop")
	var states []string
	for _, task := range st.Milestones[0].Tasks {
		states = append(states, task.ID+" "+string(task.State))
	}
	equal(t, "tasks", states, []string{"T1 cancelled", "T2 done", "T3 done", "T4 done", "T5 done"})
	if !w.told("Milestone M1: task T1 could not go on and was replaced by T4, T5") {
		t.Errorf("the user was told %q", w.lines)
	}
	has(t, "decisions", strings.Join(p.state(id).notesOf(eventDecision, "M1"), "\n"), "T1 was replaced by T4, T5: the milestone needs it")
}

func TestWhatTheOrchestratorRefusesGoesToTheUser(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.T1.worker"] = needs("the payment")
	w.on["M1.T1.orchestrator"] = func(context.Context, Job) (Result, error) {
		return says(replanAnswer{Decision: decisionRefuse, Reason: "the payment is out of scope"}), nil
	}
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunBlocked)
	has(t, "reason", st.Reason, "I need the payment", "the payment is out of scope")
	if m := st.Milestones[0]; m.State != MilestoneFailed || m.Tasks[0].State != TaskFailed || !slices.Contains(st.Choices, ChoiceResume) {
		t.Errorf("M1 is %s, T1 %s, choices %q", m.State, m.Tasks[0].State, st.Choices)
	}
	first := w.job("M1.T1.worker").Prompt
	w.on["M1.T1.worker"] = w.usual
	p.mustRun(id, RunCompleted)
	second := w.job("M1.T1.worker").Prompt
	hasNot(t, "first prompt", first, "I need the payment")
	has(t, "prompt after the user resumed", second, "I need the payment", "the payment is out of scope")
}

func TestATaskWithoutAUsableAnswerGoesToTheOrchestratorToo(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.T1.worker"] = func(context.Context, Job) (Result, error) { return Result{}, nil } // never finished
	smaller := testTask("T1a", nil, "cart/add")
	smaller.Instructions = "write only the first half"
	w.on["M1.T1.orchestrator"] = replaces(smaller)
	w.command["check cart"] = wants("cart/add/T1a.txt", "cart/sum/T2.txt")
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)
	has(t, "question", w.job("M1.T1.orchestrator").Prompt, "stopped before you had finished")
}

func TestTasksAreReplacedOnlySoOften(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.T1.worker"] = needs("more")
	last := "T1"
	for i := range maxReplans + 1 {
		next := fmt.Sprintf("N%d", i)
		w.on["M1."+last+".orchestrator"] = replaces(testTask(next, nil, "cart/add", "cart/"+next))
		w.on["M1."+next+".worker"] = needs("more")
		last = next
	}
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunBlocked)
	has(t, "reason", st.Reason, "the worker of task N2 cannot go on: I need more", fmt.Sprintf("were changed %d times", maxReplans))
	w.on["M1.N2.worker"] = w.usual // the user has helped
	w.command["check cart"] = wants("cart/add/N2.txt")
	p.mustRun(id, RunCompleted)
}

func TestReplacementProblems(t *testing.T) {
	t.Parallel()
	st := &state{SpecVersion: 1, specs: map[int]Spec{1: *mustSpec(t, testSpec)}}
	m := milestone{milestonePlan: milestonePlan{ID: "M1"}}
	add := func(state TaskState, plan taskPlan) task {
		k := task{Milestone: "M1", ID: plan.ID, Position: len(st.tasks), State: state, taskBody: taskBody{Plan: plan}}
		st.tasks = append(st.tasks, k)
		return k
	}
	add(TaskDone, testTask("T1", nil, "done"))
	failed := add(TaskFailed, testTask("T2", nil, "a"))
	add(TaskPending, testTask("T3", nil, "b"))
	add(TaskPending, testTask("T4", []string{"T2"}, "c"))
	change := func(tasks ...taskPlan) replanAnswer {
		return replanAnswer{Decision: decisionChange, Reason: "r", Tasks: tasks}
	}
	for _, tc := range []struct {
		name   string
		answer replanAnswer
		want   []string
	}{
		{"more paths", change(testTask("T5", []string{"T1"}, "a", "x")), nil},
		{"paths of a task that waits for it", change(testTask("T5", nil, "a", "c")), nil},
		{"paths of a finished task", change(testTask("T5", nil, "done")), nil},
		{"behind the task whose paths it needs", change(testTask("T5", []string{"T3"}, "b")), nil},
		{"refused", replanAnswer{Decision: decisionRefuse, Reason: "no"}, nil},
		{"paths of a task beside it", change(testTask("T5", nil, "b/x")), []string{"T5 and T3 can run at the same time"}},
		{"behind a task that waits for it", change(testTask("T5", []string{"T4"}, "a")), []string{"wait for each other"}},
		{"forbidden", change(testTask("T5", nil, "solutions/x")), []string{"forbidden path"}},
		{"an id that is taken", change(testTask("t3", nil, "a", "x")), []string{"the task id t3 belongs to another task"}},
		{"the same again", change(taskPlan{ID: "T5", Title: "again", Instructions: failed.Plan.Instructions, Owned: []string{"a"}}), []string{"the same task again"}},
		{"nothing", change(), []string{"tasks must have 1 to 12 entries"}},
		{"no reason", replanAnswer{Decision: decisionRefuse}, []string{"reason is empty"}},
		{"no decision", replanAnswer{Decision: "maybe", Reason: "r"}, []string{`decision is "maybe"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.answer.check(st, m, failed)
			if len(tc.want) == 0 && len(got) > 0 {
				t.Errorf("problems of a good answer: %q", got)
			}
			has(t, "problems", got.Error(), tc.want...)
		})
	}
}

func TestAReplacedRepairKeepsItsFaults(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	finds := func(file, text string) func(context.Context, Job) (Result, error) {
		return func(context.Context, Job) (Result, error) { return fails(blocking(file, text)), nil }
	}
	w.on["M1.critic.r0"] = finds("cart/sum/T2.txt", "rounds down")
	w.on["M1.T2.r1.worker"] = needs("lib/round")
	w.on["M1.T2.r1.orchestrator"] = replaces(testTask("T9", []string{"T1"}, "cart/sum", "lib/round")) // T1 was done in the round before
	w.on["M1.critic.r1"] = finds("lib/round/T9.txt", "rounds up")
	p := w.process()
	id := p.approved(testSpec)
	p.mustRun(id, RunCompleted)
	has(t, "replacement", w.job("M1.T9.worker").Prompt, "rounds down", "Repair exactly these")
	// The path that was granted belongs to T2 from now on.
	has(t, "second repair", w.job("M1.T2.r2.worker").Prompt, "rounds up", "lib/round")
}
