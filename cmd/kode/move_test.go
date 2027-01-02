package main

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// plays gives the rig a model that answers its n-th request with what play returns, calls of tools or
// a text.
func (r *fleetRig) plays(play func(n int) (calls, text string)) *teamModel {
	r.t.Helper()
	model := &teamModel{asked: map[string][]modelRequest{}}
	model.play = func(who, _ string) (calls, text string) { return play(len(model.requests(who))) }
	srv := httptest.NewServer(model)
	r.t.Cleanup(srv.Close)
	writePricedProviderConfig(r.t, r.home, srv.URL)
	return model
}

// slowToEnd has the process that the session leaves stand still once the new one has started, as it may
// on a busy machine, until ends is called. there gets the id of the session.
func (r *fleetRig) slowToEnd() (launch func(ctx context.Context, row fleet.Session) error, there <-chan string, ends func()) {
	ids, over := make(chan string, 1), make(chan struct{})
	return func(ctx context.Context, row fleet.Session) error {
		err := r.launch(ctx, row)
		ids <- row.ID
		select {
		case <-over:
		case <-r.t.Context().Done():
		}
		return err
	}, ids, func() { close(over) }
}

// What the goal knew of its own work is not in the conversation, so it has to be taken along: else the
// model goes through it once more for nothing, the user is asked twice, and a limit is none.
func TestAGoalArrivesAsItLeft(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writePricedProviderConfig(t, home, "http://127.0.0.1:1/v1")
	a, err := newApp(cliOptions{HomeDir: home, CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if err := os.MkdirAll(a.Workspace.ProjectStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a.LLMRouter.CountFrom(llm.UsageSummary{TotalCostUSD: 1, HasCostUSD: true})
	for name, tc := range map[string]struct {
		leaves  func(g *goalLoop)
		arrived func(g *goalLoop) bool
	}{
		"the model goes through it once more": {
			func(g *goalLoop) { g.asked = true },
			func(g *goalLoop) bool {
				over, _ := g.lookAtAnswer("All of it holds.\n\n" + goalReached)
				return strings.HasPrefix(over, "reached")
			},
		},
		"its check may have the network": {
			func(g *goalLoop) { g.network = goalOnline },
			func(g *goalLoop) bool { return g.network == goalOnline },
		},
		"its money is used up": {
			func(g *goalLoop) { g.spent = -9 }, // more than the session had cost in the background
			func(*goalLoop) bool {
				client, _, err := a.LLMRouter.Main()
				if err == nil {
					_, err = client.StreamChat(t.Context(), llm.ChatRequest{}, nil)
				}
				return errors.Is(err, llm.ErrSpendCap)
			},
		},
		"its turn was cut": {
			func(g *goalLoop) { g.cut, g.turnCost = true, 0.5 },
			func(g *goalLoop) bool {
				g.turnBegins(t.Context())
				g.turnOver(1)
				return g.past[0].Cost == 0.5
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			goal := func() *goalLoop {
				return &goalLoop{pin: noPin, app: a, active: &activeSession{id: "one"}, sessionID: "one", ready: make(chan struct{}, 1)}
			}
			g, there := goal(), goal()
			g.args, g.goal = "usd=4 all is well", "all is well"
			tc.leaves(g)
			g.save("")
			if err := there.arrive(false, false, false, nil); err != nil || !tc.arrived(there) {
				t.Errorf("it arrives as %+v, %v", there, err)
			}
		})
	}
}

// The session did not start where it was to go, and the user went on with it in a terminal. The goal that
// they have stopped there began again with the next start.
func TestAGoalThatHasEndedSinceDoesNotArrive(t *testing.T) {
	t.Parallel()
	a := &app{LLMRouter: &llm.Router{}, Workspace: config.WorkspacePaths{ProjectStateDir: t.TempDir()}}
	g := &goalLoop{pin: noPin, app: a, active: &activeSession{id: "one"}, sessionID: "one", args: "all is well", ready: make(chan struct{}, 1)}
	g.save(goalStopped)
	if err := g.arrive(false, false, false, nil); err != nil || g.goal != "" {
		t.Errorf("it is at work again: %q, %v", g.goal, err)
	}
}

// What was changed meanwhile is told to the model at the end of the conversation, which looks like a turn
// that goes on by itself then. Nobody began the next one of the goal.
func TestAGoalGoesOnThereAfterTheUserHasChangedAFile(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	answers := make(chan struct{})
	model := r.plays(func(n int) (calls, text string) {
		switch n {
		case 1:
			return toolCallJSON(0, "read_file", map[string]any{"path": "a.txt"}), ""
		case 2:
			<-answers
		}
		return "", "It is done.\n\n" + goalReached
	})
	s := r.open()
	s.send("/goal x4 it is done\r")
	model.wait(t, "lead", 2)
	if err := os.WriteFile(filepath.Join(r.repo, "a.txt"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.send("/bg\r")
	waitForOutput(t, s.out, "queued: /bg")
	close(answers)
	s.ends()
	model.wait(t, "lead", 3)
}

// A goal that waits for its team waits there, too. It was told that the team had ended, and did the work
// of the members itself.
func TestAGoalWaitsForItsTeamThere(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	model, members := r.heldTeam()
	r.trusts()
	s := r.open()
	s.send("/swarm look at this\r")
	model.wait(t, "lead", 2)
	waitForPlain(t, s.out, "team: 2 of 2 working")
	s.send("/goal x3 both have looked\r")
	waitForPlain(t, s.out, "1 sub-agent is at work on it")
	s.send("/bg\r")
	s.ends()
	row := s.onlyRow()
	r.wait(row.ID, "at work for its team", func(row fleet.Session) bool { return strings.Contains(row.Summary, "swarm 0/2") })
	close(members)
	r.wait(row.ID, "the end of the goal", func(fleet.Session) bool { return r.goalOf(row).How != "" })
	for _, q := range model.requests("lead") {
		if strings.Contains(q.last, "what ran beside the conversation has ended") {
			t.Errorf("with both members at work the lead is told: %s", q.last)
		}
	}
}

// Only one process can have a team, so one that the user has paused is let go of before the next process
// starts. That one opened the session without it, and /swarm resume found no team.
func TestAPausedTeamMovesToo(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	model, members := r.heldTeam()
	defer close(members)
	r.trusts()
	launch, there, ends := r.slowToEnd()
	s := r.open(func(o *cliOptions) { o.LaunchSession = launch })
	s.send("/swarm look at this\r")
	model.wait(t, "lead", 2)
	waitForPlain(t, s.out, "team: 2 of 2 working")
	s.send("/swarm pause\r")
	waitForPlain(t, s.out, "the team is paused")
	s.send("/bg\r")
	id := <-there
	a := r.attach(id)
	waitForPlain(t, a.seen, "lead ends its turn")
	ends()
	s.ends()
	r.send(id, "/swarm resume")
	waitForPlain(t, a.seen, "the team goes on")
}

// What the user sends while the session moves is for the session, wherever it is by then: "/goal stop"
// ended the move that was over already, and the goal worked on.
func TestWhatIsSentDuringTheMoveArrives(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		begins, sends string
		there         fleet.State // what the session does there by then
		arrived       func(r *fleetRig, row fleet.Session) bool
	}{
		"a command in a turn": {"/goal x9 walk steps=9", "/goal stop", fleet.Working, func(r *fleetRig, row fleet.Session) bool { return r.goalOf(row).How == goalStopped }},
		"a message after it":  {"walk steps=1", "and then this", fleet.Completed, func(r *fleetRig, _ fleet.Session) bool { return len(r.model.requests("and then this")) > 0 }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			r.trusts()
			launch, there, ends := r.slowToEnd()
			interrupt := make(chan os.Signal, 1)
			s := r.open(func(o *cliOptions) {
				o.LaunchSession, o.InterruptCh, o.Interrupt = launch, interrupt, func() { interrupt <- os.Interrupt }
			})
			release := r.model.holdAnswers()
			s.send(tc.begins + "\r")
			r.waitAsked("walk")
			s.send("/bg\r")
			waitForOutput(t, s.out, "queued: /bg")
			if tc.there == fleet.Working {
				defer r.model.holdAnswers()()
			}
			release()
			id := <-there
			waitForPlain(t, r.attach(id).seen, "walk")
			r.waitState(id, tc.there)
			s.send(tc.sends + "\r")
			waitForPlain(t, s.out, "queued: "+tc.sends)
			ends()
			s.ends()
			r.wait(id, name+" that has arrived", func(row fleet.Session) bool { return tc.arrived(r, row) })
		})
	}
}

// A command behind /bg begins no turn, so what was at work has to go on without it: the turn that was cut,
// and the next one of the goal.
func TestBgWithACommandKeepsTheGoalGoing(t *testing.T) {
	t.Parallel()
	for name, goal := range map[string]string{"in a turn": "walk steps=3", "between two turns": "walk"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			r.trusts()
			s := r.open()
			release := r.model.holdAnswers()
			s.send("/goal x4 " + goal + "\r")
			r.waitAsked("walk")
			s.send("/bg /rename the walk\r")
			waitForOutput(t, s.out, "queued: /bg")
			release()
			s.ends()
			r.wait(s.onlyRow().ID, "the end of the goal", func(row fleet.Session) bool { return r.goalOf(row).How != "" })
		})
	}
}

// Who types a second /bg with an instruction, or /rc, wants that as well.
func TestASecondCommandToMoveCounts(t *testing.T) {
	t.Parallel()
	for second, counts := range map[string]func(r *fleetRig, id string) bool{
		"/bg and mind the docs": func(r *fleetRig, _ string) bool { return len(r.model.requests("and mind the docs")) > 0 },
		"/rc":                   func(r *fleetRig, id string) bool { return r.launchOf(id).Remote },
	} {
		t.Run(second, func(t *testing.T) {
			t.Parallel()
			r, _ := remoteRig(t)
			s := r.open()
			release := r.model.holdAnswers()
			s.send("walk steps=2\r")
			r.waitAsked("walk")
			s.send("/bg\r")
			waitForOutput(t, s.out, "queued: /bg")
			s.send(second + "\r")
			waitForPlain(t, s.out, "queued: "+second)
			release()
			s.ends()
			id := s.onlyRow().ID
			r.wait(id, "one that has heard of it", func(fleet.Session) bool { return counts(r, id) })
		})
	}
}

// Of what waits behind /bg only what is for the session goes along. A second /bg or /rc opened its panel
// once more there, and a command that the user runs themselves was sent to the model.
func TestOnlyWhatIsForTheSessionGoesAlong(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	s := r.open(func(o *cliOptions) { // nobody reads there what has arrived
		o.LaunchSession = func(ctx context.Context, row fleet.Session) error { return r.s.store.NotLaunched(ctx, row.ID) }
	})
	release := r.model.holdAnswers()
	s.send("walk steps=3\r")
	r.waitAsked("walk")
	s.send("/bg\r/bg\rand then this\r!echo hi\r")
	waitForPlain(t, s.out, "echo hi")
	release()
	s.ends()
	if got, err := r.s.store.Pending(t.Context(), s.onlyRow().ID); err != nil || !slices.Equal(got, []string{"and then this"}) {
		t.Errorf("there arrive %q, %v", got, err)
	}
	waitForPlain(t, s.out, "!echo hi has not run")
}

// Who presses ctrl+c while the session moves has it here as it was. What puts it back was broken off
// with the rest.
func TestCtrlCPutsBackWhatWasToMove(t *testing.T) {
	t.Parallel()
	broken := func(o *cliOptions) {
		interrupt := make(chan os.Signal, 1)
		o.InterruptCh = interrupt
		o.LaunchSession = func(ctx context.Context, _ fleet.Session) error {
			interrupt <- os.Interrupt
			<-ctx.Done()
			return ctx.Err()
		}
	}
	t.Run("a team", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, "")
		model, members := r.heldTeam()
		r.trusts()
		s := r.open(broken)
		s.send("/swarm look at this\r")
		model.wait(t, "lead", 2)
		waitForPlain(t, s.out, "team: 2 of 2 working")
		s.send("/bg\r")
		waitForPlain(t, s.out, "interrupted · type")
		if rows, err := r.s.store.List(t.Context()); err != nil || len(rows) > 0 {
			t.Errorf("there are sessions that did not start: %+v, %v", rows, err)
		}
		close(members)
		model.wait(t, "lead", 3) // the mail of the members wakes it
		s.send("\x04")
		s.ends()
	})
	t.Run("a conversation that was in the background before", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, "")
		row := r.stopped("begin")
		s := r.open(broken, func(o *cliOptions) { o.ResumeSession = row.SessionID })
		waitForOutput(t, s.out, "resumed session")
		release := r.model.holdAnswers()
		s.send("walk steps=3\r")
		r.waitAsked("walk")
		s.send("/bg\r")
		waitForOutput(t, s.out, "queued: /bg")
		release()
		waitForPlain(t, s.out, "interrupted · type")
		if n, err := r.s.store.Waiting(t.Context(), row.ID); n != 0 || err != nil || !openElsewhere(r.row(row.ID)) {
			t.Errorf("another process could go on with the turn: %d messages wait, %v; it is held here: %v", n, err, openElsewhere(r.row(row.ID)))
		}
		s.send("\x04")
		s.ends()
	})
}

