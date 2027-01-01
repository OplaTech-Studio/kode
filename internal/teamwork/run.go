package teamwork

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// maxTries is how often an agent may answer: once, and twice more when it is
// told what was wrong.
const maxTries = 3

// retryPauses are how long to wait before a call that failed is tried again.
// The last one comes again and again, see llm.NextTry.
var retryPauses = []time.Duration{10 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

// Run drives an approved run until it is completed, paused, blocked or
// cancelled, and returns how it stands then. It goes on where the run was,
// whether that was a pause or the death of a process. When ctx is cancelled it
// returns at once and writes nothing down, as if the process had died.
func (e *Engine) Run(ctx context.Context, id string) (Status, error) {
	work, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	// Before anything that takes time, so that Pause and Cancel find the run.
	if !e.register(id, stop) {
		return Status{}, fmt.Errorf("%w %s", ErrRunning, id)
	}
	defer e.forget(id)
	for failed := 1; ; failed++ {
		st, err := e.takeRun(ctx, work, id)
		if work.Err() != nil || !mayPass(err) {
			return st, err
		}
		pause := llm.NextTry(retryPauses, failed, err)
		if e.opts.Notify != nil {
			e.opts.Notify(e.opts.Scrub(fmt.Sprintf("The run cannot go on for now (%s); it is tried again in %s · /teamwork pause ends that", shorten(err.Error(), 300), pause)))
		}
		select {
		case <-e.opts.Clock.After(pause):
		case <-work.Done(): // what the user wants of the run is written down if that works now
		}
	}
}

// mayPass reports whether err is one of the disk or the database that ends by itself: nobody may be
// there who would resume the run then.
func mayPass(err error) bool {
	return err != nil && (sqlite.MayPass(err) || textutil.SaysDiskFull(err.Error()))
}

// takeRun takes the run up and drives it until it ends, work does or it fails.
func (e *Engine) takeRun(ctx, work context.Context, id string) (Status, error) {
	work, stop := context.WithCancelCause(work)
	defer stop(nil)
	s, st, release, err := e.open(ctx, id)
	if err != nil {
		return Status{}, err
	}
	defer release()
	switch {
	case st.State.ended():
		return Status{}, fmt.Errorf("%w: it is %s", ErrEnded, st.State)
	case st.SpecVersion == 0:
		return Status{}, ErrNotApproved
	}
	s.stop = stop
	e.drives(id, s)
	defer e.drives(id, nil)
	err = s.takeUp(work, st)
	if stopped, ok := errors.AsType[*stopError](err); ok && ctx.Err() == nil {
		if st, err = loadState(ctx, s.db, id); err == nil {
			err = s.end(st, stopped)
		}
	}
	if err != nil {
		return Status{}, err
	}
	// It has ended, whatever becomes of this process: the next one finds nothing to tell of it.
	if st, err = loadState(context.WithoutCancel(ctx), s.db, id); err != nil {
		return Status{}, err
	}
	s.document(st)
	if choices := st.choices(); len(choices) > 0 {
		texts := make([]string, 0, len(choices))
		for _, c := range choices {
			texts = append(texts, string(c))
		}
		s.tell("You can: " + strings.Join(texts, "; "))
	}
	return e.status(st), nil
}

func (e *Engine) register(id string, stop context.CancelCauseFunc) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active[id] != nil {
		return false
	}
	e.active[id] = stop
	return true
}

func (e *Engine) forget(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.active, id)
}

// drives notes the session of a run that is driven, or with nil that none is.
func (e *Engine) drives(id string, s *session) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.driven[id] = s; s == nil {
		delete(e.driven, id)
	}
}

// session is that of a run which this engine drives, or nil.
func (e *Engine) session(id string) *session {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.driven[id]
}

// tell shows the user a line, which may hold text of a model.
func (s *session) tell(line string) {
	if s.opts.Notify != nil {
		s.opts.Notify(s.opts.Scrub(line))
	}
}

