package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const goalResume = "resume"

// savedGoal is a goal on disk while it is not reached, so that neither esc nor a computer
// that restarts in the night ends it for good.
type savedGoal struct {
	Args  string  `json:"args"` // what the user typed after /goal
	Turns int     `json:"turns"`
	Spent float64 `json:"spent"`
	// Unseen says that no person has read the check, see goalLoop.
	Unseen bool `json:"unseen,omitempty"`
	// How it ended, how long it took and its turns, for /goal. All of it is missing in a
	// goal whose kode ended before it did.
	How  string        `json:"how,omitempty"`
	Took time.Duration `json:"took,omitempty"`
	Past []ui.GoalTurn `json:"past,omitempty"`
	// Next is what the next turn begins with, when it was to begin.
	Next string `json:"next,omitempty"`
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

func (a *app) goalFile(sessionID string) string {
	if sessionID == "" || a.Workspace.ProjectStateDir == "" {
		return ""
	}
	return filepath.Join(a.Workspace.ProjectStateDir, "goal-"+filepath.Base(sessionID)+".json")
}

func (a *app) loadGoal(sessionID string) (s savedGoal, err error) {
	raw, err := config.ReadRegularFile(a.goalFile(sessionID))
	if err != nil {
		return s, errors.New("this conversation has no goal to go on with")
	}
	return s, json.Unmarshal(raw, &s)
}

func (a *app) hasGoal(sessionID string) bool {
	_, err := a.loadGoal(sessionID)
	return err == nil
}

// save keeps the goal for /goal resume, with how it ended if it did.
func (g *goalLoop) save(how string) {
	path := g.app.goalFile(g.sessionID)
	if path == "" {
		return
	}
	raw, err := json.Marshal(savedGoal{
		Args: g.args, Turns: g.turns, Spent: g.app.LLMRouter.Summary().TotalCostUSD - g.spent,
		Unseen: g.unseen, How: how, Took: time.Since(g.began), Past: g.past, Next: g.next,
	})
	if err == nil {
		err = config.AtomicWriteFile(path, raw, 0o600)
	}
	if err != nil {
		g.app.warnOnce("the goal is not kept for later: " + err.Error())
	}
}

// arrive goes on with the goal of a session that has moved here from another process. inTurn says
// that its turn was cut for that and goes on by itself.
func (g *goalLoop) arrive(inTurn bool) error {
	before, err := g.app.loadGoal(g.active.currentID())
	if err != nil {
		return err
	}
	set, err := parseGoal(before.Args)
	if err != nil {
		return err
	}
	g.begin(set, before)
	g.began, g.past, g.turnBegan = time.Now().Add(-before.Took), before.Past, time.Now()
	if !inTurn {
		g.next = cmp.Or(before.Next, "This is from kode, not a message from the user. The session has moved, and what ran beside the conversation has ended. Go on with the goal.")
		g.wake()
	}
	g.showStatus("the model works on it")
	return nil
}

func (g *goalLoop) forget() {
	if path := g.app.goalFile(g.sessionID); path != "" {
		_ = os.Remove(path)
	}
}
