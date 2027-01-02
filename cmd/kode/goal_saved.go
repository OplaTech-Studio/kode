package main

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const goalResume = "resume"

// savedGoal is a goal on disk while it is not reached, so that neither esc nor a computer
// that restarts in the night ends it for good.
type savedGoal struct {
	Args  string  `json:"args"` // what the user typed after /goal
	Turns int     `json:"turns"`
	Spent float64 `json:"spent"`
	// Seen says that a person has read the check, see goalLoop. A goal that an older kode has saved
	// does not say so.
	Seen bool `json:"seen,omitempty"`
	// How it ended, how long it took and its turns, for /goal. All of it is missing in a
	// goal whose kode ended before it did.
	How  string        `json:"how,omitempty"`
	Took time.Duration `json:"took,omitempty"`
	Past []ui.GoalTurn `json:"past,omitempty"`
	// Since is when it was given, which may be long ago: it can have stood still for a night.
	Since time.Time `json:"since,omitzero"`
	// The rest is for the next process of a session that was in the middle of it: what the next turn
	// begins with, when it was to begin, and how far the model and the check are.
	Next      string `json:"next,omitempty"`
	Asked     bool   `json:"asked,omitempty"`
	Same      int    `json:"same,omitempty"`
	Idle      int    `json:"idle,omitempty"`
	Stalled   int    `json:"stalled,omitempty"`
	StallKind string `json:"stall_kind,omitempty"`
	Last      string `json:"last,omitempty"`
	Network   string `json:"network,omitempty"` // goalOnline once the user has allowed it
	// Cut says that its turn goes on there, with what it has used.
	Cut      bool          `json:"cut,omitempty"`
	TurnTook time.Duration `json:"turn_took,omitempty"`
	TurnCost float64       `json:"turn_cost,omitempty"`
	// Checking says that the turn ended and its check still has to run: a restart runs
	// the check instead of paying for another turn. TurnSteps is how many steps it took.
	Checking  bool `json:"checking,omitempty"`
	TurnSteps int  `json:"turn_steps,omitempty"`
	// SessionCost is what the background session had cost in all when this file was written,
	// so a kill before the next save does not widen usd= by what fleet.db already counted.
	SessionCost *float64 `json:"session_cost,omitempty"`
	// Process is the one that is at it, 0 once it has ended.
	Process int `json:"process,omitempty"`
}

// state is how the goal stood when it was saved.
func (s savedGoal) state() (*ui.GoalState, error) {
	set, err := parseGoal(s.Args)
	if err != nil {
		return nil, err
	}
	return &ui.GoalState{
		Goal: set.goal, Check: set.check, Turn: s.Turns, Most: set.most, Limit: set.usd,
		Began: time.Unix(0, 0), Ended: time.Unix(0, 0).Add(s.Took), Spent: func() float64 { return s.Spent },
		Now: cmp.Or(s.How, "before it was reached"), Past: s.Past,
	}, nil
}

func (a *app) loadGoal(sessionID string) (s savedGoal, err error) {
	if !a.kept(keptGoal, sessionID, &s) {
		return s, errors.New("this conversation has no goal to go on with")
	}
	return s, nil
}

// goalElsewhere is the goal that a terminal is at with the conversation id, nil for none. mark is its
// openMark, which lies beside what the project keeps.
func goalElsewhere(mark string) *goalLine {
	if !config.IsLocked(mark) {
		return nil
	}
	dir, id := filepath.Dir(filepath.Dir(mark)), filepath.Base(mark)
	goal, err := (&app{Workspace: config.WorkspacePaths{ProjectStateDir: dir}}).loadGoal(id)
	if err != nil || goal.Process == 0 || syscall.Kill(goal.Process, 0) != nil { // it has ended since, or was killed
		return nil
	}
	set, err := parseGoal(goal.Args)
	if err != nil {
		return nil
	}
	return &goalLine{Goal: oneLine(set.goal), Turn: ui.TurnOf(goal.Turns+1, set.most), Now: "kode works on it in the terminal"}
}

func (a *app) hasGoal(sessionID string) bool {
	_, err := a.loadGoal(sessionID)
	return err == nil
}

