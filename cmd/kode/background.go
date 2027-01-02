package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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

// maxRunningLine is how much of a command a checkpoint shows, in runes.
const maxRunningLine = 200

// keeper tells an agent with the tools of reg, when its conversation is compacted,
// which of its processes and tasks still run, and saves what is replaced.
func (a *app) keeper(reg *tools.Registry, tasks func() []agent.BackgroundTask) agent.Keeper {
	return agent.Keeper{Save: a.saveReplaced, Running: func() (lines []string) {
		for _, p := range reg.ListBackground() {
			if p.Running {
				lines = append(lines, p.ID+": "+ui.ClipOneLine(p.Command, maxRunningLine))
			}
		}
		if tasks == nil {
			return lines
		}
		for _, t := range tasks() {
			if t.Running {
				lines = append(lines, t.Name+": "+ui.ClipOneLine(t.Description, maxRunningLine))
			}
		}
		return lines
	}}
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
			a.tells(oneLineMax(fmt.Sprintf("%s stopped: %s", t.Name, t.Description), 300), "")
		default:
			a.tells(oneLineMax(fmt.Sprintf("%s %s: %s", t.Name, t.Outcome, t.Description), 300), wentWell(t.Outcome != "failed"))
			a.taskEnded.Store(true) // after the line, which stands above the turn that this begins
			a.wake.changed()
		}
	}
	if a.footerChanged != nil {
		a.footerChanged()
	}
}

// takeAgentMail returns what background work and the members of the team have
// for the main agent.
func (a *app) takeAgentMail() []string {
	news := append(a.Subagents.TakeBackgroundResults(), a.endedCommands()...)
	return append(news, a.swarm().takeMail()...)
}

// deliverAgentMail puts it before the next message of the user, and returns the prompt for the turn. One that
// nobody typed began with older mail, which has to stay in front: a team that was paused seemed to be only
// near its limit.
func (a *app) deliverAgentMail(session *agent.Session, prompt string) string {
	mail := a.takeAgentMail()
	if began, untyped := strings.CutSuffix(prompt, typedByNobody); untyped {
		return strings.Join(append([]string{began}, mail...), "\n\n") + typedByNobody
	}
	for _, text := range mail {
		session.AddUserContext(text)
	}
	return prompt
}

// leaveConversation stops the background tasks of a conversation that ends, also
// when ctx is what ended it, closes its browser, and lets go of its team and of
// what it waits for.
func (a *app) leaveConversation(ctx context.Context) {
	a.later.leave()
	a.swarm().leave()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskStopTimeout)
	defer cancel()
	a.Subagents.ForgetTasks(ctx)
	if a.Browser != nil {
		_ = a.Browser.Close()
	}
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

// planning reports whether the user is in plan mode, where the strong model
// answers.
func (a *app) planning() bool { return a.Authorizer != nil && a.Authorizer.Mode() == agent.ModePlan }

// modelDetail is the model that answers now, with its effort.
func (a *app) modelDetail() string {
	if a.LLMRouter == nil {
		return ""
	}
	inUse := a.LLMRouter.ModelsSnapshot().Main
	if a.planning() {
		if _, strong, err := a.LLMRouter.Strong(); err == nil {
			inUse = strong
		}
	}
	return strings.Trim(inUse.Model+" · "+inUse.ReasoningEffort, " ·")
}

// footerDetail is the model and what goes on beside the conversation.
func (a *app) footerDetail() string {
	parts := []string{a.modelDetail()}
	if why := a.standsIn.Load(); why != nil && !a.LLMRouter.Chosen().Same(a.LLMRouter.ModelsSnapshot().Main) {
		parts = append(parts, *why) // until the one that the user chose answers again
	}
	if a.remoteOn.Load() {
		parts = append(parts, "remote control")
	}
	running := int(a.tasksRunning.Load())
	if reg := a.toolsRef.Load(); reg != nil {
		running += reg.RunningBackgroundCount()
	}
	if running > 0 {
		parts = append(parts, fmt.Sprintf("%d bg", running))
	}
	for _, status := range []*string{a.loopStatus.Load(), a.goesOn.Load(), a.looksAgain.Load()} {
		if status != nil {
			parts = append(parts, *status)
		}
	}
	parts = append(parts, a.study().footer(), a.swarm().footer(), a.teamwork().footer(), a.waitingDetail())
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
}

