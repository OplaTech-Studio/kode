package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// gone ends the process of a session at once, whatever it is at, and nobody has stopped it.
func (r *fleetRig) gone(id string) {
	r.t.Helper()
	r.wait(id, "without a process", func(row fleet.Session) bool {
		_ = fleet.AskToYield(r.t.Context(), row)
		return !row.Alive
	})
}

// opens has a process take the session again, as kode attach does.
func (r *fleetRig) opens(id string) {
	r.t.Helper()
	if _, err := r.s.run(r.t.Context(), id); err != nil {
		r.t.Fatal(err)
	}
}

// keeper writes what the sessions of the rig have left on the disk.
func (r *fleetRig) keeper() *app {
	r.t.Helper()
	a, err := newApp(cliOptions{HomeDir: r.home, CWD: r.repo})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = a.Close() })
	return a
}

// heard reports whether the model was sent text.
func (m *taskModel) heard(text string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.ContainsFunc(m.asks, func(a modelAsk) bool { return strings.Contains(strings.Join(a.users, "\n"), text) })
}

// A process was killed, or the computer was started again. Nobody watches a session in the
// background, so the next process goes on by itself with what was left.
func TestASessionGoesOnWithWhatItsProcessHasLeft(t *testing.T) {
	t.Parallel()
	const broke = "A turn before this broke off: HTTP 500"
	left := func(a *app, id string) { // all of it
		a.keep(keptTurn, id, ui.ContextBlock("goal_status", broke))
		a.keep(keptWake, id, savedWake{Why: "the build", Due: time.Now().Add(-time.Hour)})
		a.keep(keptGoal, id, savedGoal{Args: "x3 name every flag", Turns: 1})
	}
	for name, tc := range map[string]struct {
		was  fleet.Report
		left func(a *app, id string)
		says string      // what the model is told, "" for nothing
		then fleet.State // what it is then
	}{
		"a turn that was to be tried again": {fleet.Report{State: fleet.Working, Summary: "goes on at 03:04: HTTP 500"},
			func(a *app, id string) { a.keep(keptTurn, id, ui.ContextBlock("goal_status", broke)) }, broke, ""},
		"a time that has passed": {fleet.Report{State: fleet.Working, Summary: "looks again at 03:04: the build"},
			func(a *app, id string) {
				a.keep(keptWake, id, savedWake{Why: "the build", Due: time.Now().Add(-time.Hour)})
			}, "You wait for: the build", ""},
		"a goal between two turns": {fleet.Report{State: fleet.Working, Summary: "goal 2/3: Did: begin"},
			func(a *app, id string) { a.keep(keptGoal, id, savedGoal{Args: "x3 name every flag", Turns: 1}) }, "Another process of kode has this session now", ""},
		"a command beside the conversation": {fleet.Report{State: fleet.Working, Summary: "at work: bg_1 make all"},
			func(*app, string) {}, "This is what the session was at: at work: bg_1 make all. See what came of it", ""},
		"a question beside the conversation": {fleet.Report{State: fleet.NeedsInput, Waiting: fleet.WaitPermission, Summary: asksForPermission + "Bash(go test ./...)"}, // of the check of its goal
			func(a *app, id string) { a.keep(keptGoal, id, savedGoal{Args: "x3 name every flag", Turns: 1}) }, "Another process of kode has this session now", ""},
		"a goal whose money is gone": {fleet.Report{State: fleet.Working, Summary: "goal 2: 1 sub-agent is at work on it"},
			func(a *app, id string) { a.keep(keptGoal, id, savedGoal{Args: "usd=1 name every flag", Spent: 1.5}) }, "", fleet.NeedsInput},
		"what the user has stopped": {fleet.Report{State: fleet.Stopped, Summary: "stopped by you"}, left, "", fleet.Stopped},
		"nothing":                   {fleet.Report{State: fleet.Working, InTurn: true, Summary: "Thinking"}, func(*app, string) {}, "", fleet.Completed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			id := r.start("begin")
			row := r.waitState(id, fleet.Completed)
			r.gone(id)
			tc.was.Usage = row.Usage
			if err := r.s.store.Publish(t.Context(), id, tc.was); err != nil {
				t.Fatal(err)
			}
			a := r.keeper()
			tc.left(a, row.SessionID)
			if tc.says != "" && !r.row(id).CutOff {
				t.Error("nobody goes on with it until it is opened")
			}
			r.opens(id)
			if tc.says != "" {
				r.wait(id, "going on", func(fleet.Session) bool { return r.model.heard(tc.says) })
				return
			}
			r.waitState(id, tc.then)
			r.send(id, "and now")
			r.wait(id, "done", func(row fleet.Session) bool { return r.model.heard("and now") && row.State == fleet.Completed })
			if n := len(r.model.requests("")); n != 2 || r.model.heard("name every flag") || r.model.heard("the build") || r.model.heard(broke) {
				t.Errorf("it went on, with %d requests", n)
			}
			if goal, err := a.loadGoal(row.SessionID); tc.was.State == fleet.Stopped && (err != nil || goal.How != goalStopped || a.kept(keptWake, row.SessionID, new(savedWake)) || a.kept(keptTurn, row.SessionID, new(string))) {
				t.Errorf("the next time it would go on: the goal is %q, %v", goal.How, err)
			}
		})
	}
}

