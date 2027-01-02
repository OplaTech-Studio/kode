package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// heldTeam gives the rig a model that plays a lead with a team of two. The members get no answer
// before the channel is closed.
func (r *fleetRig) heldTeam() (*teamModel, chan struct{}) {
	model := &teamModel{asked: map[string][]modelRequest{}}
	members := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		raw, _ := io.ReadAll(q.Body)
		q.Body = io.NopCloser(bytes.NewReader(raw))
		if bytes.Contains(raw, []byte("custom_agent_instructions")) {
			select {
			case <-members:
			case <-q.Context().Done():
				return
			}
		}
		model.ServeHTTP(w, q)
	}))
	r.t.Cleanup(srv.Close)
	writePricedProviderConfig(r.t, r.home, srv.URL)
	return model, members
}

func TestASessionIsAtWorkWhileItsTeamIs(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	model, members := r.heldTeam()

	id := r.start("/swarm look at this")
	row := r.wait(id, "at work for its team", func(row fleet.Session) bool { return strings.Contains(row.Summary, "swarm 0/2 · ") })
	if row.State != fleet.Working || row.InTurn {
		t.Errorf("the session is %s, in a turn: %v", row.State, row.InTurn)
	}
	w := r.webOf()
	r.wait(id, "a team in the list", func(fleet.Session) bool { return r.webRow(w, id).Team != nil })
	if got := fmt.Sprintf("%+v", *r.webRow(w, id).Team); got != "{Kind:Swarm Goal:look at this Notice: Done:0 All:2 Blocked:0 StuckBy: Working:2 Looks:[0 1] Others:0}" {
		t.Errorf("the team in the list: %s", got)
	}
	r.seesBoard(w, id, `"title":"Look one"`, "Swarm · 0 of 2 done")
	close(members)
	row = r.waitState(id, fleet.Completed)
	if model.wait(t, "lead", 3); strings.Contains(row.Summary, "swarm") {
		t.Errorf("its team has nothing to do, and it says %q", row.Summary)
	}
	r.wait(id, "word that the team is done", func(row fleet.Session) bool {
		return strings.HasPrefix(row.Summary, "the team has done its tasks, 2 of 2 · ")
	})
	r.wait(id, "no team in the list", func(fleet.Session) bool { return r.webRow(w, id).Team == nil })
	r.seesBoard(w, id, `"done":2`, "Swarm · 2 of 2 done")
	if rows, err := w.List(t.Context()); err != nil || len(rows) != 1 {
		t.Errorf("the members are sessions in the list: %+v, %v", rows, err)
	}
	if err := w.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.wait(id, "the end of the process", func(row fleet.Session) bool { return !row.Alive }) // it ends after the answer
	r.seesBoard(w, id, `"done":2`, "Swarm · 2 of 2 done")                                    // from what the process has left
}

// A team that is at work goes along with its session, and its members go on where they were.
func TestBgTakesTheTeamAlong(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	model, members := r.heldTeam()
	r.trusts()
	s := r.open()
	s.send("/swarm look at this\r")
	model.wait(t, "lead", 2)
	waitForPlain(t, s.out, "team: 2 of 2 working")
	s.send("/bg\r")
	s.ends()
	id := s.onlyRow().ID
	r.wait(id, "at work for its team", func(row fleet.Session) bool { return strings.Contains(row.Summary, "swarm 0/2 · ") })
	close(members)
	r.waitState(id, fleet.Completed)
	r.seesBoard(r.webOf(), id, `"done":2`, "Swarm · 2 of 2 done")
	if said := plainOutput(s.out.String()); strings.Contains(said, "Stop") && strings.Contains(said, "move the session?") {
		t.Error("it wanted to stop the team")
	}
}

// seesBoard waits until a page that follows the session has part of the board of its team, and line
// over the conversation.
func (r *fleetRig) seesBoard(w *webSessions, id, part, line string) {
	r.t.Helper()
	ctx, leaves := context.WithCancel(r.t.Context())
	defer leaves()
	feed := fleet.NewFeed()
	go w.Follow(ctx, id, feed)
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		board, _ := feed.Board()
		said := ""
		changes, _ := feed.Since(0)
		for _, c := range changes {
			said += string(c.Status)
		}
		if strings.Contains(string(board), part) && strings.Contains(said, line) {
			return
		}
		if time.Now().After(end) {
			r.t.Fatalf("the board: %s\nthe status: %s", board, said)
		}
	}
}