// save keeps the goal for /goal resume and for the next process of the session, with how it ended if
// it did.
func (g *goalLoop) save(how string) {
	cost := g.app.LLMRouter.Summary().TotalCostUSD
	now := savedGoal{
		Args: g.args, Turns: g.turns, Spent: cost - g.spent,
		Seen: !g.unseen, How: how, Took: time.Since(g.began), Since: g.since, Past: g.past,
		Next: g.next, Asked: g.asked, Same: g.same, Idle: g.idle, Stalled: g.stalled, StallKind: g.stallKind, Last: g.failure,
		Cut: g.cut, Checking: g.checking, TurnSteps: g.checkSteps, TurnTook: time.Since(g.turnBegan), TurnCost: cost - g.turnCost,
	}
	if g.app.background != nil {
		now.SessionCost = &cost
	}
	if g.network == goalOnline {
		now.Network = g.network
	}
	if how == "" {
		now.Process = os.Getpid()
	}
	g.app.keep(keptGoal, g.sessionID, now)
}

// inTurn keeps the goal in the middle of a turn, with what that has used so far: whoever takes it up
// from there goes on with the turn.
func (g *goalLoop) inTurn() {
	if g.goal != "" {
		g.cut = true
		g.save("")
		g.cut = false
	}
}

// completedTurn reports whether history ends with a normal final assistant reply.
func completedTurn(history []llm.Message) bool {
	if len(history) == 0 {
		return false
	}
	last := history[len(history)-1]
	if last.Role != llm.RoleAssistant || len(last.ToolCalls) > 0 {
		return false
	}
	text := strings.TrimSpace(last.Content)
	return text != agent.InterruptedNote && !strings.HasSuffix(text, "\n\n"+agent.InterruptedNote) &&
		text != agent.DeclinedNote && text != agent.OldDeclinedNote
}

func lastTurnSteps(history []llm.Message) int {
	steps := 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == llm.RoleAssistant {
			steps++
		}
		if agent.OpensTurn(history, i) {
			break
		}
	}
	return steps
}

// arrive goes on with the goal of a session that another process had before this one, which has let it
// move or was ended. begins says that a message begins a turn or goes on with one, waits that agents
// work on the goal beside it or that the model has set a time, and ended that the process before ended
// rather than moving the session cleanly.
func (g *goalLoop) arrive(begins, waits, ended bool, history []llm.Message) error {
	before, err := g.app.loadGoal(g.active.currentID())
	if err != nil || before.How != "" { // it has ended since, in a process between the two
		return err
	}
	set, err := parseGoal(before.Args)
	if err != nil {
		return err
	}
	cost := g.app.LLMRouter.Summary().TotalCostUSD
	if ended && before.SessionCost != nil {
		if extra := cost - *before.SessionCost; extra > 0 {
			before.Spent += extra
			before.TurnCost += extra
		}
	}
	// A process killed after the transcript saved the turn's answer and before turnEnded saved
	// Checking (or a goal saved by an older kode while its check ran) leaves Cut set on a
	// finished turn. Count it and run the check instead of paying for another turn.
	if ended && before.Cut && !begins && !before.Checking && completedTurn(history) {
		if before.SessionCost == nil && cost > before.Spent {
			before.Spent = cost
		}
		before.Turns++
		before.Cut, before.Checking = false, true
		if before.TurnSteps == 0 {
			before.TurnSteps = lastTurnSteps(history)
		}
	}
	if err := g.begin(set, before); err != nil {
		return err
	}
	g.turnBegan, g.turnCost, g.cut = time.Now().Add(-before.TurnTook), cost-before.TurnCost, before.Cut
	g.running, g.checking, g.checkSteps = before.Cut, before.Checking && !begins, before.TurnSteps
	g.asked, g.same, g.idle, g.stalled, g.stallKind, g.network = before.Asked, before.Same, before.Idle, before.Stalled, before.StallKind, before.Network
	g.progress.gotOn(before.Last) // the next failure is measured by it
	if g.checking {
		now := "the model goes through it once more"
		if g.check != "" {
			now = "kode checks it: " + g.check
		}
		g.show(g.turns, now)
		g.save("")
		g.wake()
		return nil
	}
	if !begins {
		if g.next, g.beside = before.Next, waits; g.next == "" && !waits {
			g.next = "This is from kode, not a message from the user. Another process of kode has this session now, and what ran beside the conversation has ended. Go on with the goal."
		}
		if g.next != "" { // else the end of the work beside it begins the next turn
			g.wake()
		}
	}
	g.showStatus("the model works on it")
	return nil
}
