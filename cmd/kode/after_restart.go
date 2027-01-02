package main

import (
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// What goes on once a conversation has a process again. Nobody may look at a session in the
// background, so it goes on by itself with whatever it was at. Who opens one in their terminal
// is there, and may have come for something else: they are told, and say so themselves.

// cutOff reports whether the history ends in the middle of a turn. What kode has noted for the
// next message, such as the output of a ! command, is no turn.
func cutOff(history []llm.Message) bool {
	if len(history) == 0 {
		return false
	}
	last := history[len(history)-1]
	if last.Role != llm.RoleUser {
		return last.Role == llm.RoleTool
	}
	_, said := ui.SplitBashContext(ui.StripContextBlocks(last.Content))
	return strings.TrimSpace(said) != "" || strings.Contains(last.Content, nobodyTyped)
}

// leftOpen says to who opens a conversation what was not over in it, and how that goes on.
func (a *app) leftOpen(sessionID string, history []llm.Message) string {
	_, hasLoop := a.loadLoop(sessionID)
	switch {
	case a.hasGoal(sessionID):
		return "its goal was not reached: /goal " + goalResume + " goes on with it"
	case a.marked != sessionID && config.IsLocked(a.openMark(sessionID)): // it is at work in another terminal
	case hasLoop:
		return "its loop was not over: /loop " + goalResume + " goes on with it"
	case a.background != nil: // it goes on by itself
	case cutOff(history), a.kept(keptTurn, sessionID, new(string)):
		return "its last turn was cut off: your next message takes it up again, such as: go on"
	}
	return ""
}

// goalCutOff reports whether the process that worked on the goal of a conversation has ended
// before the goal did.
func (a *app) goalCutOff(sessionID string) bool {
	goal, err := a.loadGoal(sessionID)
	return err == nil && goal.How == ""
}

// stopKept has nothing of a conversation go on by itself, as the user has stopped it.
func (a *app) stopKept(sessionID string) {
	for _, kind := range []string{keptWake, keptLoop, keptTurn, keptTeams} {
		a.forgetKept(kind, sessionID)
	}
	a.stopGoal(sessionID)
}

// stopGoal leaves a goal that was not over to /goal resume.
func (a *app) stopGoal(sessionID string) {
	if goal, err := a.loadGoal(sessionID); err == nil && goal.How == "" {
		goal.How = goalStopped
		a.keep(keptGoal, sessionID, goal)
	}
}

// leftBehind is what the process before was at when it was ended, for this one to go on with as with
// what a session brings along that moves. The registry says whether there was something: whatever a
// session waits for, it is at work. nil stands for one at rest, or that the user has stopped. Where the
// session has moved and no process has opened it since, moves is what it brings along.
func (a *app) leftBehind(row fleet.Session, moves *arrival) *arrival {
	switch {
	case row.State == fleet.Stopped && !row.InTurn:
		a.stopKept(row.SessionID)
		if moves != nil { // what the user has typed stays theirs
			moves.Goal, moves.Loop, moves.movingTeams = false, false, movingTeams{Ends: moves.Ends}
		}
		return moves
	case moves != nil:
		return moves
	case !row.AtWork():
		was := &arrival{ended: true}
		if a.kept(keptTeams, row.SessionID, &was.movingTeams); !was.Swarm {
			return nil
		}
		was.Teamwork = "" // a team at rest costs nothing, and has to hear the answer of the user
		return was
	}
	loop, ok := a.loadLoop(row.SessionID)
	was := &arrival{Goal: a.goalCutOff(row.SessionID), Loop: ok && !loop.Left, ended: true}
	a.kept(keptTeams, row.SessionID, &was.movingTeams)
	return was
}

// goOnWith takes up what the process before was at.
func (b *bgSession) goOnWith(r *repl, was arrival) {
	id := r.active.currentID()
	b.mu.Lock()
	last := b.now
	b.mu.Unlock()
	cut := was.ended && last.InTurn && r.session.InTurn()
	if err := r.app.takeTeams(b.ctx, was.movingTeams); err != nil {
		r.renderer.Warn("its team does not go on by itself: " + err.Error())
		b.says("its team does not go on by itself: "+err.Error(), fleet.NoteNo)
	}
	r.app.later.takeUp(b.ctx, id)
	r.goOn.takeUp(id, true)
	if was.Goal {
		waits := was.Swarm || was.Teamwork != "" || r.app.later.describe() != ""
		if err := r.goal.arrive(was.Begins || cut, waits, was.ended, r.session.History()); err != nil {
			r.renderer.Warn("the goal does not go on by itself: " + err.Error())
			b.says("the goal does not go on by itself: "+err.Error(), fleet.NoteNo)
		} else if r.goal.goal != "" {
			b.talk.aims(r.goal.check)
		}
	}
	if was.Loop && !was.Goal && r.loopCmd.takeUp() {
		r.runGoesOn()
	}
	switch {
	case was.ended && last.AtWork():
		b.goOnFrom(r, last, cut)
	case last.State == fleet.Working: // as what moves without a turn is listed until it is here
		b.telling.Lock()
		defer b.telling.Unlock()
		b.rest(b.lastWord(r, last))
	}
	if was.Ends != "" { // the next turn, or the rest of the one that was cut off, begins with it
		r.session.AddUserContext(ui.ContextBlock("background_task", "Another process of kode has this conversation now. What the one before ran in the background has ended with it, and nothing comes of it any more:\n"+
			was.Ends+"\nStart again what you still need."))
	}
}

// lastWord is how the last turn of the conversation ended.
func (b *bgSession) lastWord(r *repl, last fleet.Report) fleet.Report {
	history := r.session.History()
	if len(history) > 0 && !r.session.InTurn() {
		return b.completed(history[len(history)-1].Content, last.Usage)
	}
	return fleet.Report{State: fleet.Idle, Summary: "its last turn is over", Usage: last.Usage}
}

// goOnFrom goes on after last, the last word of a process that was ended. cut says that this was in
// the middle of a turn.
func (b *bgSession) goOnFrom(r *repl, last fleet.Report, cut bool) {
	history, over := r.session.History(), b.lastWord(r, last)
	waiting, err := b.store.Waiting(b.ctx, b.id)
	switch {
	case len(history) == 0 && (waiting > 0 || err != nil): // its first message
		return
	case len(history) == 0:
		over.State, over.Summary = fleet.Stopped, "its turn was cut short; a message goes on from there"
	case !last.InTurn && len(r.app.staysHere(false)) == 0: // such as a build, whose end would have begun the next turn
		r.goOn.begin(r.active.currentID(), "The process of kode was started again, and what ran in the background has ended with the one before. This is what the session was at: "+last.Summary+
			". See what came of it, and start again what is still needed.", 0)
	}
	b.telling.Lock()
	defer b.telling.Unlock()
	if !cut { // the turn was saved to its end
		b.rest(over)
		return
	}
	if err := b.store.Send(b.ctx, b.id, fleet.Message{Resume: true}); err != nil {
		b.log("go on with the turn", err)
	}
	b.wakePrompt()
	b.mu.Lock()
	b.ended = over // and the registry says that it works, as it does in a moment
	b.mu.Unlock()
}

// keepTeams writes down what is at work beside the conversation, for the next process.
func (b *bgSession) keepTeams() {
	now := b.repl.app.teamsThatMove()
	b.mu.Lock()
	known := b.teams == now
	b.teams = now
	b.mu.Unlock()
	if !known {
		b.repl.app.keep(keptTeams, b.repl.active.currentID(), now)
	}
}
