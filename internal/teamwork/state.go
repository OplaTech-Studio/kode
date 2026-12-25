package teamwork

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// RunState is where a run stands.
type RunState string

const (
	RunDraft     RunState = "draft" // no version of the specification is approved
	RunReady     RunState = "ready" // approved, never started
	RunRunning   RunState = "running"
	RunPaused    RunState = "paused"
	RunBlocked   RunState = "blocked" // it needs a decision of the user
	RunCompleted RunState = "completed"
	RunCancelled RunState = "cancelled"
)

func (s RunState) ended() bool { return s == RunCompleted || s == RunCancelled }

// MilestoneState is where a milestone stands.
type MilestoneState string

const (
	MilestonePending    MilestoneState = "pending"
	MilestoneReady      MilestoneState = "ready"
	MilestoneInProgress MilestoneState = "in_progress"
	MilestoneInReview   MilestoneState = "in_review"
	MilestoneRepairing  MilestoneState = "repairing"
	MilestoneBlocked    MilestoneState = "blocked" // faults are left that no repair may still fix
	MilestonePassed     MilestoneState = "passed"
	MilestoneFailed     MilestoneState = "failed" // an agent could not do its part
	MilestoneCancelled  MilestoneState = "cancelled"
)

// TaskState is where a task stands.
type TaskState string

const (
	TaskPending   TaskState = "pending"
	TaskRunning   TaskState = "running"
	TaskDone      TaskState = "done"
	TaskFailed    TaskState = "failed"
	TaskCancelled TaskState = "cancelled"
)

// Limits end a run that uses too much. They start as the budget of the
// specification and only the user changes them.
type Limits struct {
	USD     float64
	Tokens  int64 // input and output together
	Minutes int
	// Messages counts the prompts sent to agents.
	Messages     int
	RepairRounds int // of each milestone
}

func (s *Spec) limits() Limits {
	return Limits{s.Budget.USD, s.Budget.Tokens, s.Budget.Minutes, defaultMessages, s.MaxRepairRounds}
}

// Bounds that keep limits countable, and a run readable. They are wider than
// anything somebody would mean.
const (
	minUSD, maxUSD       = 0.01, 100_000
	minTokens, maxTokens = 1000, 1_000_000_000_000
	maxMinutes           = 60 * 24 * 60
	maxMessages          = 100_000
	maxRaisedRounds      = 100
)

func (l Limits) problems(in string) Problems {
	var out Problems
	if !(l.USD >= minUSD && l.USD <= maxUSD) { // so that NaN fails too
		out = append(out, fmt.Sprintf("%susd must be %v to %v", in, minUSD, maxUSD))
	}
	for _, c := range []struct {
		name             string
		value, low, high int64
	}{
		{"tokens", l.Tokens, minTokens, maxTokens},
		{"minutes", int64(l.Minutes), 1, maxMinutes},
		{"messages", int64(l.Messages), 1, maxMessages},
		{"rounds", int64(l.RepairRounds), 0, maxRaisedRounds},
	} {
		if c.value < c.low || c.value > c.high {
			out = append(out, fmt.Sprintf("%s%s must be %d to %d", in, c.name, c.low, c.high))
		}
	}
	return out
}

// reached names the first limit that is used up, or returns "".
func (l Limits) reached(u Usage, active time.Duration, messages int) string {
	switch {
	case u.CostUSD >= l.USD:
		return fmt.Sprintf("the cost limit of the run is reached (%.2f USD)", l.USD)
	case u.counted() >= l.Tokens:
		return fmt.Sprintf("the token limit of the run is reached (%d tokens, input and output, cached ones counted as a tenth)", l.Tokens)
	case active >= time.Duration(l.Minutes)*time.Minute:
		return fmt.Sprintf("the time limit of the run is reached (%d minutes)", l.Minutes)
	case messages >= l.Messages:
		return fmt.Sprintf("the message limit of the run is reached (%d messages)", l.Messages)
	}
	return ""
}

// The kinds of event that are read back; the others are only for people.
const (
	eventDecision = "decision"
	eventBlocked  = "attempt_blocked"
)

// event is one row of the append-only log.
type event struct {
	Kind      string
	Milestone string
	Agent     string
	Detail    string
	// line is what the user is told, or empty.
	line string
}