// stopped is a session that has answered prompt in the background and has no process any more.
func (r *fleetRig) stopped(prompt string) fleet.Session {
	r.t.Helper()
	row := r.waitState(r.start(prompt), fleet.Completed)
	if _, err := r.s.stop(r.t.Context(), row); err != nil {
		r.t.Fatal(err)
	}
	return r.row(row.ID)
}

// The next start of a session does what its row says. After a move that had failed it opened the page to
// the phone, and went on with a goal that the user had stopped meanwhile.
func TestAMoveThatFailedChangesNoLaterStart(t *testing.T) {
	t.Parallel()
	r, _ := remoteRig(t)
	before := r.stopped("begin")
	s := r.open(func(o *cliOptions) {
		o.ResumeSession, o.PermissionMode = before.SessionID, "acceptEdits"
		o.LaunchSession = func(context.Context, fleet.Session) error { return errors.New("no more processes") }
	})
	waitForOutput(t, s.out, "resumed session")
	release := r.model.holdAnswers()
	s.send("/goal x4 walk steps=3\r")
	r.waitAsked("walk")
	s.send("/rc\r")
	waitForOutput(t, s.out, "queued: /rc")
	goesOn := r.model.holdAnswers() // so that the screen keeps what is said
	release()
	waitForOutput(t, s.out, "not moved: no more processes")
	if now := r.row(before.ID); string(now.Launch) != string(before.Launch) || now.Mode != before.Mode || now.State != before.State {
		t.Errorf("the next start was\n%s in %s, %s, and is\n%s in %s, %s", before.Launch, before.Mode, before.State, now.Launch, now.Mode, now.State)
	}
	goesOn()
	s.send("\x04")
	s.ends()
}

