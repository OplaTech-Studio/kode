package teamwork

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Stages are what each milestone goes through, in this order.
var Stages = []string{"explore", "work", "checks", string(RoleCritic), string(RoleChallenger), string(RoleAuditor)}

// StageState is how far a milestone is in a stage.
type StageState uint8

const (
	StageNone StageState = iota // it does not need the stage
	StageDue
	StageRunning
	StagePassed
	StageFailed
)

// Progress is how far a milestone is in one stage: Done of All, or for one that
// failed the number of faults in Done.
type Progress struct {
	State     StageState
	Done, All int
}

// AgentStatus is an agent of a run.
type AgentStatus struct {
	Name    string
	Role    Role
	Working bool
	Outcome string
	Usage   Usage
}

// LogEntry is something that happened in a run.
type LogEntry struct {
	Key   string // the same whenever the log is read
	At    time.Time
	Agent string // "" for kode itself, "user" for the user
	What  string // in a few words
	Brief string // the text in a few words, or "" for its first sentence
	Text  string
	Good  bool
	Bad   bool
}

// Overview is a run with all that there is to show of it.
type Overview struct {
	Status
	Progress map[string][]Progress // by milestone, one for each of Stages
	Workers  map[string]string     // the agent at work on a task, by milestone and task: "M1.T1"
	Notes    map[string]string     // what is known of a task or a milestone, in lines
	Agents   []AgentStatus
	Log      []LogEntry // the oldest first
}

// Overview reads all of a run, whoever is driving it.
func (e *Engine) Overview(ctx context.Context, id string) (Overview, error) {
	db, err := e.opts.DB(ctx)
	if err != nil {
		return Overview{}, err
	}
	st, err := loadState(ctx, db, id)
	if err != nil {
		return Overview{}, err
	}
	out := Overview{Status: e.status(st), Progress: map[string][]Progress{}, Workers: map[string]string{}, Notes: map[string]string{}}
	for _, a := range st.agents {
		out.Agents = append(out.Agents, AgentStatus{Name: a.Name, Role: a.Role, Working: a.Outcome == "", Outcome: a.Outcome, Usage: a.Usage})
	}
	for _, m := range st.milestones {
		out.Progress[m.ID] = st.stages(m)
		out.Notes[m.ID] = st.aboutMilestone(m)
		for _, t := range st.tasksOf(m, -1) {
			key := m.ID + "." + t.ID
			out.Notes[key] = t.about()
			if name := key + "." + string(RoleWorker); st.atWork(name) {
				out.Workers[key] = name
			}
		}
	}
	out.Log, err = st.log(ctx, db)
	return out, err
}

func (st *state) atWork(name string) bool {
	return slices.ContainsFunc(st.agents, func(a agentRow) bool { return a.Outcome == "" && a.Name == name })
}

// stages is how far m is in each of Stages.
func (st *state) stages(m milestone) []Progress {
	tasks := slices.DeleteFunc(st.tasksOf(m, -1), func(t task) bool { return t.State == TaskCancelled })
	explore, work := Progress{}, Progress{All: len(tasks), State: StageDue}
	failed := false
	for _, t := range tasks {
		if t.Plan.Question != "" {
			explore.All++
			if t.Explored != nil {
				explore.Done++
			}
		}
		if t.State == TaskDone {
			work.Done++
		}
		failed = failed || t.State == TaskFailed
	}
	if explore.All > 0 {
		explore.State = ongoing(explore, m.State != MilestonePending && m.State != MilestoneReady)
	}
	if work.All > 0 {
		work.State = ongoing(work, true)
	}
	if failed {
		work.State = StageFailed
	}
	out := []Progress{explore, work, st.checks(m, work)}
	for _, role := range gateOrder {
		p := Progress{State: StageDue}
		// A repair makes a review that passed due again, as judge has it. One that
		// failed is why there is a repair, and shows until it is done anew.
		if g, ok := st.lastGate(m.ID, role, m.Round); ok && !g.ok() {
			p.State, p.Done = StageFailed, len(g.Answer.blocking())
		} else if ok && (g.Round == m.Round || role != RoleAuditor && m.tree(g.Round) == m.tree(m.Round)) {
			p.State = StagePassed
		}
		if st.atWork(fmt.Sprintf("%s.%s.r%d", m.ID, role, m.Round)) {
			p.State = StageRunning
		}
		out = append(out, p)
	}
	return out
}