type milestone struct {
	milestonePlan
	// Trees are the snapshots that were reviewed, by round.
	Trees       []string
	Position    int
	SpecVersion int
	State       MilestoneState
	// Round counts the repairs: 0 is the first attempt.
	Round   int
	Base    string // snapshot before the first task
	Reason  string
	Handoff *handoff
}

// tree is the snapshot that a round reviewed, or "" before that.
func (m milestone) tree(round int) string {
	if round >= len(m.Trees) {
		return ""
	}
	return m.Trees[round]
}

type task struct {
	Milestone string
	ID        string
	Position  int
	Round     int
	State     TaskState
	Reason    string
	taskBody
}

// taskBody is what is known about a task besides its state.
type taskBody struct {
	Plan taskPlan `json:"plan"`
	// Repairs is the task whose worker is given these Faults, for a repair.
	Repairs string  `json:"repairs,omitempty"`
	Faults  []fault `json:"faults,omitempty"`
	// Granted are paths added to those the task owned at first.
	Granted []string `json:"granted,omitempty"`
	// Refused is why its orchestrator did not change the task when it could not
	// go on, and ReplacedBy names the tasks in its place when it did.
	Refused    string   `json:"refused,omitempty"`
	ReplacedBy []string `json:"replaced_by,omitempty"`

	Explored *explorerAnswer `json:"explored,omitempty"`
	Result   *workerAnswer   `json:"result,omitempty"`
	Files    []string        `json:"files,omitempty"`
}

// owned is all that the task may write.
func (t task) owned() []string { return appendNew(slices.Clone(t.Plan.Owned), t.Granted...) }

// fault is a finding and who found it.
type fault struct {
	finding
	From string `json:"from"`
}

// notRun is the exit code in the evidence of a command that could not run at all:
// the policy or the user refused it, or the workspace did not work. The output
// says why. No process ends with it.
const notRun = math.MinInt32

// evidence is what kode itself saw on the combined state.
type evidence struct {
	Milestone string
	Round     int
	Command   string // empty for the list of changed files
	ExitCode  int
	Output    string
	Accepted  string // why the user accepts that it failed
	At        time.Time
}

// outcome is how the command ended, in a few words.
func (e evidence) outcome() string {
	if e.ExitCode == notRun {
		return "could not run: " + shorten(e.Output, 200)
	}
	return fmt.Sprintf("exit code %d", e.ExitCode)
}

// gate is the decision of one review.
type gate struct {
	Milestone string
	Round     int
	Name      Role
	Passed    bool
	Answer    gateAnswer    // of a milestone's review
	Audit     successAnswer // of the final audit
	Accepted  string        // why the user accepts what is open
	At        time.Time
}

func (g gate) ok() bool { return g.Passed || g.Accepted != "" }

type agentRow struct {
	ID      int64
	Name    string
	Role    Role
	Prompts int
	Usage   Usage
	Outcome string // empty while it runs
}

// state is everything known about a run. It is read anew before each step, so
// what happens next never depends on anything a crash could lose.
type state struct {
	ID          string
	Goal        string
	State       RunState
	Reason      string
	SpecVersion int // the approved version the run works from, 0 for none
	PlanVersion int // the version the milestones were planned for
	Base        string
	Location    string
	AuditRound  int
	Limits      Limits
	Active      time.Duration
	Revision    int64
	Created     time.Time
	Updated     time.Time

	specs      map[int]Spec // the approved ones
	proposed   int          // newest version, approved or not
	milestones []milestone  // in the order they are done
	tasks      []task
	evidence   []evidence
	gates      []gate
	agents     []agentRow
	notes      []event // decisions and blocked attempts
}

func (st *state) spec() *Spec {
	spec := st.specs[st.SpecVersion]
	return &spec
}

// access is what an agent that writes owned may touch.
func (st *state) access(owned ...string) Access {
	spec := st.spec()
	a := Access{Owned: owned, Forbidden: spec.ForbiddenPaths, Network: spec.AllowNetwork}
	if !spec.AllowDependencies {
		a.Frozen = dependencyFiles
	}
	return a
}

// current is the milestone to work on, or false when none is left.
func (st *state) current() (milestone, bool) {
	i := slices.IndexFunc(st.milestones, func(m milestone) bool {
		return m.State != MilestonePassed && m.State != MilestoneCancelled
	})
	if i < 0 {
		return milestone{}, false
	}
	return st.milestones[i], true
}