// teamsAtWork says which agents work beside the conversation, or with idle also
// a team that waits to be told more.
func (a *app) teamsAtWork(idle bool) (out []string) {
	if crew := a.swarm().Crew(); crew != nil && !crew.Ended() && !crew.Paused() && (idle || crew.Working() > 0) {
		out = append(out, a.swarm().footer())
	}
	if run := a.teamwork().footer(); run != "" {
		out = append(out, run)
	}
	return out
}

// stuckOn is what the work beside the conversation waits for the user with, or "".
func (a *app) stuckOn() string {
	if why := a.teamwork().blockedBy(); why != "" {
		return "teamwork: " + why
	}
	return a.swarm().stuckOn()
}

// goalStands is what the goal is at while it goes on, also between two of its turns. When it has ended
// after since, which is when the user last asked for something, without being reached, givenUp says
// why it needs them, or stopped that somebody has ended it. All of it is "" for a goal that is
// reached and for one that is dropped.
func (a *app) goalStands(since time.Time) (does, givenUp, stopped string) {
	goal := a.goalState.Load()
	const resume = "/goal " + goalResume + " goes on with it"
	switch {
	case goal == nil:
		return "", "", ""
	case goal.Ended.IsZero():
		return "goal, " + ui.TurnOf(goal.Turn, goal.Most) + " · " + goal.Now, "", ""
	case !goal.Ended.After(since), strings.HasPrefix(goal.Now, "reached"), !a.hasGoal(a.sessionID()): // or dropped by now
		return "", "", ""
	case goal.Now == goalStopped:
		return "", "", "goal stopped, not reached · " + resume
	}
	return "", "goal " + goal.Now + "; " + resume, ""
}

func (a *app) goalAtWork() bool {
	goal := a.goalState.Load()
	return goal != nil && goal.Ended.IsZero()
}

// comesBack says when the session goes on by itself, with a turn that broke off, a run of /loop or
// what the model waits for, and is "" for never.
func (a *app) comesBack() string {
	if at := a.goesOn.Load(); at != nil {
		return *at
	}
	if a.goalAtWork() {
		return "" // it has a line of its own
	}
	for _, status := range []*string{a.loopStatus.Load(), a.looksAgain.Load()} {
		if status != nil {
			return *status
		}
	}
	return ""
}

// goesOnBeside says what goes on without the user beside the conversation, or will, and is "" for
// nothing. goal is what that is at, back when something comes back by itself, and last what the
// session said last.
func (a *app) goesOnBeside(goal, back, last string) string {
	if a.goesOn.Load() != nil {
		return back + ": " + cmp.Or(a.goalWaits(), last)
	}
	if waits := cmp.Or(a.later.describe(), a.teamDoes()); waits != "" {
		return waits
	}
	if tasks, commands := a.atWork(); len(tasks)+len(commands) > 0 {
		return "at work: " + strings.Join(append(tasks, commands...), ", ")
	}
	if goal == "" && back != "" {
		return back + " · " + last
	}
	return goal
}

// goalReached reports whether the last goal has been reached since, which is when the user last asked
// for something.
func (a *app) goalReached(since time.Time) bool {
	goal := a.goalState.Load()
	return goal != nil && goal.Ended.After(since) && strings.HasPrefix(goal.Now, "reached")
}

// goalWaits is why the goal does not go on at once, "" without one.
func (a *app) goalWaits() string {
	goal := a.goalState.Load()
	if goal == nil || !goal.Ended.IsZero() {
		return ""
	}
	why, when, _ := strings.Cut(goal.Now, "it goes on at ")
	if _, or, ok := strings.Cut(when, ", or once "); why == "" && ok {
		return "it waits until " + or
	}
	if _, broke, ok := strings.Cut(when, " · "); why == "" && ok {
		return broke
	}
	return strings.TrimSuffix(why, " · ")
}

// stopTeams has the agents beside the conversation wait for the user, who can
// resume them.
func (a *app) stopTeams(ctx context.Context) error {
	if run := a.teamwork().at(); run != nil {
		run.cancel()
	}
	if s := a.swarm(); len(a.teamsAtWork(true)) > 0 && s.Crew() != nil && !s.Crew().Ended() {
		s.leave()
		return s.restore(ctx, s.active.currentID())
	}
	return nil
}
