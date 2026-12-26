package teamwork

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// gateOrder is the reviews every milestone has to pass. The auditor is last,
// so that it also sees what the others were refused.
var gateOrder = []Role{RoleCritic, RoleChallenger, RoleAuditor}

// Bounds of lists that grow with a run: the changed files kept as evidence, and
// what a handoff or a prompt repeats of such a list.
const (
	maxListedFiles = 300
	maxShownItems  = 40
)

// fromVerification names kode itself as the one that found a fault.
const fromVerification = "verification"

// review takes the next step of judging a milestone: a piece of evidence that
// is missing, a review that is due, a repair, or passing it.
func (s *session) review(ctx context.Context, st *state, m milestone) error {
	tree, err := s.work.Snapshot(ctx)
	switch {
	case err != nil:
		return s.broken(ctx, "take a snapshot of the workspace", err)
	case m.tree(m.Round) == "":
		m.Trees = append(slices.Clone(m.Trees), tree)
		return s.change(func(t *txn) error { return t.saveMilestone(m) }, event{Kind: "review_started", Milestone: m.ID, Detail: fmt.Sprintf("round %d of %s", m.Round, tree)})
	case m.tree(m.Round) != tree:
		// The database is older than the files, as after a power cut. What it
		// says about this round was seen on others.
		m.Round++
		return s.change(func(t *txn) error { return t.saveMilestone(m) }, event{Kind: "review_outdated", Milestone: m.ID, Detail: "the files are " + tree})
	}
	if done, err := s.gather(ctx, st, m.ID, m.Round, m.Base, st.commandsOf(m)); !done {
		return err
	}
	due, open := st.judge(m)
	switch {
	case due != "":
		return s.runGate(ctx, st, m, due)
	case len(open) > 0:
		return s.repair(st, m, open)
	}
	m.State = MilestonePassed
	return s.change(func(t *txn) error { return t.saveMilestone(m) },
		event{Kind: "milestone_passed", Milestone: m.ID, line: fmt.Sprintf("Milestone %s passed", m.ID)})
}

// gather collects the next missing piece of evidence: the changed files, then
// what each command does. done reports that nothing was missing.
func (s *session) gather(ctx context.Context, st *state, milestoneID string, round int, base string, commands []string) (done bool, err error) {
	if _, ok := st.find(milestoneID, round, ""); !ok {
		diff, err := s.work.Diff(ctx, base)
		if err != nil {
			return false, s.broken(ctx, "read the changes", err)
		}
		e := evidence{Milestone: milestoneID, Round: round, Output: strings.Join(limited(diff.Files, maxListedFiles), "\n")}
		if len(diff.Files) == 0 && len(commands) == 0 {
			e.ExitCode = 1 // nothing was done and nothing can show otherwise
		}
		return false, s.record(e, count(len(diff.Files), "changed file"))
	}
	for _, command := range commands {
		if _, ok := st.find(milestoneID, round, command); ok {
			continue
		}
		if ctx.Err() != nil {
			return false, s.halted(ctx)
		}
		exitCode, output, err := s.work.Run(ctx, st.spec().check(command))
		if ctx.Err() != nil { // a command that was killed because the run stops has shown nothing
			return false, s.halted(ctx)
		}
		if err != nil {
			exitCode, output = notRun, err.Error()
		}
		e := evidence{Milestone: milestoneID, Round: round, Command: command, ExitCode: exitCode, Output: shortenOutput(output)}
		return false, s.record(e, command+": "+e.outcome())
	}
	return true, nil
}

func (s *session) record(e evidence, detail string) error {
	return s.change(func(t *txn) error { return t.addEvidence(e) },
		event{Kind: "evidence_recorded", Milestone: e.Milestone, Detail: fmt.Sprintf("round %d: %s", e.Round, detail)})
}