// milestone finds a milestone by its id; the zero value has none.
func (st *state) milestone(id string) milestone {
	i := slices.IndexFunc(st.milestones, func(m milestone) bool { return m.ID == id })
	if i < 0 {
		return milestone{}
	}
	return st.milestones[i]
}

func (st *state) passed() []milestone {
	return slices.DeleteFunc(slices.Clone(st.milestones), func(m milestone) bool { return m.State != MilestonePassed })
}

// completes lists the requirements that are settled when m is done: those no
// later milestone works on.
func (st *state) completes(m milestone) []string {
	var out []string
	for _, id := range m.Requirements {
		later := slices.ContainsFunc(st.milestones, func(o milestone) bool {
			return o.SpecVersion == m.SpecVersion && o.Position > m.Position && slices.Contains(o.Requirements, id)
		})
		if !later {
			out = appendNew(out, id)
		}
	}
	return out
}

// open lists the requirements that no passed milestone has settled as they are
// written now.
func (st *state) open() []string {
	settled := map[string]bool{}
	for _, m := range st.passed() {
		old := st.specs[m.SpecVersion]
		for _, id := range st.completes(m) {
			was, _ := old.requirement(id)
			is, _ := st.spec().requirement(id)
			settled[id] = settled[id] || was == is
		}
	}
	var out []string
	for _, r := range st.spec().Requirements {
		if !settled[r.ID] {
			out = append(out, r.ID)
		}
	}
	return out
}

// commandsOf are what verifies m: its own commands and those the specification
// has for the requirements it completes, which no plan can leave out.
func (st *state) commandsOf(m milestone) []string {
	return slices.DeleteFunc(appendNew(st.spec().commands(st.completes(m)), m.Commands...), st.waived)
}

// waived reports whether the user goes on without a command of the plan that
// could not run. Nobody is asked about it again then. One of the specification
// needs no question, so it is tried whenever it is due.
func (st *state) waived(command string) bool {
	return !st.spec().check(command).Approved && slices.ContainsFunc(st.evidence, func(e evidence) bool {
		return e.Command == command && e.ExitCode == notRun && e.Accepted != ""
	})
}

// tasksOf returns the tasks of one round of m; -1 is every round.
func (st *state) tasksOf(m milestone, round int) []task {
	var out []task
	for _, t := range st.tasks {
		if t.Milestone == m.ID && (round < 0 || t.Round == round) {
			out = append(out, t)
		}
	}
	return out
}

func (st *state) find(milestoneID string, round int, command string) (evidence, bool) {
	i := slices.IndexFunc(st.evidence, func(e evidence) bool {
		return e.Milestone == milestoneID && e.Round == round && e.Command == command
	})
	if i < 0 {
		return evidence{}, false
	}
	return st.evidence[i], true
}

// evidenceOf returns the evidence of one round of a milestone.
func (st *state) evidenceOf(milestoneID string, round int) []evidence {
	return slices.DeleteFunc(slices.Clone(st.evidence), func(e evidence) bool {
		return e.Milestone != milestoneID || e.Round != round
	})
}

// files are what had changed when the round was reviewed.
func (st *state) files(milestoneID string, round int) []string {
	e, _ := st.find(milestoneID, round, "")
	return slices.DeleteFunc(strings.Split(e.Output, "\n"), func(name string) bool { return name == "" })
}

// lastGate is the latest decision of a review up to round.
func (st *state) lastGate(milestoneID string, name Role, round int) (gate, bool) {
	for _, g := range slices.Backward(st.gates) {
		if g.Milestone == milestoneID && g.Name == name && g.Round <= round {
			return g, true
		}
	}
	return gate{}, false
}

// notesOf returns the details of the noted events of one kind, of one
// milestone or, for "*", of the whole run.
func (st *state) notesOf(kind, milestoneID string) []string {
	var out []string
	for _, n := range st.notes {
		if n.Kind == kind && (milestoneID == "*" || n.Milestone == milestoneID) {
			out = append(out, n.Agent+": "+n.Detail)
		}
	}
	return out
}

func (st *state) usage() (total Usage, prompts int) {
	for _, a := range st.agents {
		total, prompts = total.add(a.Usage), prompts+a.Prompts
	}
	return total, prompts
}
