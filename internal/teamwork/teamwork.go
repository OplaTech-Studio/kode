// Package teamwork runs a long project from an approved specification to a
// report: it plans milestones, lets workers do the tasks of each, checks the
// result with commands it runs itself and with reviewers that saw none of the
// work, has the faults repaired, and hands over to the next milestone.
//
// What happens next is decided by code from what state.db holds, never by a
// model, so a run that was killed anywhere goes on where it was. The package
// knows nothing about models or git: a Crew runs its agents and a Workspace
// keeps the files.
package teamwork

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// Role is what an agent of a run is there for.
type Role string

const (
	RoleOrchestrator   Role = "orchestrator"
	RoleExplorer       Role = "explorer"
	RoleWorker         Role = "worker"
	RoleCritic         Role = "critic"
	RoleChallenger     Role = "challenger"
	RoleAuditor        Role = "auditor"
	RoleSuccessAuditor Role = "success_auditor"
)

// maxSteps bounds the model calls an agent of each role may take for one prompt.
// It is there for one that goes nowhere: what an agent has found out is lost when
// it is cut off, and the money has a limit of its own. A worker has as many as a
// turn of the session, since what it has made is thrown away with an unfinished
// task. The challenger uses the program like a person, a step for each click, and
// with 300 of them it tried amounts of 18 digits.
var maxSteps = map[Role]int{
	RoleOrchestrator:   60,
	RoleExplorer:       60,
	RoleWorker:         1000,
	RoleCritic:         80,
	RoleChallenger:     150,
	RoleAuditor:        80,
	RoleSuccessAuditor: 80,
}

// Job is one prompt for one agent.
type Job struct {
	// Name is stable and unique within the run: a task that is started again
	// after a crash has the name it had before.
	Name string
	Role Role
	// Prompt holds everything the agent needs to know.
	Prompt string
	// FollowUp sends Prompt to the agent called Name, which ended an earlier
	// Job of this process, as the next message of its conversation. That Job may
	// have ended with an error after some model calls, whose conversation counts
	// too. Without FollowUp the conversation starts empty, unless the last Job of
	// that name was cut off before its agent had finished, in this process or an
	// earlier one: the agent goes on with what it knows, and Prompt says what is
	// asked now.
	FollowUp bool
	Access   Access
	// Place is where the agent works. The zero value is the combined state,
	// which nobody may write to.
	Place Place
	// Schema is the JSON Schema of the answer.
	Schema   json.RawMessage
	MaxSteps int
	// Spent, called after each model call with the total of this Job so far,
	// lets the run stop an agent that uses up the budget. A crew that never
	// calls it is counted when the Job ends.
	Spent func(Usage)
}

// Result is how a Job ended.
type Result struct {
	Answer string
	// Usage is the total of this Job, also when Run returned an error.
	Usage Usage
	// Finished is false when the agent was stopped before it gave its answer,
	// for example by MaxSteps.
	Finished bool
	// Stopped says that the user stopped this agent, whatever Run returned with
	// it. The run then pauses.
	Stopped bool
	// Blocked lists the paths and commands the tool layer refused.
	Blocked []string
}

// Usage is what model calls cost. InputTokens includes CachedTokens.
type Usage struct {
	InputTokens  int64
	CachedTokens int64
	OutputTokens int64
	CostUSD      float64
}

// Counted is the usage as a limit counts it: every step sends the conversation
// again, and what the provider has in its cache costs a tenth or less.
func (u Usage) Counted() int64 { return u.InputTokens - u.CachedTokens*9/10 + u.OutputTokens }

func (u Usage) add(v Usage) Usage {
	return Usage{u.InputTokens + v.InputTokens, u.CachedTokens + v.CachedTokens, u.OutputTokens + v.OutputTokens, u.CostUSD + v.CostUSD}
}

// LastingError is an error of a Crew that trying again would not mend, such as a spend
// cap. It blocks the run at once. Any other is taken for one that passes, a refused key
// too: nobody may be there, and a provider that refused it may take it again.
type LastingError struct{ Err error }

func (e LastingError) Error() string { return e.Err.Error() }

func (e LastingError) Unwrap() error { return e.Err }

// Crew runs agents. Run is called from several goroutines at once and returns
// when the agent has ended; it must stop the agent when ctx is cancelled.
// The tool layer holds the agent to job.Access; the prompt only explains it.
type Crew interface {
	Run(ctx context.Context, job Job) (Result, error)
}

// Place is a directory tree given to one agent.
type Place struct {
	Name string
	// ScratchDir is set for a scratch place: the directory, relative to the
	// root of the tree, which is all the agent may write to.
	ScratchDir string
	// Kept says in words what a worker that was stopped had changed here. It is
	// empty in a place that holds nothing but the combined state.
	Kept string
}

