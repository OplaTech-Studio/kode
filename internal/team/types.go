package team

import (
	"fmt"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// Lead is the name of the agent that the user talks to, in every run.
	Lead = "lead"
	// User is who a message is from that the user typed to a member. No agent
	// can have the name.
	User = "user"
)

// RunState is what a run is at.
type RunState string

const (
	RunActive  RunState = "active"
	RunStopped RunState = "stopped" // by the user or the lead
	RunOver    RunState = "over"    // it reached a limit, which ended it in earlier versions
)

// Limits pause a run; 0 is no limit.
type Limits struct {
	Members     int     `json:"members,omitempty"`
	Messages    int     `json:"messages,omitempty"`
	InputTokens int     `json:"input_tokens,omitempty"`
	CostUSD     float64 `json:"cost_usd,omitempty"`
	// Minutes are those in which a kode process drove the run.
	Minutes int `json:"minutes,omitempty"`
}

// nearLimit is the share of a limit at which the lead is told of it.
const nearLimit = 0.75

// reached says which limit a share of is used up, or returns "".
func (l Limits) reached(used Usage, minutes int, share float64) string {
	switch {
	case l.CostUSD > 0 && used.CostUSD >= l.CostUSD*share:
		return fmt.Sprintf("the team spent $%.2f of $%.2f", used.CostUSD, l.CostUSD)
	case l.InputTokens > 0 && float64(used.Counted()) >= float64(l.InputTokens)*share:
		return fmt.Sprintf("the team sent %d of %d input tokens", used.Counted(), l.InputTokens)
	case l.Minutes > 0 && float64(minutes) >= float64(l.Minutes)*share:
		return fmt.Sprintf("the team worked for %d of %d minutes", minutes, l.Minutes)
	}
	return ""
}

// Ends says what pauses a run, or returns "" when nothing does.
func (l Limits) Ends() string {
	var parts []string
	if l.CostUSD > 0 {
		parts = append(parts, fmt.Sprintf("$%.2f", l.CostUSD))
	}
	if l.InputTokens > 0 {
		parts = append(parts, ui.FormatTokens(l.InputTokens)+" input tokens")
	}
	if l.Minutes > 0 {
		parts = append(parts, fmt.Sprintf("%d minutes of work", l.Minutes))
	}
	return strings.Join(parts, ", ")
}

// Run is one team at work for the session that started it.
type Run struct {
	ID, SessionID string
	Kind          string // the command that started it, such as "swarm"
	Goal          string
	State         RunState
	Limits        Limits
}

// MemberState is what a member is doing.
type MemberState string

const (
	MemberStarting MemberState = "starting"
	MemberWorking  MemberState = "working"
	MemberIdle     MemberState = "idle"
	MemberStopping MemberState = "stopping"
	MemberStopped  MemberState = "stopped"
	MemberFailed   MemberState = "failed"
)

// Ended reports whether the member takes no more messages.
func (s MemberState) Ended() bool { return s == MemberStopped || s == MemberFailed }

// Usage is what requests to models used.
type Usage struct {
	InputTokens, CachedTokens, OutputTokens int
	CostUSD                                 float64
}

// Counted is the input as a limit counts it: every step sends the conversation
// again, and what the provider has in its cache costs a tenth or less.
func (u Usage) Counted() int { return u.InputTokens - u.CachedTokens*9/10 }

// MemberSpec is what a member was started with, enough to start it again.
type MemberSpec struct {
	Role  string `json:"role"`            // its instructions
	Agent string `json:"agent,omitempty"` // the definition in .kode/agents it works as
	Model string `json:"model,omitempty"` // "" is the session's main model
	// Worktree gives it a git worktree of its own, where it may run commands
	// and change the files that it Owns. Without, it reads the checkout.
	Worktree bool     `json:"worktree,omitempty"`
	Owns     []string `json:"owns,omitempty"`
	// Transcript is the id its conversation is saved under.
	Transcript string `json:"transcript,omitempty"`
}

// Member is an agent of a run.
type Member struct {
	Name string
	Spec MemberSpec
	// Detail is what it is stuck on or waits for, or why it ended.
	State     MemberState
	Detail    string
	Usage     Usage
	UpdatedAt time.Time
}

// TaskState is where a task is on the board.
type TaskState string

const (
	TaskPending    TaskState = "pending" // it waits for the tasks it depends on
	TaskReady      TaskState = "ready"
	TaskClaimed    TaskState = "claimed"
	TaskInProgress TaskState = "in_progress"
	TaskBlocked    TaskState = "blocked"
	TaskCompleted  TaskState = "completed"
	TaskFailed     TaskState = "failed"
	TaskCancelled  TaskState = "cancelled"
)

// Over reports whether nobody works on the task any more.
func (s TaskState) Over() bool {
	return s == TaskCompleted || s == TaskFailed || s == TaskCancelled
}

// Task is an entry of the board.
type Task struct {
	ID                 int
	Title, Description string
	State              TaskState
	Owner              string // "" while anybody may claim it
	DependsOn          []int
	Accept             []string // when it counts as done
	Evidence           []string
	Note               string // the last word on it, such as why it is blocked
	CreatedBy          string
	UpdatedAt          time.Time
}

// MessageKind is what a message is about.
type MessageKind string

const (
	MsgText     MessageKind = "message"
	MsgFinding  MessageKind = "finding"
	MsgQuestion MessageKind = "question"
	MsgTask     MessageKind = "task_update"
	MsgIdle     MessageKind = "idle"
	MsgShutdown MessageKind = "shutdown_request"
)

// Message is mail from one agent of a run to another.
type Message struct {
	ID       int64
	From, To string
	Kind     MessageKind
	Body     string
	// Key keeps a message that is sent again, as after a failed answer of the
	// database, from arriving twice.
	Key string
	At  time.Time
}

// Event is a line of the log of a run.
type Event struct {
	ID     int64
	At     time.Time
	Kind   string
	Agent  string
	Task   int
	Detail string
}
