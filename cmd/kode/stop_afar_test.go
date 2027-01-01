package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/fleet"
)

// A goal that waits for its next turn is at work, so the page offers to stop it. The stop reached nothing
// then, and ended the next message of the user instead. Once the goal was stopped, what its model waited
// for began a turn all the same.
func TestAStopEndsAGoalThatWaits(t *testing.T) {
	t.Parallel()
	for state, enter := range map[string]func(r *fleetRig) (line, says string){
		"for its provider": func(r *fleetRig) (string, string) {
			r.refuses("name every flag", func(w http.ResponseWriter) { _, _ = io.WriteString(w, "<p>this is no model</p>") })
			return "/goal x9 name every flag", "goes on at"
		},
		"for a check that fails again": func(*fleetRig) (string, string) { return `/goal check="false" x9 name every flag`, "goes on at" },
		"for what its model waits for": func(*fleetRig) (string, string) { return "/goal x9 WAKE me", "looks again at" },
	} {
		for action, stop := range map[string]func(r *fleetRig, id string){
			"the command": func(r *fleetRig, id string) { r.send(id, "/goal stop") },
			"the button": func(r *fleetRig, id string) {
				if err := r.webOf().Stop(r.t.Context(), id); err != nil {
					r.t.Error(err)
				}
			},
		} {
			t.Run(state+", "+action, func(t *testing.T) {
				t.Parallel()
				r := newFleetRig(t, "")
				line, says := enter(r)
				id := r.start(line)
				r.wait(id, "waiting", func(row fleet.Session) bool { return !row.InTurn && strings.Contains(row.Summary, says) })
				stop(r, id)
				row := r.wait(id, "at rest", func(row fleet.Session) bool { return row.State != fleet.Working })
				if how := r.goalOf(row).How; how != goalStopped || r.keeper().kept(keptWake, row.SessionID, new(savedWake)) {
					t.Errorf("the goal is %q, or what its model waits for begins a turn", how)
				}
				r.send(id, "and now")
				r.wait(id, "done with the next message", func(row fleet.Session) bool {
					return r.model.heard("and now") && row.State == fleet.Completed
				})
			})
		}
	}
}

// The agents beside the conversation ask the model as well, and their work costs as much.
func TestAStopFromAfarEndsTheTeam(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	_, members := r.heldTeam()
	t.Cleanup(func() { close(members) })
	id := r.start("/swarm look at this")
	r.wait(id, "at work for its team", func(row fleet.Session) bool { return !row.InTurn && strings.Contains(row.Summary, "swarm 0/2 · ") })
	if err := r.webOf().Stop(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.wait(id, "at rest", func(row fleet.Session) bool { return row.State != fleet.Working })
	a := r.keeper()
	r.wait(id, "a team that stays paused", func(row fleet.Session) bool {
		var teams movingTeams
		return a.kept(keptTeams, row.SessionID, &teams) && !teams.Swarm
	})
}

// A check may take half an hour. The list said that the model works meanwhile.
func TestTheListSaysThatAGoalIsChecked(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start(`/goal check="sleep 2" x9 name every flag`)
	r.wait(id, "checked", func(row fleet.Session) bool { return strings.Contains(row.Summary, "kode checks it: sleep 2") })
}

// Who says no to a step without a word of more is told that kode has stopped and waits for them. The
// goal and the loop went on with their next turn all the same.
func TestANoStopsWhatGoesOnByItself(t *testing.T) {
	t.Parallel()
	for line, says := range map[string]string{"/goal x4 WRITE it\r": "goal stopped", "/loop 30s WRITE it\r": "loop stopped"} {
		t.Run(says, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			s := r.open()
			s.send(line)
			waitForPlain(t, s.out, "Do you want to create out.txt?")
			s.answer("\x1b", "to decline without a note")
			s.answer("\x1b", "Stopped, as you said no")
			waitForPlain(t, s.out, says)
			s.send("\x04")
			s.ends()
			if n := len(r.model.requests("")); n != 1 {
				t.Errorf("the model was asked %d times", n)
			}
		})
	}
}

// What was sent before the word to go on comes to the prompt before it, too. The command ended the goal or
// the loop there, and left the turn that was cut off to go on.
func TestAStopAtThePromptHoldsTheTurnThatIsToGoOn(t *testing.T) {
	t.Parallel()
	for name, line := range map[string]string{"/goal stop": "/goal x5 look at it", "/loop stop": "/loop 30m x5 look at it"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			release := r.model.holdAnswers()
			id := r.start(line)
			r.waitAsked("look at it")
			r.gone(id)
			release()
			asked := len(r.model.requests(""))
			if err := r.s.store.Send(t.Context(), id, fleet.Message{Text: name}); err != nil {
				t.Fatal(err)
			}
			r.opens(id)
			r.waitState(id, fleet.Idle)
			r.send(id, "and now")
			r.wait(id, "done", func(row fleet.Session) bool { return r.model.heard("and now") && row.State == fleet.Completed })
			if n := len(r.model.requests("")) - asked; n != 1 {
				t.Errorf("the turn went on, with %d requests and that for the message", n-1)
			}
		})
	}
}