// Agents of a conversation without a team stand over it while they work.
func TestTheAgentsBesideAConversationAreShown(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("DELEGATE it", func(d *dispatch) { d.opts.PermissionMode = "plan" })
	s := r.follow(w, id)
	s.wait("an agent at work", func(_ []fleet.Entry, now sessionStatus) bool {
		return len(now.Agents) == 1 && now.Agents[0].Works && now.Agents[0].Began > 0 && now.Team == ""
	})
	if row := r.webRow(w, id); row.Team != nil {
		t.Errorf("a team in the list: %+v", row.Team)
	}
}

// A task that its lead could not help with waits for the user, whoever else still works.
func TestATaskThatIsBlockedNeedsTheUser(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	model, members := r.heldTeam()
	const asks = "on iPhone or on Android first?"
	model.play = func(_, last string) (calls, text string) {
		switch {
		case strings.Contains(last, "Task 1 of the team's board is yours"):
			return toolCallJSON(0, "task_update", map[string]any{"id": 1, "state": "blocked", "note": asks}), ""
		case strings.Contains(last, "both at once"):
			return toolCallJSON(0, "task_update", map[string]any{"id": 1, "state": "cancelled", "note": "both"}), ""
		}
		return "", ""
	}
	id := r.start("/swarm look at this")
	r.wait(id, "at work for its team", func(row fleet.Session) bool { return strings.Contains(row.Summary, "swarm 0/2 · ") })
	close(members)
	row := r.wait(id, "waiting for the user alone", func(row fleet.Session) bool { return row.State == fleet.NeedsInput && row.Waiting != fleet.WaitBlocked })
	if row.Waiting != fleet.WaitLimit || !strings.Contains(row.Summary, "blocked: Look one: "+asks) {
		t.Errorf("it waits for %q: %q", row.Waiting, row.Summary)
	}
	r.send(id, "both at once")
	r.waitState(id, fleet.Completed)
}

// A goal goes on between its turns, and one that has had them all waits for the user until they say
// what becomes of it.
func TestAGoalThatIsGivenUpNeedsTheUser(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("/goal x2 name every flag")
	row := r.waitState(id, fleet.NeedsInput)
	if want := "goal not reached; /goal resume goes on with it"; row.Waiting != fleet.WaitLimit || row.Summary != want {
		t.Errorf("it waits for %q: %q", row.Waiting, row.Summary)
	}
	events, err := r.s.store.Events(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if strings.Contains(e.Detail, string(fleet.Completed)) {
			t.Errorf("it was done in between: %s %s", e.Kind, e.Detail)
		}
	}
	r.send(id, "/goal stop")
	r.waitState(id, fleet.Completed)
	r.send(id, "/goal x2 name them once more")
	r.waitState(id, fleet.NeedsInput)
	r.send(id, "leave it")
	r.waitAsked("leave it")
	r.waitState(id, fleet.Completed)
}

// A goal that the user has stopped is not reached, so its session is not done, also after a turn that
// nobody typed, until the user asks for something else. Commands that only look change nothing.
func TestAGoalThatIsStoppedIsNotDone(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("/goal name every flag")
	r.waitAsked("name every flag")
	r.send(id, "/goal stop")
	stopped := func() {
		t.Helper()
		if row := r.waitState(id, fleet.Idle); row.Summary != "goal stopped, not reached · /goal resume goes on with it" {
			t.Errorf("it says %q", row.Summary)
		}
	}
	stopped()
	release()
	r.send(id, "/recap all")
	r.wait(id, "asked for nothing", func(fleet.Session) bool { n, err := r.s.store.Waiting(t.Context(), id); return err == nil && n == 0 })
	stopped()
	said := func(message, want string) {
		t.Helper()
		r.send(id, message)
		r.wait(id, want, func(row fleet.Session) bool {
			return row.State == fleet.Completed && strings.HasPrefix(row.Summary, want)
		})
	}
	said("leave it", "goal not reached · Did: ") // or nobody would find it again in the lists
	r.send(id, "/goal stop")
	said("and now", "Did: and now")
}