// takeUp opens what the run works with and drives it.
func (s *session) takeUp(ctx context.Context, st *state) (err error) {
	s.crew, s.work, err = s.opts.Open(ctx, s.id)
	if ctx.Err() != nil {
		return s.halted(ctx)
	}
	if err != nil {
		return fmt.Errorf("open the workspace of %s: %w", s.id, err)
	}
	if err := s.begin(st); err != nil {
		return err
	}
	go func() {
		defer crash.Recover()
		s.watchTime(ctx)
	}()
	return s.drive(ctx)
}

// begin takes the run up: it puts back what was under way when the run
// stopped, and lets blocked parts be judged again, since the user may have
// changed what blocked them.
func (s *session) begin(st *state) error {
	s.active, s.spent = st.Active, map[int64]Usage{}
	for _, a := range st.agents {
		s.spent[a.ID] = a.Usage
		s.prompts += a.Prompts
	}
	s.mark = s.opts.Clock.Now()
	auditRound := st.AuditRound
	if g, ok := st.lastGate("", RoleSuccessAuditor, auditRound); ok && g.Round == auditRound && !g.ok() {
		auditRound++
	}
	verb := "resumed"
	if st.State == RunReady {
		verb = "started"
	}
	m, working := st.current()
	return s.change(func(t *txn) error {
		errs := []error{t.loseAgents(), t.setRun(RunRunning, ""),
			t.exec("UPDATE teamwork_runs SET audit_round = ?, location = ? WHERE id = ?;", auditRound, s.work.Location(), s.id)}
		for _, k := range st.tasks {
			// A task that failed is tried again once the user was asked about
			// it. Its worker is told how it ended the last time.
			if k.State == TaskRunning || k.State == TaskFailed && st.verdict(m, k) != "" {
				k.State = TaskPending
				errs = append(errs, t.saveTask(k))
			}
		}
		if working { // what could not run is tried again, unless the user goes on without it
			errs = append(errs, t.exec("DELETE FROM teamwork_evidence WHERE run_id = ? AND milestone_id = ? AND exit_code = ? AND accepted = '';", s.id, m.ID, notRun))
		}
		if working && (m.State == MilestoneBlocked || m.State == MilestoneFailed) {
			m.State, m.Reason = st.resumed(m), ""
			errs = append(errs, t.saveMilestone(m))
		}
		return errors.Join(errs...)
	}, event{Kind: "run_" + verb, line: fmt.Sprintf("Teamwork %s: %s", verb, st.Goal)})
}

// resumed is where a stopped milestone goes on.
func (st *state) resumed(m milestone) MilestoneState {
	switch {
	case len(st.tasksOf(m, 0)) == 0:
		return MilestoneReady
	case m.State == MilestoneBlocked:
		return MilestoneInReview
	case m.Round > 0:
		return MilestoneRepairing
	}
	return MilestoneInProgress
}

// waitingTick is how often it is asked whether everybody waits for the user.
const waitingTick = 5 * time.Second

// watchTime stops the agents when the time of the run is up.
func (s *session) watchTime(ctx context.Context) {
	for {
		left, limits := s.timeLeft()
		if left <= 0 {
			s.stop(&stopError{state: RunBlocked, reason: limits.reached(Usage{}, math.MaxInt64, 0)})
			return
		}
		nap := left
		if s.opts.Waiting != nil {
			nap = min(left, waitingTick)
		}
		select {
		case <-s.opts.Clock.After(nap):
		case <-ctx.Done():
			return
		}
		if s.opts.Waiting != nil && s.opts.Waiting() {
			s.skip(nap)
		}
	}
}

// skip leaves out time in which nobody could work. Between two questions the
// answer may have come, so the count is right to within a waitingTick.
func (s *session) skip(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mark = s.mark.Add(d); s.mark.After(s.opts.Clock.Now()) {
		s.mark = s.opts.Clock.Now() // a part of it is counted already
	}
}