// Whoever opens a session whose turn was cut off needs to say nothing: the turn goes on.
func TestATurnThatWasCutOffGoesOnWhenTheSessionIsOpened(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("walk steps=2")
	r.waitAsked("walk")
	r.gone(id)
	release()
	r.opens(id)
	r.waitState(id, fleet.Completed)
	asks := r.model.requests("walk")
	if last := asks[len(asks)-1]; last.results != 2 || len(last.users) != 1 {
		t.Errorf("%d results and the messages %q", last.results, last.users)
	}
}

// The model has started something in the background and is at something else when the process ends,
// or when its session moves. It must not wait for what nobody runs any more.
func TestTheModelHearsWhatEndedWithTheProcess(t *testing.T) {
	t.Parallel()
	const ended = "nothing comes of it any more:\ntask-1 dig deep\n"
	plan := func(o *cliOptions) { o.PermissionMode = "plan" } // where a sub-agent needs no worktree
	t.Run("in the middle of a turn", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, "")
		id := r.start("DELEGATE it", func(d *dispatch) { plan(&d.opts) })
		r.wait(id, "at work beside", func(row fleet.Session) bool { return strings.HasPrefix(row.Summary, "at work: task-1") })
		release := r.model.holdAnswers()
		r.send(id, "walk steps=2")
		r.waitAsked("walk")
		r.gone(id)
		release()
		r.opens(id)
		r.waitState(id, fleet.Completed)
		asks := r.model.requests("walk")
		if last := asks[len(asks)-1]; last.results != 2 || len(last.users) != 2 || !strings.Contains(last.users[1], ended) {
			t.Errorf("%d results and the messages %q", last.results, last.users)
		}
	})
	t.Run("when the session moves", func(t *testing.T) {
		t.Parallel()
		r := newFleetRig(t, "")
		r.trusts()
		s := r.open(plan)
		s.send("DELEGATE it\r")
		waitForOutput(t, s.out, "Did: DELEGATE it")
		s.send("/bg and now look\r")
		waitForOutput(t, s.out, "Stop it and move the session?")
		s.answer("1", "goes on in the background as")
		s.ends()
		r.waitAsked("and now look")
		if ask := r.model.requests("and now look")[0]; !strings.Contains(ask.task, ended) {
			t.Errorf("the model got %q", ask.users)
		}
	})
}

