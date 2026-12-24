package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// taskStopTimeout is how long kode waits for a background task to end once it
// was stopped: its commands are killed and its worktree is put away.
const taskStopTimeout = 5 * time.Second

type appBackgroundAdapter struct {
	app *app
}

func toSlashBackgroundInfo(s tools.BackgroundSnapshot) slash.BackgroundProcessInfo {
	return slash.BackgroundProcessInfo{
		ID:        s.ID,
		Command:   s.Command,
		Running:   s.Running,
		ExitCode:  s.ExitCode,
		Killed:    s.Killed,
		TimedOut:  s.TimedOut,
		StartedAt: s.StartedAt,
		EndedAt:   s.EndedAt,
		Tail:      s.Tail,
		Dropped:   s.Dropped,
	}
}

func toSlashTaskInfo(t agent.BackgroundTask) slash.BackgroundProcessInfo {
	info := slash.BackgroundProcessInfo{
		ID:        t.Name,
		Command:   "task: " + t.Description,
		Running:   t.Running,
		Outcome:   t.Outcome,
		StartedAt: t.StartedAt,
		EndedAt:   t.EndedAt,
		Tail:      t.Result,
	}
	if t.Tokens > 0 {
		info.Command += " (" + ui.FormatTokens(t.Tokens) + " tokens)"
	}
	if t.Running {
		info.Tail = strings.Join(t.Calls, "\n")
	}
	return info
}

func (a *app) backgroundTask(name string) (agent.BackgroundTask, bool) {
	for _, t := range a.Subagents.BackgroundTasks() {
		if t.Name == name {
			return t, true
		}
	}
	return agent.BackgroundTask{}, false
}

// onBackgroundTask counts the tasks for the footer and says when one is done.
func (a *app) onBackgroundTask(t agent.BackgroundTask) {
	switch {
	case t.Running:
		a.tasksRunning.Add(1)
	default:
		a.tasksRunning.Add(-1)
		switch t.Outcome {
		case "killed": // /bashes says so
		case "stopped":
			a.notice(fmt.Sprintf("%s stopped: %s", t.Name, t.Description))
		default:
			a.notice(fmt.Sprintf("%s %s: %s · kode reads the result with its next request", t.Name, t.Outcome, t.Description))
		}
	}
	if a.footerChanged != nil {
		a.footerChanged()
	}
}

// deliverTaskResults puts the results of background tasks before the next
// message of the user.
func (a *app) deliverTaskResults(session *agent.Session) {
	for _, result := range a.Subagents.TakeBackgroundResults() {
		session.AddUserContext(result)
	}
}

// forgetBackgroundTasks stops the background tasks of a conversation that ends,
// also when ctx is what ended it.
func forgetBackgroundTasks(ctx context.Context, subagents *agent.SubagentExecutor) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskStopTimeout)
	defer cancel()
	subagents.ForgetBackgroundTasks(ctx)
}

func (b appBackgroundAdapter) ListBackground() []slash.BackgroundProcessInfo {
	if b.app == nil || b.app.Tools == nil {
		return nil
	}
	var out []slash.BackgroundProcessInfo
	for _, s := range b.app.Tools.ListBackground() {
		out = append(out, toSlashBackgroundInfo(s))
	}
	for _, t := range b.app.Subagents.BackgroundTasks() {
		out = append(out, toSlashTaskInfo(t))
	}
	return out
}

func (b appBackgroundAdapter) GetBackground(id string) (slash.BackgroundProcessInfo, bool) {
	if b.app == nil || b.app.Tools == nil {
		return slash.BackgroundProcessInfo{}, false
	}
	if t, ok := b.app.backgroundTask(id); ok {
		return toSlashTaskInfo(t), true
	}
	s, ok := b.app.Tools.GetBackground(id)
	if !ok {
		return slash.BackgroundProcessInfo{}, false
	}
	return toSlashBackgroundInfo(s), true
}

func (b appBackgroundAdapter) KillBackground(ctx context.Context, id string) (slash.BackgroundProcessInfo, error) {
	if b.app == nil || b.app.Tools == nil {
		return slash.BackgroundProcessInfo{}, errors.New("background process manager is not initialized")
	}
	if t, ok := b.app.backgroundTask(id); ok {
		if !t.Running {
			return toSlashTaskInfo(t), nil
		}
		ctx, cancel := context.WithTimeout(ctx, taskStopTimeout)
		defer cancel()
		return toSlashTaskInfo(t), b.app.Subagents.StopBackgroundTask(ctx, id)
	}
	s, err := b.app.Tools.KillBackground(id)
	if err != nil {
		return slash.BackgroundProcessInfo{}, err
	}
	return toSlashBackgroundInfo(s), nil
}