func (s *session) timeLeft() (time.Duration, Limits) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Duration(s.limits.Minutes)*time.Minute - s.worked(s.opts.Clock.Now()), s.limits
}

// worked is how long the run has worked until now. The caller holds mu.
func (s *session) worked(now time.Time) time.Duration {
	if s.mark.IsZero() {
		return s.active
	}
	if !s.still.IsZero() {
		now = s.still
	}
	return s.active + max(0, now.Sub(s.mark))
}

// count notes that more agents are asked something, and that more of them wait for another
// try. While all do nobody works: a provider that is away for a night must not use up the
// time of the run.
func (s *session) count(calls, waiting int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Clock.Now()
	if !s.still.IsZero() {
		s.mark, s.still = s.mark.Add(now.Sub(s.still)), time.Time{}
		if s.mark.After(now) {
			s.mark = now
		}
	}
	s.calls, s.waiting = s.calls+calls, s.waiting+waiting
	if s.calls > 0 && s.calls == s.waiting {
		s.still = now
	}
}

// drive takes one step after the other until the run is completed or a step
// stops it.
func (s *session) drive(ctx context.Context) error {
	for {
		st, err := loadState(s.life, s.db, s.id)
		if err != nil {
			return err
		}
		s.document(st)
		done, err := s.step(ctx, st)
		if done || err != nil {
			return err
		}
	}
}

// step does the next thing, which follows from st alone.
func (s *session) step(ctx context.Context, st *state) (done bool, err error) {
	if st.PlanVersion != st.SpecVersion {
		return false, s.plan(ctx, st)
	}
	for _, m := range st.passed() {
		if m.Handoff == nil {
			return false, s.handOver(ctx, st, m)
		}
	}
	m, ok := st.current()
	if !ok {
		return s.finalAudit(ctx, st)
	}
	switch m.State {
	case MilestonePending:
		return false, s.makeReady(st, m)
	case MilestoneReady:
		return false, s.planTasks(ctx, st, m)
	case MilestoneInProgress, MilestoneRepairing:
		if failed, ok := st.failed(m); ok {
			return false, s.replan(ctx, st, m, failed)
		}
		return false, s.doTasks(ctx, st, m)
	case MilestoneInReview:
		return false, s.review(ctx, st, m)
	}
	return false, fmt.Errorf("milestone %s cannot go on: it is %s", m.ID, m.State)
}

// halted tells why ctx has ended. A failure of an agent or a command that was
// being stopped is a consequence of that and says nothing.
func (s *session) halted(ctx context.Context) error {
	if err := s.life.Err(); err != nil {
		return err
	}
	return context.Cause(ctx)
}

// spend notes what an agent has cost so far, stops the run at its limits and
// returns the total. A total never falls: a crew that was interrupted may
// return less than it had told before.
func (s *session) spend(agent int64, u Usage) Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.spent[agent]
	u = Usage{max(u.InputTokens, was.InputTokens), max(u.CachedTokens, was.CachedTokens), max(u.OutputTokens, was.OutputTokens), max(u.CostUSD, was.CostUSD)}
	s.spent[agent] = u
	_, err := s.db.ExecContext(s.life, "UPDATE teamwork_agents SET input_tokens = ?, cached_tokens = ?, output_tokens = ?, cost_usd = ? WHERE id = ?;",
		u.InputTokens, u.CachedTokens, u.OutputTokens, u.CostUSD, agent)
	// The time counts along with it: kode may end long before the next change.
	now := s.opts.Clock.Now()
	worked := s.worked(now) - s.active
	if err == nil && worked > 0 {
		if _, err = s.db.ExecContext(s.life, "UPDATE teamwork_runs SET active_ms = active_ms + ? WHERE id = ?;", worked.Milliseconds(), s.id); err == nil {
			s.active, s.mark = s.active+worked, now
		}
	}
	if err != nil {
		s.stop(fmt.Errorf("record the usage of a teamwork agent: %w", err))
	} else if stop := s.overLimit(0); stop != nil {
		s.stop(stop)
	}
	return u
}