func ongoing(p Progress, begun bool) StageState {
	switch {
	case p.Done == p.All:
		return StagePassed
	case begun:
		return StageRunning
	}
	return StageDue
}

// checks is how far the commands of the round are, after its work.
func (st *state) checks(m milestone, work Progress) Progress {
	commands := st.commandsOf(m)
	p := Progress{State: StageDue, All: len(commands)}
	if len(commands) == 0 {
		return Progress{}
	}
	faults := 0
	for _, command := range commands {
		if e, ok := st.find(m.ID, m.Round, command); ok {
			if p.Done++; e.ExitCode != 0 && !st.accepted(m, command) {
				faults++
			}
		}
	}
	switch {
	case faults > 0:
		return Progress{State: StageFailed, Done: faults, All: p.All}
	case p.Done > 0 || work.State == StagePassed && m.State == MilestoneInReview:
		p.State = ongoing(p, true)
	}
	return p
}

func (st *state) aboutMilestone(m milestone) string {
	lines := []string{strings.ReplaceAll(string(m.State), "_", " ")}
	if m.Round > 0 {
		done := m.Round
		if m.State == MilestoneRepairing {
			done--
			lines[0] += fmt.Sprintf(", round %d", m.Round)
		}
		if done > 0 {
			lines[0] += fmt.Sprintf(", after %s", count(done, "repair"))
		}
	}
	if m.Reason != "" {
		lines = append(lines, m.Reason)
	}
	for _, id := range m.Requirements {
		if r, ok := st.spec().requirement(id); ok {
			lines = append(lines, id+": "+r.Text)
		}
	}
	for _, command := range st.commandsOf(m) {
		lines = append(lines, "check: "+command)
	}
	return strings.Join(lines, "\n")
}

func (t task) about() string {
	lines := []string{strings.TrimSpace(t.Plan.Instructions), "may write: " + strings.Join(t.owned(), ", ")}
	if t.Plan.Question != "" {
		lines = append(lines, "to find out: "+t.Plan.Question)
	}
	if t.Explored != nil {
		lines = append(lines, "found: "+t.Explored.Answer)
	}
	for _, f := range t.Faults {
		lines = append(lines, "to repair, from the "+f.From+": "+f.String())
	}
	if t.Result != nil {
		lines = append(lines, "result: "+t.Result.Summary)
	}
	if len(t.Files) > 0 {
		lines = append(lines, "changed: "+strings.Join(t.Files, ", "))
	}
	if t.Reason != "" {
		lines = append(lines, t.Reason)
	}
	return strings.Join(lines, "\n")
}

// maxLogEvents is how many of the latest events the log is made from.
const maxLogEvents = 400

// log tells what happened, from the events, the commands and the reviews. The
// last two say more than the events about them.
func (st *state) log(ctx context.Context, db *sql.DB) ([]LogEntry, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read the log of the teamwork run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	out, err := rowsOf(ctx, tx, func(row func(...any) error, l *LogEntry) error {
		var id, at int64
		var e event
		if err := row(&id, &at, &e.Kind, &e.Milestone, &e.Agent, &e.Detail); err != nil {
			return err
		}
		*l = e.told()
		l.Key, l.At = fmt.Sprintf("e%d", id), time.UnixMilli(at)
		return nil
	}, `SELECT id, at, kind, milestone_id, agent, detail FROM
		(SELECT * FROM teamwork_events WHERE run_id = ? ORDER BY id DESC LIMIT ?) ORDER BY id;`, st.ID, maxLogEvents)
	if err != nil {
		return nil, fmt.Errorf("read the log of the teamwork run: %w", err)
	}
	out = slices.DeleteFunc(out, func(l LogEntry) bool { return l.What == "" })
	for i, l := range out {
		if j := slices.IndexFunc(st.tasks, func(t task) bool { return t.Milestone+"."+t.ID+"."+string(RoleExplorer) == l.Agent }); j >= 0 && l.Text == "" && st.tasks[j].Explored != nil {
			out[i].Text = st.tasks[j].Explored.Answer
		}
	}
	for i, e := range st.evidence {
		if e.Command != "" {
			ok := e.ExitCode == 0
			out = append(out, LogEntry{Key: fmt.Sprintf("c%d", i), At: e.At, What: e.Milestone + " check", Good: ok, Bad: !ok, Brief: st.briefly(e), Text: strings.TrimSpace(e.Command + " · " + e.outcome() + "\n" + e.Output)})
		}
	}
	for i, g := range st.gates {
		out = append(out, LogEntry{Key: fmt.Sprintf("g%d", i), At: g.At, Agent: g.agent(), What: g.what(), Brief: g.briefly(), Text: g.told(), Good: g.Passed, Bad: !g.Passed})
	}
	slices.SortStableFunc(out, func(a, b LogEntry) int { return a.At.Compare(b.At) })
	return out, nil
}

