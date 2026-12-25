package teamwork

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Status is how a run stands, for the user.
type Status struct {
	ID          string
	Goal        string
	State       RunState
	Reason      string
	SpecVersion int // the approved version, 0 for none
	Proposed    int // the newest version
	Milestones  []MilestoneStatus
	Running     []string // names of the agents at work
	Usage       Usage
	Messages    int
	Active      time.Duration
	Limits      Limits
	Location    string // of the files
	Documents   string // directory of the documents
	Updated     time.Time
	// Choices are what the user can do about a run that is paused or blocked.
	Choices []Choice
}

// Choice is something the user can decide, in words.
type Choice string

const (
	ChoiceRaise  Choice = "raise the limits (/teamwork raise usd=<n> tokens=<n> minutes=<n> rounds=<n>)"
	ChoiceAccept Choice = "accept the risk (/teamwork accept <reason>)"
	ChoiceReduce Choice = "change the scope (/teamwork revise <what>)"
	ChoiceResume Choice = "resume it (/teamwork resume)"
	ChoiceCancel Choice = "cancel it (/teamwork cancel)"
)

// choices follow from what a run waits for: each one offered leads somewhere.
func (st *state) choices() []Choice {
	if st.State != RunBlocked && st.State != RunPaused {
		return nil
	}
	usage, prompts := st.usage()
	spent := st.Limits.reached(usage, st.Active, prompts) != ""
	m, working := st.current()
	var faults []fault
	if m.State == MilestoneBlocked || !working {
		faults = st.faults(m.ID, st.AuditRound)
	}
	stuck, outOfRounds := false, false
	if working && len(faults) > 0 && len(st.unrun(m)) == 0 {
		_, why := st.assign(m, faults)
		outOfRounds = m.Round >= st.Limits.RepairRounds
		stuck = outOfRounds || why != ""
	}
	var out []Choice
	if spent || outOfRounds {
		out = append(out, ChoiceRaise)
	}
	if len(faults) > 0 {
		out = append(out, ChoiceAccept)
	}
	if !spent && !stuck {
		out = append(out, ChoiceResume)
	}
	return append(out, ChoiceReduce, ChoiceCancel)
}

// MilestoneStatus is how a milestone stands.
type MilestoneStatus struct {
	ID    string
	Goal  string
	State MilestoneState
	Round int
	Tasks []TaskStatus
}

// TaskStatus is how a task stands.
type TaskStatus struct {
	ID    string
	Title string
	State TaskState
}

// Status reads how a run stands, whoever is driving it.
func (e *Engine) Status(ctx context.Context, id string) (Status, error) {
	db, err := e.opts.DB(ctx)
	if err != nil {
		return Status{}, err
	}
	st, err := loadState(ctx, db, id)
	if err != nil {
		return Status{}, err
	}
	return e.status(st), nil
}

func (e *Engine) status(st *state) Status {
	usage, prompts := st.usage()
	out := Status{ID: st.ID, Goal: st.Goal, State: st.State, Reason: st.Reason, SpecVersion: st.SpecVersion, Proposed: st.proposed,
		Usage: usage, Messages: prompts, Active: st.Active, Limits: st.Limits, Location: st.Location, Documents: e.dir(st.ID), Updated: st.Updated, Choices: st.choices()}
	if s := e.session(st.ID); s != nil { // an agent may work for long before anything is written down
		s.mu.Lock()
		out.Active = max(out.Active, s.worked(e.opts.Clock.Now()))
		s.mu.Unlock()
	}
	for _, m := range st.milestones {
		ms := MilestoneStatus{ID: m.ID, Goal: m.Goal, State: m.State, Round: m.Round}
		for _, t := range st.tasksOf(m, -1) {
			ms.Tasks = append(ms.Tasks, TaskStatus{t.ID, t.Plan.Title, t.State})
		}
		out.Milestones = append(out.Milestones, ms)
	}
	for _, a := range st.agents {
		if a.Outcome == "" {
			out.Running = append(out.Running, a.Name)
		}
	}
	return out
}

// Runs lists the ids of all runs of the project, the latest first.
func (e *Engine) Runs(ctx context.Context) ([]string, error) {
	db, err := e.opts.DB(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("list teamwork runs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return rowsOf(ctx, tx, func(row func(...any) error, id *string) error { return row(id) },
		"SELECT id FROM teamwork_runs ORDER BY created_at DESC, rowid DESC;")
}