// A loop has hours between its runs, and nobody is there to begin it again. What was due while the
// process was gone comes once, and the next one after the whole interval.
func TestALoopGoesOnWithItsSession(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	a := r.keeper()
	asked := func() int { return len(r.model.requests("check it")) }
	waits := func(id, at string) fleet.Session {
		t.Helper()
		return r.wait(id, at, func(row fleet.Session) bool {
			return row.State == fleet.Working && !row.InTurn && strings.HasPrefix(row.Summary, at)
		})
	}
	id := r.start("/loop 1h x3 check it")
	row := waits(id, "loop 1/3, next ")
	r.gone(id)
	var kept map[string]any
	if !a.kept("loop", row.SessionID, &kept) {
		t.Fatal("nothing of it is kept")
	}
	kept["next"] = time.Now().Add(-5 * time.Hour)
	a.keep("loop", row.SessionID, kept)
	r.opens(id)
	waits(id, "loop 2/3, next ")
	r.gone(id)
	r.opens(id)
	waits(id, "loop 2/3, next ")
	if n := asked(); n != 2 {
		t.Errorf("%d runs, want the first and one for all that were missed", n)
	}
	if _, err := r.s.stop(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
	r.opens(id)
	r.send(id, "and now")
	r.wait(id, "done", func(row fleet.Session) bool { return r.model.heard("and now") && row.State == fleet.Completed })
	if a.kept("loop", row.SessionID, &kept) || asked() != 2 {
		t.Errorf("it goes on although the user has stopped the session: %d runs", asked())
	}
}

// Who opens the conversation in a terminal is told of its loop and begins it again themselves. When
// the session moves, the loop goes along without a question.
func TestALoopIsTakenUpInATerminalAndMoves(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	const left = "its loop was not over: /loop resume goes on with it"
	leaves := func(s *leavingSession) {
		s.send("\x04")
		s.ends()
	}
	latest := func(o *cliOptions) { o.ResumeSession = "latest" }
	s := r.open()
	s.send("/loop 1h x3 check it\r")
	waitForPlain(t, s.out, "loop 1/3, next ")
	leaves(s)
	s = r.open(latest)
	waitForPlain(t, s.out, left)
	s.send("/loop\r")
	waitForPlain(t, s.out, "no loop is running")
	s.send("/loop resume\r")
	waitForPlain(t, s.out, "run 2 of 3 is next, every 1h: check it")
	s.send("/bg\r")
	s.ends()
	if strings.Contains(s.out.String(), "and move the session?") {
		t.Error("it asks whether to stop the loop")
	}
	id := s.onlyRow().ID
	r.wait(id, "waiting", func(row fleet.Session) bool {
		return row.State == fleet.Working && strings.HasPrefix(row.Summary, "loop 1/3, next ")
	})
	if n := len(r.model.requests("check it")); n != 1 {
		t.Errorf("%d runs before the next one is due", n)
	}
	r.gone(id)
	s = r.open(latest)
	waitForPlain(t, s.out, left)
	s.send("/loop resume\r")
	waitForPlain(t, s.out, "run 2 of 3 is next")
	s.send("/loop stop\r")
	waitForPlain(t, s.out, "loop stopped after 1 of 3 runs")
	leaves(s)
	s = r.open(latest)
	waitForPlain(t, s.out, "resumed session")
	s.send("/loop resume\r")
	waitForPlain(t, s.out, "no loop to go on with")
	leaves(s)
	if strings.Contains(plainOutput(s.out.String()), left) {
		t.Error("the user has stopped it, and is told that it goes on")
	}
}

// The members of a team wait for the user after a restart, as who opens the session in a terminal
// may want something else first. In the background they work on, unless the user has paused them.
func TestATeamGoesOnWithItsSession(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	hold := make(chan struct{})
	model := &teamModel{asked: map[string][]modelRequest{}, play: func(who, _ string) (calls, text string) {
		if who != "lead" {
			<-hold
		}
		return "", ""
	}}
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(hold) })
	writePricedProviderConfig(t, r.home, srv.URL)
	id := r.start("/swarm look at this")
	atWork := func(row fleet.Session) bool { return strings.Contains(row.Summary, "swarm 0/2 · ") }
	r.wait(id, "at work for its team", atWork)
	r.gone(id)
	before := len(model.requests("one"))
	r.opens(id)
	r.wait(id, "at work for its team again", func(row fleet.Session) bool { return len(model.requests("one")) > before && atWork(row) })

	r.send(id, "/swarm pause")
	a := r.keeper()
	r.wait(id, "paused", func(row fleet.Session) bool {
		var teams movingTeams
		return a.kept(keptTeams, row.SessionID, &teams) && !teams.Swarm && !row.InTurn && row.State != fleet.Working
	})
	r.gone(id)
	if err := r.s.store.Publish(t.Context(), id, fleet.Report{State: fleet.Working, InTurn: true, Summary: "Thinking"}); err != nil { // killed in a turn of the lead
		t.Fatal(err)
	}
	before = len(model.requests("one"))
	r.opens(id)
	r.wait(id, "at rest", func(row fleet.Session) bool { return !row.InTurn && row.State != fleet.Working })
	if after := len(model.requests("one")); after != before {
		t.Errorf("%d requests of a member that the user has paused", after-before)
	}
}