func TestARunThatIsBlockedNeedsTheUser(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	tw.app.teamworkRef.Store(tw)
	b := &bgSession{repl: &repl{app: tw.app, active: &activeSession{}}}
	done := fleet.Report{State: fleet.Completed, Summary: "it runs"}
	if got := b.beside(done); got != done {
		t.Errorf("without a run: %+v", got)
	}
	tw.run = &teamworkRun{id: "tw-1", passed: " 1/3"}
	if got := b.beside(done); got.State != fleet.Working || got.Summary != "teamwork 1/3" {
		t.Errorf("while a run works: %+v", got)
	}
	tw.run, tw.blocked = nil, "milestone M1 has 1 problem left"
	if got := b.beside(done); got.State != fleet.NeedsInput || got.Waiting != fleet.WaitLimit || !strings.Contains(got.Summary, "1 problem left") {
		t.Errorf("with a blocked run: %+v", got)
	}
	if failed := (fleet.Report{State: fleet.Failed}); b.beside(failed) != failed {
		t.Error("a failed turn is hidden")
	}
	tw.blocked = ""
	tw.app.goalState.Store(&ui.GoalState{Goal: "g", Ended: time.Now(), Now: "reached · 2 turns"})
	if got := b.beside(done); got.State != fleet.Completed || got.Summary != "goal reached · "+done.Summary {
		t.Errorf("with a goal that was reached: %+v", got)
	}
	tw.app.goalState.Store(nil)
	tw.app.waitsUntil(time.Date(2026, 12, 31, 3, 4, 0, 0, time.UTC))
	if got := b.beside(fleet.Report{State: fleet.Failed, Summary: "API 401: bad key"}); got.State != fleet.Working || got.Summary != "goes on at 03:04: API 401: bad key" {
		t.Errorf("a session that goes on by itself after an error is %+v", got)
	}
}

// A goal is stopped from elsewhere at once, with the turn that runs for it, and /goal resume goes on
// with it. What else is sent goes before its next turn.
func TestAGoalIsStoppedFromElsewhere(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	release := r.model.holdAnswers()
	id := r.start("/goal name every flag")
	r.waitAsked("name every flag")
	s := r.follow(w, id)
	if _, err := w.Send(t.Context(), id, web.Message{Text: "/goal stop"}); err != nil {
		t.Fatal(err)
	}
	s.wait("the turn to end while the model says nothing", func(_ []fleet.Entry, now sessionStatus) bool { return !now.InTurn && now.State != fleet.Working })
	release()
	before := len(r.model.requests("name every flag"))
	if _, err := w.Send(t.Context(), id, web.Message{Text: "/goal resume"}); err != nil {
		t.Fatal(err)
	}
	s.wait("the goal to go on", func(_ []fleet.Entry, _ sessionStatus) bool { return len(r.model.requests("name every flag")) > before })
}

// A list that was opened during a turn of a goal does not keep the next one from beginning when
// nobody is there any more.
func TestAListHoldsUpNoGoal(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("/goal name every flag")
	r.waitAsked("name every flag")
	a := r.attach(id)
	waitForPlain(t, a.seen, "name every flag")
	a.typed <- "/model\r"
	waitForPlain(t, a.seen, "Select a model")
	a.goes()
	if err := <-a.left; err != nil {
		t.Fatal(err)
	}
	release()
	r.waitAsked("goal_status")
	r.send(id, "/goal stop")
	r.wait(id, "the end of the goal", func(row fleet.Session) bool { return !row.InTurn && row.State != fleet.Working })
}