// judge decides about a milestone whose evidence is complete, and is the only
// way for one to pass: it needs every command to succeed and every review to
// pass, or the user's word where they do not. It returns a review that is due,
// or the faults that are left; neither means that the milestone passes.
//
// What passes a review is a state of the files. After a repair that changed them
// every review is due again; after one that did not, those that had failed, and
// always the auditor. While a command fails no review is worth its cost.
func (st *state) judge(m milestone) (due Role, open []fault) {
	if open = st.unrun(m); len(open) == 0 {
		open = st.failedEvidence(m)
	}
	if len(open) > 0 {
		return "", open
	}
	for _, name := range gateOrder {
		g, ok := st.lastGate(m.ID, name, m.Round)
		if !ok || g.Round < m.Round && (name == RoleAuditor || !g.ok() || m.tree(g.Round) != m.tree(m.Round)) {
			return name, nil
		}
		open = append(open, g.faults()...)
	}
	return "", open
}

func (g gate) faults() []fault {
	if g.ok() {
		return nil
	}
	var out []fault
	for _, f := range g.Answer.blocking() {
		out = append(out, fault{f, string(g.Name)})
	}
	return out
}

// failedEvidence lists what kode saw fail or did not see at all.
func (st *state) failedEvidence(m milestone) []fault {
	var out []fault
	for _, command := range append([]string{""}, st.commandsOf(m)...) {
		e, ok := st.find(m.ID, m.Round, command)
		text := e.failure()
		if !ok {
			text = "There is no evidence for " + command
		}
		if !ok || e.ExitCode != 0 && !st.accepted(m, command) {
			out = append(out, fault{finding{Severity: severityBlocking, Text: text}, fromVerification})
		}
	}
	return out
}

// unrun lists the commands that could not run. No worker can repair that, so the
// user decides about them before anything else that is open.
func (st *state) unrun(m milestone) []fault {
	var out []fault
	for _, e := range st.evidenceOf(m.ID, m.Round) {
		if e.ExitCode == notRun && !st.accepted(m, e.Command) {
			out = append(out, fault{finding{Severity: severityBlocking, Text: e.failure()}, fromVerification})
		}
	}
	return out
}

// accepted reports whether the user goes on although a command does not succeed.
// What was accepted once in a milestone stays so in its later rounds.
func (st *state) accepted(m milestone, command string) bool {
	return slices.ContainsFunc(st.evidence, func(e evidence) bool {
		return e.Milestone == m.ID && e.Command == command && e.Accepted != ""
	})
}

func (e evidence) failure() string {
	switch {
	case e.Command == "":
		return "No file was changed and no command verifies the milestone, so there is no evidence for it."
	case e.ExitCode == notRun:
		return fmt.Sprintf("The command %s %s", e.Command, e.outcome())
	}
	return fmt.Sprintf("The command %s must exit with 0 but exits with %d. Its output:\n%s", e.Command, e.ExitCode, e.Output)
}

// faults are what blocks a milestone, or with the empty id the final audit.
func (st *state) faults(milestoneID string, round int) []fault {
	if milestoneID != "" {
		_, open := st.judge(st.milestone(milestoneID))
		return open
	}
	g, ok := st.lastGate("", RoleSuccessAuditor, round)
	if !ok || g.ok() {
		return nil
	}
	var out []fault
	for _, v := range g.Audit.Requirements {
		if v.Verdict != verdictMet {
			out = append(out, fault{finding{Severity: severityBlocking, Text: "requirement " + v.ID + ": " + v.Reason}, string(RoleSuccessAuditor)})
		}
	}
	return out
}

