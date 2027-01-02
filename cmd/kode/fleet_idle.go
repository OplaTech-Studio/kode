package main

import (
	"context"
	"slices"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
)

// leaveWhenIdle ends the process of a session that has waited long enough for
// its user. It is started again for the next message.
func (b *bgSession) leaveWhenIdle(ctx context.Context) {
	defer crash.Recover()
	limit := b.cfg.IdleExit.Std()
	if limit <= 0 {
		return
	}
	tick := time.NewTicker(min(limit/4+time.Millisecond, time.Minute))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if b.hasRested(ctx, limit) {
			b.end(errIdle)
			return
		}
	}
}

// hasRested reports whether the session has waited for limit, and closes it to messages
// then. What it tells the registry is written first: a process that ended before that
// left a turn behind that seemed cut off.
func (b *bgSession) hasRested(ctx context.Context, limit time.Duration) bool {
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	works := b.now.AtWork()
	rests := b.open && !b.remote.on() && !b.taking && b.answering == 0 && !b.now.InTurn && b.now.State != fleet.Queued && !b.asking && !b.attached && time.Since(b.restedAt) >= limit
	b.mu.Unlock()
	if !rests || len(b.repl.app.staysHere(false)) > 0 {
		return false
	}
	if works {
		if b.tellBeside() { // what was at work has ended just now, and teamsChanged is on its way
			return false
		}
		b.mu.Lock()
		stillAtWork := b.now.AtWork()
		b.mu.Unlock()
		if stillAtWork {
			return false
		}
	}
	if !b.told() {
		return false
	}
	ok, err := b.store.Rest(ctx, b.id)
	if err != nil {
		b.log("end while idle", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rested = ok
	return ok
}

// staysHere lists what runs in this process and could not go on in another one. When the session is
// moving its goal or its loop and its teams go along, see arrival, and what kode waits for does, see keep.
func (a *app) staysHere(moving bool) []string {
	tasks, commands := a.besideTurn()
	out := append(commands, tasks...)
	for _, status := range []*string{a.loopStatus.Load(), a.goesOn.Load(), a.looksAgain.Load()} {
		if status != nil && !moving {
			out = append(out, *status)
		}
	}
	if a.DAP != nil && a.DAP.Status().Active {
		out = append(out, "the debugger")
	}
	if !moving {
		out = append(out, a.teamsAtWork(false)...) // one without anything to do is there again in the next process
	}
	return slices.Clip(out)
}

// atWork lists the sub-agents and the shell commands that go on beside the
// conversation, each beginning with its id.
func (a *app) atWork() (tasks, commands []string) {
	tasks, commands = a.besideTurn()
	return append(tasks, a.teamsAtWork(false)...), commands
}

// besideTurn is what atWork has but for the teams.
func (a *app) besideTurn() (tasks, commands []string) {
	if a.Subagents != nil {
		for _, t := range a.Subagents.BackgroundTasks() {
			if t.Running {
				tasks = append(tasks, t.Name+" "+oneLine(t.Description))
			}
		}
	}
	if a.Tools != nil {
		for _, c := range a.Tools.ListBackground() {
			if c.Running {
				commands = append(commands, c.ID+" "+oneLine(c.Command))
			}
		}
	}
	return tasks, commands
}