// The signal of a shutdown ends a goal as little as a power cut. Stopping the session does.
func TestAGoalOutlivesTheEndOfKode(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	a := r.keeper()
	goal := func(row fleet.Session) string {
		t.Helper()
		g, err := a.loadGoal(row.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		return g.How
	}
	launch := r.s.launch
	ctx, shutdown := context.WithCancel(t.Context())
	r.s.launch = func(_ context.Context, row fleet.Session) error {
		if err := r.s.store.Launched(t.Context(), row.ID); err != nil {
			return err
		}
		r.running.Go(func() { _ = runBackgroundSession(ctx, r.home, row.ID, nil, io.Discard) })
		return nil
	}
	release := r.model.holdAnswers()
	id := r.start("/goal name every flag")
	r.waitAsked("name every flag")
	row := r.row(id)
	shutdown()
	r.wait(id, "without a process", func(row fleet.Session) bool { return !row.Alive })
	if how := goal(row); how != "" {
		t.Errorf("the goal is %s", how)
	}
	release()
	r.s.launch = launch
	before := len(r.model.requests("name every flag"))
	r.opens(id)
	r.wait(id, "at its goal", func(fleet.Session) bool { return len(r.model.requests("name every flag")) > before })
	if _, err := r.s.stop(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
	if how := goal(row); how != goalStopped {
		t.Errorf("after kode stop the goal is %q", how)
	}
}

// The user has stopped a session, opened it in a terminal and worked on there. What holds when it
// moves back is how it stands now, and not that it was stopped.
func TestAStoppedSessionThatMovesAgainWaitsOn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	row := r.waitState(id, fleet.Completed)
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	s := r.open(func(o *cliOptions) { o.ResumeSession = row.SessionID })
	s.send("WAKE me\r")
	waitForOutput(t, s.out, "Did: WAKE me")
	s.send("/bg\r")
	s.ends()
	r.wait(id, "waiting", func(row fleet.Session) bool {
		return row.Alive && row.State == fleet.Working && strings.HasPrefix(row.Summary, "looks again at ")
	})
}

// A process that is killed in a turn has no last word. What the goal has used until then counts, and
// one that waits for a time does so again.
func TestAGoalIsTakenUpWhereItWas(t *testing.T) {
	t.Parallel()
	a := &app{LLMRouter: pricedTestRouter(t), Workspace: config.WorkspacePaths{ProjectStateDir: t.TempDir()}}
	goal := func() *goalLoop {
		return &goalLoop{pin: noPin, app: a, active: &activeSession{id: "one"}, sessionID: "one", terminal: true, ready: make(chan struct{}, 1), say: func(string) { /* nobody listens */ }}
	}
	g := goal()
	g.args, g.goal, g.turns, g.spent, g.asked, g.same = "x9 usd=4 all is well", "all is well", 7, -1.5, true, 2
	g.began, g.turnBegan, g.turnCost = time.Now().Add(-time.Hour), time.Now().Add(-time.Minute), -0.5
	if g.inTurn(); g.cut {
		t.Error("the turn of this process counts as cut")
	}
	g = goal()
	if err := g.arrive(true, false, true, nil); err != nil {
		t.Fatal(err)
	}
	g.turnBegins(t.Context())
	if g.turns != 7 || g.spent != -1.5 || !g.asked || g.same != 2 || g.turnCost != -0.5 || time.Since(g.turnBegan) < time.Minute || time.Since(g.began) < time.Hour || g.next != "" || *a.loopStatus.Load() != "goal, turn 8 of 9" {
		t.Errorf("it goes on as %+v, %s", g, *a.loopStatus.Load())
	}
	a.sessionID, a.pace = func() string { return "one" }, &pace{now: time.Now}
	a.later = newLaterWake(a, a.pace)
	a.keep(keptWake, "one", savedWake{Why: "the build", Due: time.Now().Add(time.Hour)})
	a.later.takeUp(t.Context(), "one")
	g = goal()
	if err := g.arrive(false, true, true, nil); err != nil {
		t.Fatal(err)
	}
	if line, ok := g.Take(); ok {
		t.Errorf("it does not wait: %+v", line)
	}
	a.later.drop()
	if _, ok := g.Take(); !ok {
		t.Error("nothing is waited for, and it stands still")
	}
}

// Who opens a conversation in their terminal is told what was not over.
func TestWhoOpensAConversationHearsWhatWasNotOver(t *testing.T) {
	t.Parallel()
	a := newMemoryTestApp(t, "")
	if err := os.MkdirAll(a.Workspace.ProjectStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := func(text string) []llm.Message { return []llm.Message{{Role: llm.RoleUser, Content: text}} }
	answered := append(user("look"), llm.Message{Role: llm.RoleAssistant, Content: "I see\n\n" + agent.InterruptedNote})
	const cut = "its last turn was cut off"
	for name, tc := range map[string]struct {
		id      string
		history []llm.Message
		want    string
	}{
		"nothing":                       {"a", nil, ""},
		"an answer":                     {"a", answered, ""},
		"a message without an answer":   {"a", user("look"), cut},
		"a step without an answer":      {"a", append(user("look"), llm.Message{Role: llm.RoleTool, Content: "a.txt"}), cut},
		"news that began a turn":        {"a", user(ui.ContextBlock("background_task", "bg_1 ended") + "\n\n" + ui.ContextBlock("from_kode", nobodyTyped)), cut},
		"a command of theirs":           {"a", user("<bash-input>ls</bash-input>\n<bash-stdout>a.txt</bash-stdout>\n<bash-stderr></bash-stderr>"), ""},
		"a note for the next message":   {"a", user(ui.ContextBlock("memory_note", "pinned")), ""},
		"a turn that was to go on":      {"broke", answered, cut},
		"a goal":                        {"goal", user("look"), "its goal was not reached: /goal resume"},
		"a turn in another terminal":    {"elsewhere", user("look"), ""},
		"the same, once that has ended": {"b", user("look"), cut},
	} {
		switch tc.id {
		case "broke":
			a.keep(keptTurn, tc.id, "it broke off")
		case "goal":
			a.keep(keptGoal, tc.id, savedGoal{Args: "all is well"})
		case "elsewhere":
			other := &app{Workspace: a.Workspace}
			other.markOpen(tc.id)
			defer other.markOpen("")
		}
		if got := a.leftOpen(tc.id, tc.history); !strings.HasPrefix(got, tc.want) || tc.want == "" && got != "" {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// The terminal is closed in the middle of a turn. The conversation is there again, and the next
// message goes on from the last step.
func TestATerminalThatIsClosedLeavesItsTurnToBeTakenUp(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	ctx, hangUp := context.WithCancel(t.Context())
	in, typed := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runApp(ctx, cliOptions{HomeDir: r.home, CWD: r.repo, Terminal: smallTTY{100, 30}, OutputTerminal: true}, in, &lockedTestBuf{}, io.Discard)
	}()
	if _, err := io.WriteString(typed, "look at it\r"); err != nil {
		t.Fatal(err)
	}
	r.waitAsked("look at it")
	hangUp()
	if err := <-done; err != nil {
		t.Error(err)
	}
	release()
	s := r.open(func(o *cliOptions) { o.ResumeSession = "latest" })
	waitForPlain(t, s.out, "its last turn was cut off: your next message takes it up again")
	s.send("go on\r")
	r.waitAsked("go on")
	if asks := r.model.requests("go on"); strings.Contains(strings.Join(asks[0].users, ""), agent.InterruptedNote) || !strings.Contains(strings.Join(asks[0].users, "\n"), "look at it") {
		t.Errorf("the model was sent %q", asks[0].users)
	}
	waitForOutput(t, s.out, "Did: ")
	s.send("\x04")
	s.ends()
}

// Whoever opens a session whose process was killed in their terminal is told how it goes on, and says so
// themselves. kode web started it again behind them once they had left, with a goal that they had ended.
func TestWhatATerminalHasOpenedSinceDoesNotGoOnByItself(t *testing.T) {
	t.Parallel()
	for name, types := range map[string]string{"they end the goal": "/goal stop\r", "they only look": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			release := r.model.holdAnswers()
			id := r.start("/goal x5 walk steps=3")
			r.waitAsked("walk")
			r.gone(id)
			release()
			s := r.open(func(o *cliOptions) { o.ResumeSession = r.row(id).SessionID })
			waitForOutput(t, s.out, "its goal was not reached")
			if types != "" {
				s.send(types)
				waitForOutput(t, s.out, "dropped")
			}
			s.send("\x04")
			s.ends()
			r.webOf().startCutOff(t.Context(), time.Now().Add(time.Minute), map[string]startTry{})
			if row := r.row(id); row.Alive || row.CutOff || row.State != fleet.Stopped {
				t.Errorf("it is %s, with a process %v, cut off %v: %s", row.State, row.Alive, row.CutOff, row.Summary)
			}
		})
	}
}

// A team at rest is there again with the next process of its session, for the answer of the user. One that
// they have had in a terminal since waits as they left it there.
func TestATeamWaitsAsItWasLeftInATerminal(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	row := r.waitState(r.start("begin"), fleet.Completed)
	r.gone(row.ID)
	a := r.keeper()
	a.keep(keptTeams, row.SessionID, movingTeams{Swarm: true})
	s := r.open(func(o *cliOptions) { o.ResumeSession = row.SessionID })
	waitForOutput(t, s.out, "resumed session")
	s.send("\x04")
	s.ends()
	if a.kept(keptTeams, row.SessionID, new(movingTeams)) {
		t.Error("the next process has the team go on, whatever they have done with it")
	}
}

// A terminal is closed with a goal at work, and the conversation goes on in the background with a message
// about something else. The goal began again there with the next process, and so did a loop.
func TestAGoalThatATerminalHasLeftDoesNotBeginAgain(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	row := r.waitState(r.start("begin"), fleet.Completed)
	r.gone(row.ID)
	a := r.keeper()
	a.keep(keptGoal, row.SessionID, savedGoal{Args: "x5 name every flag", Turns: 1})
	a.keep(keptLoop, row.SessionID, savedLoop{Prompt: "look again", Every: time.Minute, Runs: 5})
	r.model.holdAnswers()
	r.send(row.ID, "only this")
	r.waitAsked("only this")
	if goal := r.goalOf(row); goal.Args == "" || goal.How != goalStopped {
		t.Errorf("the goal that the next process finds is %+v", goal)
	}
	if loop, ok := a.loadLoop(row.SessionID); !ok || !loop.Left {
		t.Errorf("the loop that it finds is %+v, %v", loop, ok)
	}
}

// The user ends a session that has just moved, before its process has opened the conversation. What it
// was to bring along stood in its row, and the goal went on with the next start.
func TestAGoalThatIsStoppedOnItsWayDoesNotArrive(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	s := r.open(func(o *cliOptions) { o.LaunchSession = func(context.Context, fleet.Session) error { return nil } }) // it ends at once
	release := r.model.holdAnswers()
	s.send("/goal x5 walk steps=3\r")
	r.waitAsked("walk")
	s.send("/bg\r")
	waitForOutput(t, s.out, "queued: /bg")
	release()
	s.ends()
	row := s.onlyRow()
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	r.opens(row.ID)
	r.waitState(row.ID, fleet.Completed)
	if how := r.goalOf(row).How; how != goalStopped {
		t.Errorf("the goal is %q", how)
	}
}

// A background goal killed while its check runs keeps the turn and its spend on disk,
// does not widen its usd= limit on restart, and runs the check before paying for another turn.
func TestAGoalEndedDuringItsCheckRunsTheCheckAndKeepsItsLimit(t *testing.T) {
	t.Parallel()
	const checkCmd = `test -f ok && exit 0; test -f fail && exit 1; sleep 30`
	for name, tc := range map[string]struct {
		args    string
		marker  string
		state   fleet.State
		summary string
		asks    int
	}{
		"check passes on restart": {
			args: `x2 usd=0.005 check="` + checkCmd + `" name every flag`, marker: "ok",
			state: fleet.Completed, summary: "goal reached", asks: 1,
		},
		"check fails and usd already spent": {
			args: `x2 usd=0.002 check="` + checkCmd + `" name every flag`, marker: "fail",
			state: fleet.NeedsInput, summary: "limit of $0.002 is used up", asks: 1,
		},
		"check fails and limit is not widened": {
			args: `x3 usd=0.005 check="` + checkCmd + `" name every flag`, marker: "fail",
			state: fleet.NeedsInput, summary: "limit of $0.005 is used up", asks: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			id := r.start("/goal " + tc.args)
			row := r.wait(id, "checking", func(row fleet.Session) bool { return strings.Contains(row.Summary, "kode checks it:") })
			r.gone(id)
			if goal := r.goalOf(row); goal.Turns != 1 || goal.Spent <= 0 || !goal.Checking {
				t.Fatalf("saved during check: %+v; want turn 1, positive spend and Checking", goal)
			}
			if err := os.WriteFile(filepath.Join(row.CWD, tc.marker), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			r.opens(id)
			row = r.wait(id, tc.summary, func(row fleet.Session) bool {
				return row.State == tc.state && strings.Contains(row.Summary, tc.summary)
			})
			if n := len(r.model.requests("")); n != tc.asks {
				t.Errorf("%d model requests, want %d (summary: %q)", n, tc.asks, row.Summary)
			}
		})
	}
}

// A process killed after saving the turn's answer and before turnEnded saves Checking —
// or a goal saved by an older kode while its check ran — counts the turn, keeps the
// spend limit from widening, and runs the check instead of paying for another turn.
func TestAGoalKilledBeforeCheckSaveOrFromOlderKode(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		raw     string // JSON of goal-<id>.json on disk
		cost    float64
		state   fleet.State
		summary string
	}{
		"killed before turnEnded with session_cost delta": {
			raw:   `{"args":"x2 usd=0.002 check=\"false\" name every flag","turns":0,"spent":0,"seen":true,"cut":true,"session_cost":0.003}`,
			cost:  0.006, // $0.003 pre-goal + $0.003 spent in turn 1
			state: fleet.NeedsInput, summary: "limit of $0.002 is used up",
		},
		"killed before turnEnded and check passes": {
			raw:   `{"args":"x2 usd=0.002 check=\"true\" name every flag","turns":0,"spent":0,"seen":true,"cut":true,"session_cost":0.003}`,
			cost:  0.006,
			state: fleet.Completed, summary: "goal reached",
		},
		"saved by an older kode during check and over budget": {
			raw:   `{"args":"x2 usd=0.002 check=\"false\" name every flag","turns":0,"spent":0,"seen":true,"cut":true}`,
			cost:  0.003,
			state: fleet.NeedsInput, summary: "limit of $0.002 is used up",
		},
		"saved by an older kode during check and check passes": {
			raw:   `{"args":"x2 usd=0.002 check=\"true\" name every flag","turns":0,"spent":0,"seen":true,"cut":true}`,
			cost:  0.003,
			state: fleet.Completed, summary: "goal reached",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			id := r.start("begin")
			row := r.waitState(id, fleet.Completed)
			r.gone(id)
			used := row.Usage
			used.CostUSD, used.HasCost = tc.cost, true
			if err := r.s.store.Publish(t.Context(), id, fleet.Report{State: fleet.Working, Summary: "goal, turn 1 of 2", Usage: used}); err != nil {
				t.Fatal(err)
			}
			a := r.keeper()
			if err := os.WriteFile(a.keptFile(keptGoal, row.SessionID), []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			r.opens(id)
			row = r.wait(id, tc.summary, func(row fleet.Session) bool {
				return row.State == tc.state && strings.Contains(row.Summary, tc.summary)
			})
			if n := len(r.model.requests("")); n != 1 {
				t.Errorf("%d model requests, want 1 (only the initial turn)", n)
			}
		})
	}
}

// Stopping a restarted goal while its check is queued counts the finished turn once.
func TestStoppingARestartedCheckingGoalCountsTurnOnce(t *testing.T) {
	t.Parallel()
	a := &app{LLMRouter: pricedTestRouter(t), Workspace: config.WorkspacePaths{ProjectStateDir: t.TempDir()}}
	g := &goalLoop{pin: noPin, app: a, active: &activeSession{id: "one"}, sessionID: "one", ready: make(chan struct{}, 1), say: func(string) { /* nobody listens */ }}
	a.keep(keptGoal, "one", savedGoal{Args: `x3 check="true" work`, Turns: 1, Spent: 0.2, Checking: true, Seen: true})
	if err := g.arrive(false, false, true, nil); err != nil {
		t.Fatal(err)
	}
	if !g.checking {
		t.Fatal("expected goal to arrive in checking state")
	}
	if got := g.stop(); !strings.HasPrefix(got, "goal stopped · 1 turn in ") {
		t.Errorf("stop said %q, want 1 turn", got)
	}
}

// Stopping a restarting session while its new process has the lease but has not
// yet published its socket must wait for Up instead of failing with ErrNotRunning
// and falling back to signals.
func TestStopWaitsForRestartingSessionSocketBeforeAsking(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "home")
	s := newSupervisor(home)
	s.patience = 200 * time.Millisecond
	s.kill = func(pid int, sig syscall.Signal) error {
		t.Errorf("unexpected signal %v to process %d", sig, pid)
		return nil
	}
	t.Cleanup(s.Close)

	ctx := t.Context()
	if err := s.store.Create(ctx, fleet.Session{
		ID: "a1", SessionID: "tr-a1", Name: "restarting", Prompt: "work",
		State: fleet.Working, Mode: "default", Launch: json.RawMessage(`{}`),
	}, nil); err != nil {
		t.Fatal(err)
	}
	self, err := procgroup.Inspect(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.store.Hold(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.Up(ctx, "a1", fleet.Process{PID: os.Getpid(), Birth: self.Started, Socket: "old", Key: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Down(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	first()

	if err := s.store.Launched(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	unlock, err := config.TryLockDir(s.store.Dir("a1"))
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	var releaseOnce = make(chan struct{}, 1)
	releaseLease := func() {
		select {
		case releaseOnce <- struct{}{}:
			unlock()
		default:
		}
	}
	t.Cleanup(releaseLease)

	term := fleet.NewTerminal()
	t.Cleanup(term.Close)
	host, err := fleet.Listen(ctx, s.store.Dir("a1"), term, fleet.HostEvents{
		Stop: func() {
			close(stopped)
			releaseLease()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Close)
	go host.Serve()

	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = s.store.Up(ctx, "a1", fleet.Process{PID: os.Getpid(), Birth: self.Started, Socket: host.Path, Key: host.Key})
	}()

	row, err := s.store.Find(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.stop(ctx, row); err != nil {
		t.Fatalf("stop failed while restarting session had no socket yet: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("host did not receive AskToStop")
	}
}