// runGate has one reviewer judge the milestone. It is a new agent in each round,
// and its prompt holds nothing of what the workers thought. A critic or a challenger
// that passed the milestone before a repair is shown what changed since then,
// which costs little; the auditor compares all claims and sees everything.
func (s *session) runGate(ctx context.Context, st *state, m milestone, name Role) (err error) {
	since := m.Base
	if last, ok := st.lastGate(m.ID, name, m.Round); ok && last.Passed && name != RoleAuditor {
		since = m.tree(last.Round)
	}
	diff, err := s.work.Diff(ctx, since)
	if err != nil {
		return s.broken(ctx, "read the changes", err)
	}
	job := Job{Name: fmt.Sprintf("%s.%s.r%d", m.ID, name, m.Round), Role: name, Access: st.access()}
	if name == RoleChallenger {
		if job.Place, err = s.work.Scratch(ctx, job.Name); err != nil {
			return s.broken(ctx, "open a scratch place", err)
		}
		defer func() { s.leave(ctx, job.Place, err) }()
		job.Access.Owned = []string{job.Place.ScratchDir}
	}
	job.Prompt = gatePrompt(st, m, name, diff, job.Place)
	answer, agent, err := ask(ctx, s, m.ID, job, func(a *gateAnswer) (Problems, error) { return a.check(), nil })
	if err != nil {
		return err
	}
	blocking := len(answer.blocking())
	line := fmt.Sprintf("Milestone %s: the %s passed it", m.ID, name)
	if blocking > 0 {
		line = fmt.Sprintf("Milestone %s: the %s found %s", m.ID, name, count(blocking, "blocking problem"))
	}
	return s.change(func(t *txn) error {
		return errors.Join(t.addGate(gate{Milestone: m.ID, Round: m.Round, Name: name, Passed: blocking == 0, Answer: answer}), t.endAgent(agent, "done"))
	}, event{Kind: "gate_decided", Milestone: m.ID, Agent: job.Name, Detail: fmt.Sprintf("round %d: %d blocking, %d findings", m.Round, blocking, len(answer.Findings)), line: line})
}

// repairRoundUnit is what count calls the rounds a milestone was repaired in.
const repairRoundUnit = "repair round"

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// repair gives the faults back to the workers, or blocks the milestone when
// no repair is left or nobody may repair them.
func (s *session) repair(st *state, m milestone, open []fault) error {
	texts := make([]string, 0, len(open))
	for _, f := range open {
		texts = append(texts, f.From+": "+shorten(f.String(), 200))
	}
	switch {
	case len(st.unrun(m)) > 0:
		return &stopError{state: RunBlocked, milestone: m.ID, as: MilestoneBlocked, reason: fmt.Sprintf(
			"milestone %s could not be verified: %s. /teamwork resume tries again, /teamwork accept <reason> goes on without", m.ID, strings.Join(texts, "; "))}
	case m.Round >= st.Limits.RepairRounds && s.opts.Alone != nil && s.opts.Alone() && onlyChallenged(open):
		return s.leaveOpen(m, open)
	case m.Round >= st.Limits.RepairRounds:
		return &stopError{state: RunBlocked, milestone: m.ID, as: MilestoneBlocked, reason: fmt.Sprintf(
			"milestone %s has %s left after %s: %s", m.ID, count(len(open), "problem"), count(m.Round, repairRoundUnit), strings.Join(texts, "; "))}
	}
	tasks, why := st.assign(m, open)
	if why != "" {
		return &stopError{state: RunBlocked, milestone: m.ID, as: MilestoneBlocked, reason: why}
	}
	m.State, m.Round = MilestoneRepairing, m.Round+1
	names := make([]string, 0, len(tasks))
	for _, t := range tasks {
		names = append(names, t.ID)
	}
	return s.change(func(t *txn) error {
		errs := []error{t.saveMilestone(m)}
		for _, k := range tasks {
			errs = append(errs, t.saveTask(k))
		}
		return errors.Join(errs...)
	}, event{Kind: "repair_started", Milestone: m.ID, Detail: fmt.Sprintf("round %d: %s", m.Round, strings.Join(names, ", ")),
		line: fmt.Sprintf("Milestone %s: repair round %d of %d (%s)", m.ID, m.Round, st.Limits.RepairRounds, count(len(open), "problem"))})
}

// onlyChallenged reports that the commands succeed, and the critic and the
// auditor passed what the challenger still finds faults in.
func onlyChallenged(open []fault) bool {
	return !slices.ContainsFunc(open, func(f fault) bool { return f.From != string(RoleChallenger) })
}

// leftOpen begins the reason of a gate that kode, and not the user, let pass.
const leftOpen = "left open, as nobody was there to decide"

// leftOpen counts the faults that a run went on with while nobody was there.
func (st *state) leftOpen() (n int) {
	for _, g := range st.gates {
		if strings.HasPrefix(g.Accepted, leftOpen) {
			n += len(g.Answer.blocking())
		}
	}
	return n
}