// overLimit says which limit is reached, for a message more when one is about to
// be sent. The caller holds mu.
func (s *session) overLimit(messages int) *stopError {
	var total Usage
	for _, u := range s.spent {
		total = total.add(u)
	}
	if reached := s.limits.reached(total, s.worked(s.opts.Clock.Now()), messages); reached != "" {
		return &stopError{state: RunBlocked, reason: reached}
	}
	return nil
}

// mayAsk reports whether one more prompt may be sent, and stops the run when
// a limit forbids it.
func (s *session) mayAsk(ctx context.Context) error {
	if ctx.Err() != nil {
		return s.halted(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stop := s.overLimit(s.prompts)
	if stop == nil {
		return nil
	}
	s.stop(stop)
	return stop
}

// call is a conversation with one agent.
type call struct {
	milestone string
	job       Job
	agent     int64 // its row, 0 before the first prompt
	used      Usage
}

// prompt counts one message to the agent and logs why it is sent.
func (s *session) prompt(c *call, kind, why string) error {
	err := s.change(func(t *txn) error {
		if c.agent != 0 {
			return t.exec("UPDATE teamwork_agents SET prompts = prompts + 1 WHERE id = ?;", c.agent)
		}
		res, err := t.tx.ExecContext(t.ctx, "INSERT INTO teamwork_agents (run_id, name, role, prompts, started_at) VALUES (?, ?, ?, 1, ?);",
			t.run, c.job.Name, string(c.job.Role), t.at)
		if err == nil {
			c.agent, err = res.LastInsertId()
		}
		return err
	}, event{Kind: kind, Milestone: c.milestone, Agent: c.job.Name, Detail: why})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prompts++
	return err
}

// send gives the agent its prompt and waits for it to end. When that fails,
// which is mostly a provider that has too much to do, it is tried again after
// growing pauses until it works. An agent that had got anywhere goes on
// from there, since its work is paid for.
func (s *session) send(ctx context.Context, c *call, kind, why string) (Result, error) {
	asked := c.job
	s.count(1, 0)
	defer s.count(-1, 0)
	for failures := 0; ; failures++ {
		if err := s.mayAsk(ctx); err != nil {
			return Result{}, errors.Join(err, s.dismiss(c.agent, "stopped"))
		}
		if err := s.prompt(c, kind, why); err != nil {
			return Result{}, err
		}
		before := c.used
		c.job.Spent = func(u Usage) { s.spend(c.agent, before.add(u)) }
		res, err := s.crew.Run(ctx, c.job)
		c.used = s.spend(c.agent, before.add(res.Usage))
		if logErr := s.noteBlocked(c.milestone, c.job.Name, res.Blocked); logErr != nil {
			return Result{}, logErr
		}
		switch {
		case err != nil && ctx.Err() != nil:
			return Result{}, errors.Join(s.halted(ctx), s.dismiss(c.agent, "stopped"))
		case res.Stopped:
			s.tell("You stopped " + c.job.Name + ": the run pauses as soon as the agents beside it are done")
			return Result{}, errors.Join(&stopError{state: RunPaused, reason: "you stopped " + c.job.Name}, s.dismiss(c.agent, "stopped"))
		case err == nil:
			return res, nil
		case lasts(err):
			stop := &stopError{state: RunBlocked, reason: fmt.Sprintf("the agent %s could not run: %v", c.job.Name, err)}
			return Result{}, errors.Join(stop, s.dismiss(c.agent, "failed"))
		}
		pause := llm.NextTry(retryPauses, failures, err)
		s.tell(fmt.Sprintf("%s could not run (%s); it is tried again in %s · /teamwork pause ends that", c.job.Name, shorten(err.Error(), 300), pause))
		s.count(0, 1)
		select {
		case <-s.opts.Clock.After(pause):
		case <-ctx.Done():
		}
		if s.count(0, -1); ctx.Err() != nil {
			return Result{}, errors.Join(s.halted(ctx), s.dismiss(c.agent, "stopped"))
		}
		switch {
		case llm.Refused(err): // maybe for what its conversation holds, which is left out then
			c.job.FollowUp, c.job.Prompt = asked.FollowUp, asked.Prompt
		case c.used != before:
			c.job.FollowUp, c.job.Prompt = true, goOn
		}
		kind, why = "call_repeated", err.Error()
	}
}

func lasts(err error) bool {
	_, ok := errors.AsType[LastingError](err)
	return ok
}

// ask runs an agent until check finds nothing wrong with its answer. The
// answer goes back to the same agent with the problems, at most twice. The
// caller ends the agent, whose id is returned, in the change that keeps the
// answer, so a crash cannot come between them.
func ask[T any](ctx context.Context, s *session, milestoneID string, job Job, check func(*T) (Problems, error)) (answer T, agent int64, err error) {
	if job.Schema, err = schemaOf[T](); err != nil {
		return answer, 0, err
	}
	job.MaxSteps = maxSteps[job.Role]
	c := &call{milestone: milestoneID, job: job}
	kind, why := "agent_started", ""
	for try := 1; ; try++ {
		res, err := s.send(ctx, c, kind, why)
		if err != nil {
			return answer, c.agent, err
		}
		answer = *new(T)
		problems, err := judgeAnswer(res, s.opts.Scrub, &answer, check)
		if err != nil {
			return answer, c.agent, errors.Join(err, s.dismiss(c.agent, "stopped"))
		}
		if len(problems) == 0 {
			return answer, c.agent, nil
		}
		kind, why = "answer_rejected", problems.Error()
		if try == maxTries {
			stop := &stopError{state: RunBlocked, milestone: milestoneID, as: MilestoneFailed,
				reason: fmt.Sprintf("%s gave no usable answer in %d attempts: %s", job.Name, maxTries, why)}
			return answer, c.agent, errors.Join(stop, s.dismiss(c.agent, "failed"))
		}
		c.job.FollowUp, c.job.Prompt = true, correction(problems)
	}
}

// judgeAnswer decodes an answer and lists what is wrong with it.
func judgeAnswer[T any](res Result, scrub func(string) string, answer *T, check func(*T) (Problems, error)) (Problems, error) {
	if !res.Finished {
		return Problems{"you were stopped before you had finished: do what is left in fewer steps, then give the answer"}, nil
	}
	if err := decodeAnswer(res.Answer, scrub, answer); err != nil {
		return Problems{err.Error()}, nil
	}
	return check(answer)
}

// dismiss ends an agent whose answer is not used. Once the caller of the run
// has gone this fails like every other change, and the agent counts as lost.
func (s *session) dismiss(agent int64, outcome string) error {
	if agent == 0 {
		return nil
	}
	return s.change(func(t *txn) error { return t.endAgent(agent, outcome) }, event{Kind: "agent_" + outcome, Detail: fmt.Sprintf("agent %d", agent)})
}

func (s *session) noteBlocked(milestoneID, agent string, attempts []string) error {
	if len(attempts) == 0 {
		return nil
	}
	events := make([]event, 0, len(attempts))
	for _, a := range attempts {
		events = append(events, event{Kind: eventBlocked, Milestone: milestoneID, Agent: agent, Detail: shorten(a, 300)})
	}
	return s.change(func(*txn) error { return nil }, events...)
}

func decisions(milestoneID, agent string, texts []string) []event {
	var out []event
	for _, text := range texts {
		if strings.TrimSpace(text) != "" {
			out = append(out, event{Kind: eventDecision, Milestone: milestoneID, Agent: agent, Detail: shorten(text, 1000)})
		}
	}
	return out
}

// plan has the project split into milestones. Requirements that passed
// milestones have settled need no new one.
func (s *session) plan(ctx context.Context, st *state) error {
	base := st.Base
	if base == "" {
		var err error
		if base, err = s.work.Snapshot(ctx); err != nil {
			return s.broken(ctx, "take a snapshot of the workspace", err)
		}
	}
	setPlanned := func(t *txn) error {
		return t.exec("UPDATE teamwork_runs SET plan_version = ?, base = ? WHERE id = ?;", st.SpecVersion, base, s.id)
	}
	open := st.open()
	if len(open) == 0 {
		return s.change(setPlanned, event{Kind: "planned", Detail: "every requirement is settled by a milestone that has passed"})
	}
	var passed, used []string
	last := 0
	for _, m := range st.milestones {
		used, last = append(used, m.ID), max(last, m.Position)
		if m.State == MilestonePassed {
			passed = append(passed, m.ID)
		}
	}
	job := Job{Name: fmt.Sprintf("plan.v%d", st.SpecVersion), Role: RoleOrchestrator, Prompt: planPrompt(st, open), Access: st.access()}
	answer, agent, err := ask(ctx, s, "", job, func(a *planAnswer) (Problems, error) {
		return append(a.check(st.spec(), passed, used, open), s.unrunnable(st, a)...), nil
	})
	if err != nil {
		return err
	}
	milestones := answer.sorted(passed)
	return s.change(func(t *txn) error {
		errs := []error{setPlanned(t), t.endAgent(agent, "done")}
		for i, m := range milestones {
			errs = append(errs, t.saveMilestone(milestone{milestonePlan: m, Position: last + i + 1, SpecVersion: st.SpecVersion, State: MilestonePending}))
		}
		return errors.Join(errs...)
	}, append([]event{{Kind: "planned", Agent: job.Name, Detail: fmt.Sprintf("%d milestones", len(milestones)),
		line: fmt.Sprintf("Plan: %d milestones", len(milestones))}}, decisions("", job.Name, answer.Decisions)...)...)
}

// unrunnable lists the commands of a plan that can never run, so that this is not
// found out only when the work is done.
func (s *session) unrunnable(st *state, a *planAnswer) Problems {
	var out Problems
	for _, m := range a.Milestones {
		for _, command := range m.Commands {
			if err := s.work.MayRun(st.spec().check(command)); err != nil {
				out = append(out, fmt.Sprintf("the command %q of milestone %s can never run here: %v. Use one that can, or leave it out", command, m.ID, err))
			}
		}
	}
	return out
}

// broken blocks the run on a workspace that does not work, unless it only
// failed because the run is being stopped, or for what may pass.
func (s *session) broken(ctx context.Context, doing string, err error) error {
	if ctx.Err() != nil {
		return s.halted(ctx)
	}
	if mayPass(err) {
		return fmt.Errorf("could not %s: %w", doing, err)
	}
	return &stopError{state: RunBlocked, reason: fmt.Sprintf("could not %s: %v", doing, err)}
}

// makeReady starts a milestone once every milestone before it has handed over
// completely, since its orchestrator knows nothing else about them.
func (s *session) makeReady(st *state, m milestone) error {
	for _, p := range st.passed() {
		if missing := p.Handoff.missing(); missing != "" {
			return &stopError{state: RunBlocked, reason: fmt.Sprintf("the handoff of milestone %s has no %s", p.ID, missing)}
		}
	}
	m.State = MilestoneReady
	return s.change(func(t *txn) error { return t.saveMilestone(m) },
		event{Kind: "milestone_ready", Milestone: m.ID, line: fmt.Sprintf("Milestone %s: %s", m.ID, shorten(m.Goal, 200))})
}

// planTasks has a new orchestrator, which gets documents only, split the
// milestone into tasks.
func (s *session) planTasks(ctx context.Context, st *state, m milestone) error {
	base, err := s.work.Snapshot(ctx)
	if err != nil {
		return s.broken(ctx, "take a snapshot of the workspace", err)
	}
	job := Job{Name: m.ID + ".orchestrator", Role: RoleOrchestrator, Prompt: tasksPrompt(st, m), Access: st.access()}
	answer, agent, err := ask(ctx, s, m.ID, job, func(a *tasksAnswer) (Problems, error) { return a.check(st.access()), nil })
	if err != nil {
		return err
	}
	m.State, m.Base = MilestoneInProgress, base
	return s.change(func(t *txn) error {
		errs := []error{t.saveMilestone(m), t.endAgent(agent, "done")}
		for i, p := range answer.Tasks {
			errs = append(errs, t.saveTask(task{Milestone: m.ID, ID: p.ID, Position: i, State: TaskPending, taskBody: taskBody{Plan: p}}))
		}
		return errors.Join(errs...)
	}, append([]event{{Kind: "milestone_started", Milestone: m.ID, Agent: job.Name, Detail: fmt.Sprintf("%d tasks", len(answer.Tasks))}},
		decisions(m.ID, job.Name, answer.Decisions)...)...)
}

// ready returns the tasks of the round that can start.
func (st *state) ready(m milestone, running map[string]bool) []task {
	done := map[string]bool{}
	for _, t := range st.tasksOf(m, -1) {
		done[t.ID] = t.State == TaskDone
	}
	return slices.DeleteFunc(st.tasksOf(m, m.Round), func(t task) bool {
		return t.State != TaskPending || running[t.ID] || slices.ContainsFunc(t.Plan.DependsOn, func(dep string) bool { return !done[dep] })
	})
}

// doTasks does the tasks of the round, as many at a time as the specification
// allows, and then sends the milestone to review. When one cannot go on, those
// that run may finish and no other is started, since the tasks may change.
func (s *session) doTasks(ctx context.Context, st *state, m milestone) error {
	type ended struct {
		id  string
		err error
	}
	results := make(chan ended)
	running := map[string]bool{}
	var failed error
	for {
		if _, stuck := st.failed(m); failed == nil && !stuck {
			for _, t := range st.ready(m, running) {
				if len(running) == st.spec().MaxParallel {
					break
				}
				running[t.ID] = true
				now := st // st moves on while the task runs
				go func() {
					defer crash.Recover()
					results <- ended{t.ID, s.runTask(ctx, now, m, t)}
				}()
			}
		}
		if len(running) == 0 {
			break
		}
		end := <-results
		delete(running, end.id)
		if failed == nil {
			failed = end.err
		}
		if failed != nil {
			continue
		}
		now, err := loadState(s.life, s.db, s.id)
		if err != nil {
			failed = err
			s.stop(err)
			continue
		}
		st = now
		s.document(st)
	}
	if _, stuck := st.failed(m); failed != nil || stuck {
		return failed
	}
	if waiting := slices.ContainsFunc(st.tasksOf(m, m.Round), func(t task) bool { return t.State == TaskPending }); waiting {
		return fmt.Errorf("tasks of milestone %s wait for something that is never done", m.ID)
	}
	m.State = MilestoneInReview
	return s.change(func(t *txn) error { return t.saveMilestone(m) }, event{Kind: "tasks_done", Milestone: m.ID, Detail: fmt.Sprintf("round %d", m.Round)})
}

// runTask has one task done, and notes why when its agents could not.
func (s *session) runTask(ctx context.Context, st *state, m milestone, t task) error {
	err := s.doTask(ctx, st, m, t)
	if stop, ok := errors.AsType[*stopError](err); ok && stop.as == MilestoneFailed {
		t.State, t.Reason, t.Refused = TaskFailed, stop.reason, ""
		return s.change(func(x *txn) error { return x.saveTask(t) }, event{Kind: "task_failed", Milestone: m.ID, Agent: t.ID, Detail: stop.reason})
	}
	return err
}

func (s *session) doTask(ctx context.Context, st *state, m milestone, t task) (err error) {
	name := m.ID + "." + t.ID
	t.State = TaskRunning
	if err := s.change(func(x *txn) error { return x.saveTask(t) }, event{Kind: "task_started", Milestone: m.ID, Agent: name, Detail: t.Plan.Title}); err != nil {
		return err
	}
	if t.Plan.Question != "" && t.Explored == nil {
		job := Job{Name: name + ".explorer", Role: RoleExplorer, Prompt: explorerPrompt(st, m, t), Access: st.access()}
		found, agent, err := ask(ctx, s, m.ID, job, func(a *explorerAnswer) (Problems, error) { return a.check(), nil })
		if err != nil {
			return err
		}
		t.Explored = &found
		if err := s.change(func(x *txn) error { return errors.Join(x.saveTask(t), x.endAgent(agent, "done")) },
			event{Kind: "task_explored", Milestone: m.ID, Agent: job.Name}); err != nil {
			return err
		}
	}
	place, err := s.work.Open(ctx, name)
	if err != nil {
		return s.broken(ctx, "open a place for "+name, err)
	}
	defer func() { s.leave(ctx, place, err) }()
	job := Job{Name: name + ".worker", Role: RoleWorker, Prompt: workerPrompt(st, m, t, place.Kept),
		Access: st.access(t.owned()...), Place: place}
	answer, agent, err := ask(ctx, s, m.ID, job, func(a *workerAnswer) (Problems, error) {
		if problems := a.check(); len(problems) > 0 || a.Status != workerDone {
			return problems, nil
		}
		files, refused, err := s.submit(place, job.Access)
		t.Files = files
		return refused, err
	})
	if err != nil {
		return err
	}
	if answer.Status != workerDone {
		return errors.Join(&stopError{state: RunBlocked, milestone: m.ID, as: MilestoneFailed,
			reason: fmt.Sprintf("the worker of task %s cannot go on: %s", t.ID, answer.Summary)}, s.dismiss(agent, "failed"))
	}
	t.State, t.Reason, t.Result = TaskDone, "", &answer
	return s.change(func(x *txn) error { return errors.Join(x.saveTask(t), x.endAgent(agent, "done")) },
		append([]event{{Kind: "task_done", Milestone: m.ID, Agent: job.Name, Detail: shorten(strings.Join(t.Files, ", "), 1000)}},
			decisions(m.ID, job.Name, answer.Decisions)...)...)
}

// leave gives back the place of an agent that ended with err. What a pause, a
// limit or a provider cut off is paid for, so that place stays for the next
// start. One that cannot be given back is lost disk space, not lost work.
func (s *session) leave(ctx context.Context, place Place, err error) {
	if stop, ok := errors.AsType[*stopError](err); err == nil || ok && stop.as == MilestoneFailed {
		_ = s.work.Close(context.WithoutCancel(ctx), place)
	}
}

// submit moves finished work into the combined state. A pause or a limit that
// comes now does not throw the work away, so only the end of the process
// interrupts it.
func (s *session) submit(place Place, access Access) (files []string, refused Problems, err error) {
	s.submitting.Lock()
	defer s.submitting.Unlock()
	files, why, err := s.work.Submit(s.life, place, access)
	switch {
	case err != nil:
		return nil, nil, s.broken(s.life, "take over the work of "+place.Name, err)
	case why != "":
		return nil, Problems{"your changes were not taken over: " + why}, nil
	}
	for _, f := range files {
		if err := access.MayWrite(f); err != nil {
			return nil, nil, &stopError{state: RunBlocked, reason: fmt.Sprintf("the workspace took over a change it had to refuse: %v", err)}
		}
	}
	return files, nil, nil
}