// Diff is what changed in the combined state.
type Diff struct {
	Files []string // relative to the repository root, with slashes
	Text  string
}

// Check is a command that shows whether a milestone or the project is done.
type Check struct {
	Command string
	Network bool
	// Forbidden are the paths that no agent may read. The work of agents that the
	// command runs may not either.
	Forbidden []string
	// Approved says that the user has seen the command, in the specification.
	// Any other was thought of by a model, and needs what permission a command
	// of an agent would need.
	Approved bool
}

// Workspace keeps the files of one run: a combined state that only accepted
// work reaches, and places for the agents that write. Submit, Diff, Snapshot
// and Run are never called at the same time as another Submit.
type Workspace interface {
	// Location tells the user where the combined state is, for example a
	// worktree and its branch. It is never empty.
	Location() string
	// Snapshot names the combined state as it is now, for a later Diff: the
	// same files have the same name, others another one. It must stay valid
	// when kode is started again.
	Snapshot(ctx context.Context) (string, error)
	Diff(ctx context.Context, since string) (Diff, error)
	// Open gives a worker a place that holds the combined state. When the last
	// place of that name was not given back, because the run or kode stopped, it
	// still has what was changed in it.
	Open(ctx context.Context, name string) (Place, error)
	// Scratch gives the challenger a place that holds the combined state and
	// has a ScratchDir, which still has what was written there when the place of
	// that name was not given back. Nothing of it ever reaches the combined state.
	Scratch(ctx context.Context, name string) (Place, error)
	// Submit moves what was changed in a place into the combined state, all of
	// it or nothing. When a change is outside of access or does not fit,
	// refused says so in words for the worker and nothing has moved.
	Submit(ctx context.Context, place Place, access Access) (files []string, refused string, err error)
	// MayRun says why a command can never run here, for the one who planned it.
	// It is nil when the command runs, or when the user can be asked about it.
	MayRun(check Check) error
	// Run executes a command on the combined state in the sandbox. A command
	// that fails, or takes too long, is a result and no error; an error says why
	// it did not run, for example that the user said no. What it writes must not
	// become a part of the combined state.
	Run(ctx context.Context, check Check) (exitCode int, output string, err error)
	// Close gives a place back.
	Close(ctx context.Context, place Place) error
}

// Clock tells the time a run has taken.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// After ends by itself, at most an hour after the run that asked for it.
func (systemClock) After(d time.Duration) <-chan time.Time {
	over, _ := llm.Later(d)
	return over
}

// Options are what an Engine is built from.
type Options struct {
	// DB opens state.db, migrated with Migrations.
	DB func(ctx context.Context) (*sql.DB, error)
	// Dir is where each run gets a directory with documents for the user.
	Dir string
	// Open gives the crew and the workspace of a run each time it is started.
	Open func(ctx context.Context, runID string) (Crew, Workspace, error)
	// Notify shows the user one line of progress. The line may hold text of a
	// model, so it must be made safe for a terminal. Calls can overlap.
	Notify func(line string)
	// Scrub takes credentials out of a text before it is stored.
	Scrub func(string) string
	// Decided is told what was decided in a milestone that has passed. It may be
	// nil.
	Decided func(ctx context.Context, decisions []string)
	// Waiting reports that everything at work waits for an answer of the user.
	// It is asked every few seconds, from a goroutine that it must not hold up,
	// and that time does not count as minutes of the run. It may be nil.
	Waiting func() bool
	// Alone reports that nobody is there to decide. A milestone that has used up
	// its repairs then goes on with what the challenger still found, when all
	// others passed it. It may be nil.
	Alone func() bool
	// Clock is the system clock when nil.
	Clock Clock
}

// Engine creates runs and drives them.
type Engine struct {
	opts Options

	mu sync.Mutex
	// active holds what stops each run this engine is driving, and driven its
	// session once it is open.
	active map[string]context.CancelCauseFunc
	driven map[string]*session
}

// New builds an Engine. It opens nothing.
func New(opts Options) *Engine {
	if opts.Clock == nil {
		opts.Clock = systemClock{}
	}
	return &Engine{opts: opts, active: map[string]context.CancelCauseFunc{}, driven: map[string]*session{}}
}

// Problems lists everything wrong with a document or an answer, each in words
// its author can act on.
type Problems []string

func (p Problems) Error() string { return strings.Join(p, "\n") }

// limited keeps the first items and says how many are left out.
func limited(items []string, most int) []string {
	if len(items) <= most {
		return items
	}
	return append(slices.Clone(items[:most]), fmt.Sprintf("... and %d more", len(items)-most))
}

// list writes one bullet per item.
func list(items []string) string {
	if len(items) == 0 {
		return "- none\n"
	}
	return "- " + strings.Join(items, "\n- ") + "\n"
}