// blockedTeam has the member with the first task give it back with a question, and the other one work until
// ends is called. What the user says with "both at once" the lead passes on. works is how often a member
// was asked to do the second task, and hears how often the first was given the answer.
func (r *fleetRig) blockedTeam() (works, hears func() int, model *teamModel, ends func()) {
	r.t.Helper()
	hold := make(chan struct{})
	ends = sync.OnceFunc(func() { close(hold) })
	var blocked atomic.Value
	model = &teamModel{asked: map[string][]modelRequest{}, play: func(who, last string) (calls, text string) {
		switch {
		case who != "lead" && strings.Contains(last, "Task 2 of the team's board is yours"):
			<-hold
		case who != "lead" && strings.Contains(last, "Task 1 of the team's board is yours"):
			blocked.Store(who)
			return toolCallJSON(0, "task_update", map[string]any{"id": 1, "state": "blocked", "note": "iPhone or Android first?"}), ""
		case who == "lead" && strings.Contains(last, "both at once"):
			return toolCallJSON(0, "team_message", map[string]any{"to": blocked.Load(), "message": "take both"}), ""
		}
		return "", ""
	}}
	srv := httptest.NewServer(model)
	r.t.Cleanup(srv.Close)
	r.t.Cleanup(ends)
	writePricedProviderConfig(r.t, r.home, srv.URL)
	heard := func(what string) func() int {
		return func() (n int) {
			for _, q := range append(model.requests("one"), model.requests("two")...) {
				if strings.Contains(q.last, what) {
					n++
				}
			}
			return n
		}
	}
	return heard("Task 2 of the team's board is yours"), heard("take both"), model, ends
}

// The computer goes down in the night. What can go on goes on without the user, and the question waits
// for them: once only that is left, nothing starts a process for it, and the answer reaches the team.
func TestATeamWithABlockedTaskGoesOnAfterItsProcessWasKilled(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	works, hears, _, ends := r.blockedTeam()
	appendConfig(t, r.home, "agents:\n  idle_exit: 1s\n")
	w := r.webOf()
	asks := func(row fleet.Session) bool {
		return !row.InTurn && row.State == fleet.NeedsInput && strings.Contains(row.Summary, "blocked: Look one: iPhone or Android first?")
	}
	web := func() { w.startCutOff(t.Context(), time.Now().Add(time.Minute), map[string]startTry{}) }
	id := r.start("/swarm look at this")
	r.wait(id, "blocked", func(row fleet.Session) bool { return asks(row) && works() == 1 })
	r.gone(id)
	if !r.row(id).CutOff {
		t.Fatal("nobody goes on with what the other member was at")
	}
	web()
	r.wait(id, "at work, and asking still", func(row fleet.Session) bool { return asks(row) && works() == 2 })

	ends()
	row := r.wait(id, "without a process", func(row fleet.Session) bool { return !row.Alive })
	if !asks(row) || row.CutOff {
		t.Errorf("it is cut off %v, %s: %s", row.CutOff, row.State, row.Summary)
	}
	if web(); r.row(id).Alive {
		t.Error("a process was started for a question that only the user answers")
	}
	r.send(id, "both at once")
	r.wait(id, "told the answer", func(fleet.Session) bool { return hears() == 1 })
}

// The same with a goal beside the team, which has its next turn once that is done.
func TestAGoalBesideABlockedTeamGoesOnAfterItsProcessWasKilled(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	works, _, model, ends := r.blockedTeam()
	id := r.start("/swarm look at this")
	blocked := func(row fleet.Session) bool { return !row.InTurn && strings.Contains(row.Summary, "blocked: Look one") }
	r.wait(id, "blocked", func(row fleet.Session) bool { return blocked(row) && works() == 1 })
	r.send(id, "/goal x9 name every flag")
	r.wait(id, "waiting with its goal", func(row fleet.Session) bool { return blocked(row) && r.goalOf(row).Turns == 1 })
	r.gone(id)
	before := len(model.requests("lead"))
	r.webOf().startCutOff(t.Context(), time.Now().Add(time.Minute), map[string]startTry{})
	r.wait(id, "at work, and asking still", func(row fleet.Session) bool { return blocked(row) && row.State == fleet.NeedsInput && works() == 2 })
	ends()
	r.wait(id, "at its goal again", func(row fleet.Session) bool {
		return slices.ContainsFunc(model.requests("lead")[before:], func(q modelRequest) bool { return strings.Contains(q.last, "Go through the goal once more") })
	})
}
