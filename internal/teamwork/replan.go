package teamwork

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// maxReplans is how often the tasks of one milestone may be changed because one
// of them could not go on. After that the user is asked.
const maxReplans = 3

const (
	decisionChange = "change"
	decisionRefuse = "refuse"
)

type replanAnswer struct {
	Decision string     `json:"decision" jsonschema:"change, or refuse when the task is right as it is or needs what the specification does not allow"`
	Reason   string     `json:"reason" jsonschema:"why, for the worker and for the user"`
	Tasks    []taskPlan `json:"tasks" jsonschema:"what is done in place of the task: one task or several; empty when you refuse"`
}

// check validates the tasks in place of failed together with those that are
// still to do beside them.
func (a *replanAnswer) check(st *state, m milestone, failed task) Problems {
	var out Problems
	if strings.TrimSpace(a.Reason) == "" {
		out = append(out, "reason is empty")
	}
	switch a.Decision {
	case decisionRefuse:
		return out
	case decisionChange:
	default:
		return append(out, fmt.Sprintf("decision is %q: it must be change or refuse", a.Decision))
	}
	var done []string
	var beside []taskPlan
	for _, t := range st.tasksOf(m, -1) {
		if slices.ContainsFunc(a.Tasks, func(p taskPlan) bool { return strings.EqualFold(p.ID, t.ID) }) {
			out = append(out, fmt.Sprintf("the task id %s belongs to another task: use a new one", strings.ToLower(t.ID)))
		}
		switch {
		case t.State == TaskDone:
			done = append(done, t.ID)
		case t.State != TaskCancelled && t.ID != failed.ID:
			plan := t.behind(failed.ID, a.ids()).Plan
			plan.Owned = t.owned()
			beside = append(beside, plan)
		}
	}
	out = append(out, taskProblems(a.Tasks, beside, done, st.access())...)
	if len(a.Tasks) == 1 && a.Tasks[0].Instructions == failed.Plan.Instructions && slices.Equal(a.Tasks[0].Owned, failed.owned()) {
		out = append(out, "this is the same task again, which would end the same: change its paths or its instructions, or refuse")
	}
	return out
}

func (a *replanAnswer) ids() []string {
	out := make([]string, 0, len(a.Tasks))
	for _, t := range a.Tasks {
		out = append(out, t.ID)
	}
	return out
}

// behind makes a task that waits for old wait for those in its place.
func (t task) behind(old string, now []string) task {
	if i := slices.Index(t.Plan.DependsOn, old); i >= 0 {
		t.Plan.DependsOn = slices.Concat(t.Plan.DependsOn[:i], now, t.Plan.DependsOn[i+1:])
	}
	return t
}

// failed is a task of the round that could not go on.
func (st *state) failed(m milestone) (task, bool) {
	tasks := st.tasksOf(m, m.Round)
	i := slices.IndexFunc(tasks, func(t task) bool { return t.State == TaskFailed })
	if i < 0 {
		return task{}, false
	}
	return tasks[i], true
}

// verdict is why a failed task is a matter for the user: what its orchestrator
// said, or that it may not change anything any more. It is empty while the
// orchestrator has to be asked.
func (st *state) verdict(m milestone, failed task) string {
	if failed.Refused != "" {
		return "its orchestrator says: " + failed.Refused
	}
	replaced := 0
	for _, t := range st.tasksOf(m, -1) {
		if len(t.ReplacedBy) > 0 {
			replaced++
		}
	}
	if replaced >= maxReplans {
		return fmt.Sprintf("the tasks of this milestone were changed %d times already", replaced)
	}
	return ""
}