// The process that the session moves to is ended before it has begun, as when the computer goes down right
// after /bg. What waited for its time was listed as done then, and nobody went on with it.
func TestAMoveThatIsCutShortIsGoneOnWith(t *testing.T) {
	t.Parallel()
	for name, line := range map[string]string{"a goal": "/goal x9 WAKE me", "what the model waits for": "WAKE me"} {
		for _, again := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, there before %v", name, again), func(t *testing.T) {
				t.Parallel()
				r := newFleetRig(t, "")
				r.trusts()
				from := ""
				if again {
					from = r.stopped("begin").SessionID
				}
				s := r.open(func(o *cliOptions) {
					o.ResumeSession = from
					o.LaunchSession = func(context.Context, fleet.Session) error { return nil }
				})
				s.send(line + "\r")
				waitForPlain(t, s.out, "looks again at")
				s.send("/bg\r")
				s.ends()
				if row := s.onlyRow(); !row.CutOff {
					t.Errorf("it is %s: %s", row.State, row.Summary)
				}
				r.webOf().startCutOff(t.Context(), time.Now().Add(time.Minute), map[string]startTry{})
				r.wait(s.onlyRow().ID, "waiting on", func(row fleet.Session) bool {
					return row.Alive && row.State == fleet.Working && strings.HasPrefix(row.Summary, "looks again at ")
				})
			})
		}
	}
}