// A stop may come while the process of the session only starts, as right after /bg. Sent as a command it
// waited for the end of the turn that it was to end; from the page it was lost, or ended the goal alone.
func TestAStopHoldsWhileTheSessionStarts(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]func(r *fleetRig, id string) error{
		"the command": func(r *fleetRig, id string) error {
			if err := r.s.store.Send(r.t.Context(), id, fleet.Message{Text: "/goal stop"}); err != nil {
				return err
			}
			return r.launch(r.t.Context(), r.row(id)) // and nobody tells it later to look
		},
		"the button": func(r *fleetRig, id string) error {
			if err := r.s.store.Send(r.t.Context(), id, fleet.Message{Resume: true}); err != nil { // as a process that was killed has left it
				return err
			}
			if err := r.launch(r.t.Context(), r.row(id)); err != nil {
				return err
			}
			return r.webOf().Stop(r.t.Context(), id)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			r.trusts()
			s := r.open(func(o *cliOptions) { o.LaunchSession = func(context.Context, fleet.Session) error { return nil } })
			release := r.model.holdAnswers()
			s.send("/goal x5 walk steps=3\r")
			r.waitAsked("walk")
			s.send("/bg\r")
			waitForOutput(t, s.out, "queued: /bg")
			r.model.holdAnswers() // the turn would last for ever there
			release()
			s.ends()
			row := s.onlyRow()
			if err := stop(r, row.ID); err != nil {
				t.Fatal(err)
			}
			r.wait(row.ID, "at rest", func(row fleet.Session) bool { return row.Alive && row.State == fleet.Idle })
			if how := r.goalOf(row).How; how != goalStopped {
				t.Errorf("the goal is %q", how)
			}
		})
	}
}

// The inbox is looked at while the process of the session starts. "/loop stop" in it ended that process
// before it had opened the session, and a little later stopped nothing: the loop was taken up after it.
func TestACommandThatComesBeforeTheSessionIsOpenWaits(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	r.waitState(id, fleet.Completed)
	r.gone(id)
	if err := r.s.store.Send(t.Context(), id, fleet.Message{Text: "/loop stop"}); err != nil {
		t.Fatal(err)
	}
	starts := &repl{app: &app{}, opts: cliOptions{Interrupt: func() { t.Error("something was stopped") }}}
	(&bgSession{id: id, store: r.s.store, ctx: t.Context(), errs: io.Discard, repl: starts}).answerNow()
	if waits, err := r.s.store.Pending(t.Context(), id); err != nil || len(waits) != 1 {
		t.Errorf("what waits for the session to open is %q, %v", waits, err)
	}
}

// The run of a loop that was cut off goes on in the next process. "/loop stop" ended the loop there, and
// left the run to go on.
func TestLoopStopEndsARunThatWasTakenUp(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.model.holdAnswers()
	id := r.start("/loop 30m x5 look at it")
	r.waitAsked("look at it")
	r.gone(id)
	asked := len(r.model.requests("look at it"))
	r.opens(id)
	r.wait(id, "at its run again", func(fleet.Session) bool { return len(r.model.requests("look at it")) > asked })
	r.send(id, "/loop stop")
	row := r.waitState(id, fleet.Idle)
	if _, kept := r.keeper().loadLoop(row.SessionID); kept {
		t.Error("the loop goes on with the next process")
	}
}

// Between two runs the model of a loop may wait for something as well, which began a turn although the
// loop had been stopped.
func TestAStopOfALoopEndsWhatItsModelWaitsFor(t *testing.T) {
	t.Parallel()
	for action, stop := range map[string]func(r *fleetRig, id string){
		"the command": func(r *fleetRig, id string) { r.send(id, "/loop stop") },
		"the button": func(r *fleetRig, id string) {
			if err := r.webOf().Stop(r.t.Context(), id); err != nil {
				r.t.Error(err)
			}
		},
	} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			id := r.start("/loop 30m x5 WAKE me")
			r.wait(id, "waiting", func(row fleet.Session) bool { return !row.InTurn && strings.Contains(row.Summary, "looks again at") })
			stop(r, id)
			r.waitState(id, fleet.Completed)
		})
	}
}