// replan has the orchestrator of the milestone decide about a task that could
// not go on: it can give its work other paths, instructions or tasks, or say
// no. Only then is the user asked.
func (s *session) replan(ctx context.Context, st *state, m milestone, failed task) error {
	if verdict := st.verdict(m, failed); verdict != "" {
		return &stopError{state: RunBlocked, milestone: m.ID, as: MilestoneFailed, reason: failed.Reason + "; " + verdict}
	}
	job := Job{Name: m.ID + "." + failed.ID + ".orchestrator", Role: RoleOrchestrator, Prompt: replanPrompt(st, m, failed), Access: st.access()}
	answer, agent, err := ask(ctx, s, m.ID, job, func(a *replanAnswer) (Problems, error) { return a.check(st, m, failed), nil })
	if err != nil {
		return err
	}
	if answer.Decision == decisionRefuse {
		failed.Refused = answer.Reason
		return s.change(func(t *txn) error { return errors.Join(t.saveTask(failed), t.endAgent(agent, "done")) },
			event{Kind: "task_change_refused", Milestone: m.ID, Agent: job.Name, Detail: failed.ID + ": " + answer.Reason})
	}
	ids := answer.ids()
	what := fmt.Sprintf("%s was replaced by %s", failed.ID, strings.Join(ids, ", "))
	return s.change(func(t *txn) error {
		errs := []error{t.endAgent(agent, "done")}
		position := 0
		for _, other := range st.tasksOf(m, m.Round) {
			position = max(position, other.Position+1)
			if other.State == TaskPending {
				errs = append(errs, t.saveTask(other.behind(failed.ID, ids)))
			}
		}
		for i, plan := range answer.Tasks {
			errs = append(errs, t.saveTask(task{Milestone: m.ID, ID: plan.ID, Position: position + i, Round: m.Round, State: TaskPending,
				taskBody: taskBody{Plan: plan, Repairs: failed.Repairs, Faults: failed.Faults, Granted: st.granted(m, failed, plan)}}))
		}
		failed.State, failed.ReplacedBy = TaskCancelled, ids
		return errors.Join(append(errs, t.saveTask(failed))...)
	}, event{Kind: "task_replaced", Milestone: m.ID, Agent: job.Name, Detail: what,
		line: fmt.Sprintf("Milestone %s: task %s could not go on and was replaced by %s", m.ID, failed.ID, strings.Join(ids, ", "))},
		event{Kind: eventDecision, Milestone: m.ID, Agent: job.Name, Detail: shorten(what+": "+answer.Reason, 1000)})
}

// granted are the paths in plan that no task of the milestone had before. The
// task that a repair belongs to keeps them for later repairs.
func (st *state) granted(m milestone, failed task, plan taskPlan) []string {
	if failed.Repairs == "" {
		return nil
	}
	var known []string
	for _, t := range st.tasksOf(m, 0) {
		known = append(known, t.owned()...)
	}
	return slices.DeleteFunc(slices.Clone(plan.Owned), func(p string) bool { return slices.Contains(known, p) })
}

func replanPrompt(st *state, m milestone, failed task) string {
	p := begin(st, "You are the orchestrator of one milestone of a software project. One of its tasks could not go on, and you decide what is done about it. You read and plan; you change nothing.")
	p.say("What was done before this milestone, from the documents of the earlier ones:")
	p.data("handoffs", st.handoffs())
	describeMilestone(p, st, m)
	var tasks []string
	for _, t := range st.tasksOf(m, m.Round) {
		line := fmt.Sprintf("%s (%s), %s: owns %s, depends on %s", t.ID, t.State, t.Plan.Title, words(t.owned()), words(t.Plan.DependsOn))
		if t.Result != nil {
			line += ". Its worker says: " + shorten(t.Result.Summary, 500)
		}
		tasks = append(tasks, line)
	}
	p.say("Its tasks as they are now:")
	p.data("tasks", list(tasks))
	p.say("The task that could not go on is %s:", failed.ID)
	p.data("task", failed.Plan.Title+"\n\n"+failed.Plan.Instructions)
	if len(failed.Faults) > 0 {
		p.say("It repairs these faults, which stay a part of whatever takes its place:")
		p.data("faults", listFaults(failed.Faults))
	}
	p.say("How it ended:")
	p.data("reason", failed.Reason)
	p.say(`Look at the code first. Then decide:
- change: give the tasks that are done in place of %s. Each has a new id. It can have other owned_paths, clearer instructions, a question for an explorer, or be a part of the work. Tasks that waited for %s wait for all of them. The other tasks stay as they are.
- refuse: when the task can be done as it is, or when it needs what the specification does not allow. The user is asked then.
What a worker asks for is a wish and no permission: give only what this milestone needs. owned_paths must not overlap with those of a task that can run at the same time.`, failed.ID, failed.ID)
	return p.answer(`{"decision": "change or refuse", "reason": "...", "tasks": [` + taskShape + `]}`)
}
