package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/OplaTech-Studio/kode/internal/config"
)

const goalResume = "resume"

// savedGoal is a goal on disk while it is not reached, so that neither esc nor a computer
// that restarts in the night ends it for good.
type savedGoal struct {
	Args  string  `json:"args"` // what the user typed after /goal
	Turns int     `json:"turns"`
	Spent float64 `json:"spent"`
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

// save keeps the goal for /goal resume.
func (g *goalLoop) save() {
	path := g.app.goalFile(g.sessionID)
	if path == "" {
		return
	}
	raw, err := json.Marshal(savedGoal{Args: g.args, Turns: g.turns, Spent: g.app.LLMRouter.Summary().TotalCostUSD - g.spent})
	if err == nil {
		err = config.AtomicWriteFile(path, raw, 0o600)
	}
	if err != nil {
		g.app.warnOnce("the goal is not kept for later: " + err.Error())
	}
}

func (g *goalLoop) forget() {
	if path := g.app.goalFile(g.sessionID); path != "" {
		_ = os.Remove(path)
	}
}