// "/goal stop" that is typed during a move which then fails is not kept waiting by the turn that was cut for
// it: that may take the night.
func TestGoalStopEndsTheGoalOfAMoveThatFailed(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	starts, fails := make(chan struct{}), make(chan struct{})
	interrupt := make(chan os.Signal, 1)
	s := r.open(func(o *cliOptions) {
		o.InterruptCh, o.Interrupt = interrupt, func() { interrupt <- os.Interrupt }
		o.LaunchSession = func(context.Context, fleet.Session) error {
			close(starts)
			<-fails
			return errors.New("no more processes")
		}
	})
	release := r.model.holdAnswers()
	s.send("/goal x4 walk steps=9\r")
	r.waitAsked("walk")
	s.send("/bg\r")
	waitForOutput(t, s.out, "queued: /bg")
	defer r.model.holdAnswers()() // the model never answers the rest of the turn
	release()
	<-starts
	s.send("/goal stop\r")
	waitForPlain(t, s.out, "queued: /goal stop")
	close(fails)
	waitForPlain(t, s.out, "goal stopped")
	s.send("\x04")
	s.ends()
}

// Spend and tokens used while a background session is resumed in a terminal count when
// it moves back, once and not twice, across several moves, and any tighter CLI limit holds.
func TestTerminalSpendAndTighterLimitsCarryBackToBackground(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("bg turn one", func(d *dispatch) { d.limits = fleet.Limits{CostUSD: 0.008, Steps: 50} })
	row := r.waitState(id, fleet.Completed)
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	// Resume in terminal, spend two more turns ($0.006; total $0.009 > $0.008), then move back.
	s := r.open(func(o *cliOptions) { o.ResumeSession, o.MaxSteps = row.SessionID, 12 })
	waitForOutput(t, s.out, "resumed session")
	s.send("term turn two\r")
	waitForOutput(t, s.out, "Did: term turn two")
	s.send("term turn three\r")
	waitForOutput(t, s.out, "Did: term turn three")
	s.send("/bg bg turn four\r")
	s.ends()
	now := r.waitState(id, fleet.NeedsInput)
	if now.Waiting != fleet.WaitLimit || !strings.Contains(now.Summary, "spent of $0.008") {
		t.Errorf("after moving back over budget: state=%s waiting=%s summary=%q", now.State, now.Waiting, now.Summary)
	}
	if now.Usage.Steps != 3 || now.Usage.InputTokens != 3*row.Usage.InputTokens || now.Limits.Steps != 12 {
		t.Errorf("usage=%+v limits=%+v; want 3 steps, %d input tokens, limit 12 steps", now.Usage, now.Limits, 3*row.Usage.InputTokens)
	}
	if n := len(r.model.requests("")); n != 3 {
		t.Errorf("%d requests sent, want 3 (4th turn must be blocked by budget)", n)
	}
}