// acceptance says who let a gate pass that had failed, and why.
func acceptance(reason string) string {
	if strings.HasPrefix(reason, leftOpen) {
		return reason
	}
	return "accepted by the user: " + reason
}

// leaveOpen has the milestone go on although the challenger found faults, which
// stay in the report. A run at night would stand still otherwise, for something
// that each round of repairs finds less of.
func (s *session) leaveOpen(m milestone, open []fault) error {
	what := fmt.Sprintf("%s after %s", count(len(open), "problem"), count(m.Round, repairRoundUnit))
	return s.change(func(t *txn) error {
		return t.exec("UPDATE teamwork_gates SET accepted = ? WHERE run_id = ? AND milestone_id = ? AND round = ? AND gate = ?;",
			leftOpen+": "+what, s.id, m.ID, m.Round, RoleChallenger)
	}, event{Kind: "left_open", Milestone: m.ID, Detail: what,
		line: fmt.Sprintf("Milestone %s: goes on with %s left open, as all other reviews and the checks pass. They are in the report", m.ID, count(len(open), "problem"))})
}

// assign makes the repair tasks for a round: each fault goes to the worker who
// owns the file. A file nobody owns is added to the first worker's paths if it
// may be written at all. A fault without a file goes to the owners of the paths
// it mentions; when it mentions none, the first worker looks for the cause and
// may write what the milestone's workers own together, before the others start.
func (st *state) assign(m milestone, open []fault) (repairs []task, why string) {
	tasks := slices.DeleteFunc(st.tasksOf(m, 0), func(t task) bool { return t.State == TaskCancelled })
	owned := make([][]string, len(tasks))
	for i, t := range tasks {
		owned[i] = t.Plan.Owned
		for _, r := range st.tasksOf(m, -1) {
			if r.Repairs == t.ID {
				owned[i] = appendNew(slices.Clone(owned[i]), r.Granted...)
			}
		}
	}
	faults, granted := make([][]fault, len(tasks)), make([][]string, len(tasks))
	everything := false
	for _, f := range open {
		owners := ownersOf(f, owned)
		if len(owners) == 0 {
			owners = []int{0}
			if f.File == "" {
				everything = true
			} else if err := st.access(f.File).MayWrite(f.File); err != nil {
				return nil, fmt.Sprintf("milestone %s has a problem that no worker may repair: %v (%s)", m.ID, err, shorten(f.String(), 300))
			} else {
				granted[0] = appendNew(granted[0], f.File)
			}
		}
		for _, i := range owners {
			faults[i] = append(faults[i], f)
		}
	}
	for i, t := range tasks {
		if len(faults[i]) == 0 {
			continue
		}
		plan := taskPlan{ID: fmt.Sprintf("%s.r%d", t.ID, m.Round+1), Title: "Repair: " + t.Plan.Title, Instructions: t.Plan.Instructions, Owned: owned[i]}
		if i == 0 && everything {
			plan.Owned = appendNew(nil, slices.Concat(owned...)...)
		}
		for _, earlier := range repairs {
			if _, _, both := sharedPath(earlier.Plan.Owned, plan.Owned); both {
				plan.DependsOn = append(plan.DependsOn, earlier.ID)
			}
		}
		repairs = append(repairs, task{Milestone: m.ID, ID: plan.ID, Position: i, Round: m.Round + 1, State: TaskPending,
			taskBody: taskBody{Plan: plan, Repairs: t.ID, Faults: faults[i], Granted: granted[i]}})
	}
	return repairs, ""
}

// ownersOf finds the tasks a fault belongs to. Of several that own the file,
// which then did not run at the same time, the last one had it last.
func ownersOf(f fault, owned [][]string) []int {
	owner := func(file string) (int, bool) {
		for i, patterns := range slices.Backward(owned) {
			if slices.ContainsFunc(patterns, func(p string) bool { return textutil.CoversPath(p, file) }) {
				return i, true
			}
		}
		return 0, false
	}
	files := []string{f.File}
	if f.File == "" {
		files = namedPath.FindAllString(f.Text, -1)
	}
	var out []int
	for _, file := range files {
		if i, ok := owner(tidyFile(file)); ok && !slices.Contains(out, i) {
			out = append(out, i)
		}
	}
	return out
}