// told is an event in words, or without What for one that says nothing new.
func (e event) told() LogEntry {
	l := LogEntry{Agent: e.Agent, Text: e.Detail}
	switch e.Kind {
	case "spec_approved":
		l.What = "approved the specification"
	case "limits_raised":
		l.What = "raised the limits"
	case "risk_accepted":
		l.What = "accepted the risk"
	case "planned":
		l.What = "planned"
	case "milestone_started":
		l.What = "split " + e.Milestone
	case "task_started":
		l.What = "began"
	case "task_explored":
		l.What = "found out"
	case "task_done":
		l.What, l.Text, l.Good = "finished", cmp.Or(e.Detail, "no file changed"), true
		if n := strings.Count(e.Detail, ", ") + 1; n > 2 {
			l.Brief = fmt.Sprintf("%d files", n)
		}
	case "task_failed":
		l.What, l.Bad = "could not go on", true
	case "task_replaced":
		l.What = "changed the plan"
	case eventBlocked:
		l.What, l.Bad = "was refused", true
	case "repair_started":
		l.What = e.Milestone + " goes back for repair"
	case "milestone_passed":
		l.What, l.Good = e.Milestone+" passed", true
	case "run_paused", "run_blocked":
		l.What, l.Bad = strings.TrimPrefix(e.Kind, "run_"), e.Kind == "run_blocked"
	case "run_completed", "run_cancelled", "run_resumed", "run_started":
		l.What, l.Good = strings.TrimPrefix(e.Kind, "run_"), e.Kind == "run_completed"
	}
	return l
}

// agent is the name of the reviewer.
func (g gate) agent() string {
	if g.Milestone == "" {
		return fmt.Sprintf("%s.r%d", g.Name, g.Round)
	}
	return fmt.Sprintf("%s.%s.r%d", g.Milestone, g.Name, g.Round)
}

func (g gate) what() string {
	about := cmp.Or(g.Milestone, "the project")
	if g.Passed {
		return "passed " + about
	}
	return "stopped " + about
}

// briefly names what a command proves: the requirements when it is theirs.
func (st *state) briefly(e evidence) string {
	var ids []string
	about := ""
	for _, r := range st.spec().Requirements {
		if r.Command == e.Command {
			ids, about = append(ids, r.ID), " "+shorten(r.Text, 48)
		}
	}
	if len(ids) > 1 {
		about = ""
	}
	out := cmp.Or(strings.Join(ids, ", ")+about, shorten(e.Command, 48))
	if e.ExitCode != 0 {
		out += " · " + e.outcome()
	}
	return out
}

// briefly counts what a review found.
func (g gate) briefly() string {
	var out []string
	if n := len(g.Answer.blocking()); n > 0 {
		out = append(out, fmt.Sprintf("%d blocking", n))
	}
	if n := len(g.Answer.Findings) - len(g.Answer.blocking()); n > 0 {
		out = append(out, fmt.Sprintf("%d minor", n))
	}
	if all := g.Audit.Requirements; len(all) > 0 {
		met := 0
		for _, r := range all {
			if r.Verdict == verdictMet {
				met++
			}
		}
		out = append(out, fmt.Sprintf("%d of %d requirements met", met, len(all)))
	}
	return cmp.Or(strings.Join(out, ", "), "nothing found")
}

func (g gate) told() string {
	var lines []string
	for _, f := range g.Answer.Findings {
		lines = append(lines, f.Severity+" · "+f.String())
	}
	for _, r := range g.Audit.Requirements {
		lines = append(lines, r.ID+" "+strings.ReplaceAll(r.Verdict, "_", " ")+": "+r.Reason)
	}
	for _, open := range g.Audit.Open {
		lines = append(lines, "open: "+open)
	}
	if g.Accepted != "" {
		lines = append(lines, "accepted by the user: "+g.Accepted)
	}
	if len(lines) == 0 {
		lines = append(lines, "looked at: "+strings.Join(g.Answer.Checked, "; "))
	}
	return strings.Join(lines, "\n")
}