// A failed move back restores usage and limits, so retrying /bg counts terminal spend once.
// Moving across multiple terminal/background round-trips accumulates every turn once, and
// unrelated turns before /resume stay out of the session's spend.
func TestTerminalSpendCountsOnceAcrossMovesAndFailedMoves(t *testing.T) {
	t.Parallel()
	t.Run("several moves and a failed move retry", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, "")
		id := r.start("turn 1", func(d *dispatch) { d.limits = fleet.Limits{CostUSD: 0.50, Steps: 20} })
		row := r.waitState(id, fleet.Completed)
		oneTurnCost := row.Usage.CostUSD
		if _, err := r.s.stop(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		// Move 1: terminal spends 1 turn, first /bg fails (rolls back), second /bg succeeds.
		failOnce := true
		s := r.open(func(o *cliOptions) {
			o.ResumeSession, o.MaxSteps, o.MaxBudgetUSD = row.SessionID, 15, 0.25
			o.LaunchSession = func(ctx context.Context, row fleet.Session) error {
				if failOnce {
					failOnce = false
					return errors.New("no more processes")
				}
				return r.launch(ctx, row)
			}
		})
		waitForOutput(t, s.out, "resumed session")
		s.send("turn 2\r")
		waitForOutput(t, s.out, "Did: turn 2")
		s.send("/bg\r")
		waitForOutput(t, s.out, "not moved: no more processes")
		if rolled := r.row(id); rolled.Usage.Steps != 1 || rolled.Limits.Steps != 20 || rolled.Limits.CostUSD != 0.50 {
			t.Fatalf("after failed move: usage=%+v limits=%+v; want rollback", rolled.Usage, rolled.Limits)
		}
		s.send("/bg turn 3\r")
		s.ends()
		row = r.wait(id, "turn 3 done", func(row fleet.Session) bool { return row.Summary == "Did: turn 3" })
		if row.Usage.Steps != 3 || row.Limits.Steps != 15 || row.Limits.CostUSD != 0.25 {
			t.Fatalf("after move 1 + bg turn 3: usage=%+v limits=%+v", row.Usage, row.Limits)
		}
		if _, err := r.s.stop(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		// Move 2: terminal has looser flags (must not loosen), runs 1 turn, moves back.
		s = r.open(func(o *cliOptions) { o.ResumeSession, o.MaxSteps, o.MaxBudgetUSD = row.SessionID, 99, 9.00 })
		waitForOutput(t, s.out, "resumed session")
		s.send("turn 4\r")
		waitForOutput(t, s.out, "Did: turn 4")
		s.send("/bg turn 5\r")
		s.ends()
		row = r.wait(id, "turn 5 done", func(row fleet.Session) bool { return row.Summary == "Did: turn 5" })
		if row.Usage.Steps != 5 || row.Limits.Steps != 15 || row.Limits.CostUSD != 0.25 {
			t.Errorf("after move 2 + bg turn 5: usage=%+v limits=%+v; want 5 steps and tighter limits 15/$0.25", row.Usage, row.Limits)
		}
		if wantCost := 5 * oneTurnCost; row.Usage.CostUSD < wantCost-1e-9 || row.Usage.CostUSD > wantCost+1e-9 {
			t.Errorf("cost = %v, want %v", row.Usage.CostUSD, wantCost)
		}
	})

	t.Run("turns in another conversation before /resume are not charged to the resumed session", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, "")
		row := r.stopped("bg one")
		s := r.open()
		s.send("unrelated\r")
		waitForOutput(t, s.out, "Did: unrelated")
		s.send("/resume " + row.SessionID + "\r")
		waitForOutput(t, s.out, "resumed session")
		s.send("term two\r")
		waitForOutput(t, s.out, "Did: term two")
		s.send("/bg\r")
		s.ends()
		now := r.wait(row.ID, "back in background", func(row fleet.Session) bool { return row.Alive && row.State == fleet.Completed })
		if now.Usage.Steps != 2 {
			t.Errorf("steps = %d, want 2 (1 bg + 1 after /resume, excluding unrelated turn)", now.Usage.Steps)
		}
	})
}

func TestTightenLimits(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		base      fleet.Limits
		steps     int
		budget    float64
		wantSteps int
		wantCost  float64
	}{
		"tightens both":         {fleet.Limits{Steps: 50, CostUSD: 2}, 10, 1, 10, 1},
		"keeps tighter old":     {fleet.Limits{Steps: 10, CostUSD: 1}, 50, 5, 10, 1},
		"sets on unlimited old": {fleet.Limits{}, 15, 0.5, 15, 0.5},
		"no flags keeps old":    {fleet.Limits{Steps: 20, CostUSD: 3}, 0, 0, 20, 3},
	} {
		got := tightenLimits(tc.base, tc.steps, tc.budget)
		if got.Steps != tc.wantSteps || got.CostUSD != tc.wantCost {
			t.Errorf("%s: got %+v, want steps=%d cost=%v", name, got, tc.wantSteps, tc.wantCost)
		}
	}
}
