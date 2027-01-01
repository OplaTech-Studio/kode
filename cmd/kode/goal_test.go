package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestParseGoal(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]goalLoop{
		"all tests pass": {goal: "all tests pass", most: defaultGoalTurns},
		`check="go test ./..." x5 usd=1.5 all tests pass`: {goal: "all tests pass", check: "go test ./...", most: 5, usd: 1.5},
		`x3 check="grep -q \"ok\" out" it says ok`:        {goal: "it says ok", check: `grep -q "ok" out`, most: 3},
		"x is five": {goal: "x is five", most: defaultGoalTurns},
	} {
		got, err := parseGoal(in)
		if err != nil || got.goal != want.goal || got.check != want.check || got.most != want.most || got.usd != want.usd {
			t.Errorf("%q: %q check %q x%d usd %v, %v", in, got.goal, got.check, got.most, got.usd, err)
		}
	}
	for _, in := range []string{"", `check="true"`, "x0 something", "x9999 something", "usd=0 something", `check="" something`, "x1 something"} {
		if _, err := parseGoal(in); err == nil {
			t.Errorf("%q is a goal", in)
		}
	}
}

// goalServer is a model that gives one answer after the other, the last one again
// and again, and notes what it was asked.
func goalServer(t *testing.T, answers ...string) (url string, asked func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		got = append(got, body.Messages[len(body.Messages)-1].Content)
		answer := answers[min(len(got), len(answers))-1]
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range sseAnswerFrames(answer) {
			_, _ = io.WriteString(w, frame+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

var noPin = func(*ui.GoalState) { /* nobody looks */ }

func TestAGoalGoesOnUntilTheModelHasShownIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answers []string
		ends    string
		turns   int
	}{
		"reached":              {[]string{"I did it. GOAL REACHED", "I looked again.\n\n**GOAL REACHED**"}, "goal reached, as the model has shown · 2 turns", 2},
		"it cannot be reached": {[]string{"done", "GOAL NOT REACHED: the key is missing"}, "goal not reached: the key is missing · 2 turns", 2},
		"it only talks":        {[]string{"I will do it"}, "goal given up: the model only answered and did nothing in 3 turns in a row · 3 turns", 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			url, asked := goalServer(t, tc.answers...)
			homeDir, repoDir := newTUITestRepo(t, url, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
			send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
			send("/goal the docs name every flag\r")
			waitForOutput(t, out, "shift+tab to auto lets it go on alone") // as a session starts in default mode
			waitForOutput(t, out, tc.ends)
			waitForOutput(t, out, fmt.Sprintf("goal · turn 2 of %d: the model goes through it once more before it counts", defaultGoalTurns))
			send("/goal\r")
			waitForOutput(t, out, "there is no goal now, this was the last one")
			waitForOutput(t, out, "answered, but not looked through again yet") // of the first turn
			end()
			got := asked()
			if len(got) != tc.turns {
				t.Fatalf("%d turns, want %d: %q", len(got), tc.turns, got)
			}
			if !strings.Contains(got[0], "<goal>\nthe docs name every flag\n</goal>") || !strings.Contains(got[1], "Go through the goal once more") {
				t.Errorf("the model was sent %q", got[:2])
			}
		})
	}
}

// An answer that goes round in circles is cut off, with no word of the provider on what it
// has cost. A goal with a budget goes on after it, and still ends when the budget is spent.
func TestAGoalWithABudgetOutlivesAnAnswerInCircles(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	srv := newFakeSSEServer(t, func(turn, _ int) []string {
		asked.Add(1)
		if turn == 1 {
			return slices.Repeat([]string{`data: {"choices":[{"delta":{"content":"I will do it now. "}}]}`}, 600)
		}
		return sseAnswerFrames("I looked at it.\n\nGOAL REACHED")
	})
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "    pricing: {input_per_1m: 1, output_per_1m: 1}\nui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("/goal usd=5 the docs name every flag\r")
	waitForOutput(t, out, "goal reached, as the model has shown")
	send("/goal usd=0.000001 the docs name every command\r")
	waitForOutput(t, out, "its limit of $0.000001 is used up · 1 turn")
	end()
	if n := asked.Load(); n < 4 {
		t.Errorf("%d requests", n)
	}
}

// What the user types goes before the next turn of the goal, and a goal ends with
// its number of turns whatever happens.
func TestAGoalEndsAndLetsTheUserSpeakFirst(t *testing.T) {
	t.Parallel()
	url, asked := goalServer(t, "one", "two", "three")
	homeDir, repoDir := newTUITestRepo(t, url, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("/goal x2 it is done\r")
	waitForOutput(t, out, "goal not reached · 2 turns")
	send("/loop 1h look\r")
	waitForOutput(t, out, "runs, 1h apart")
	send("/goal another\r")
	waitForOutput(t, out, "a loop or a goal is running already")
	send("/loop stop\r")
	waitForOutput(t, out, "loop stopped")
	end()
	if got := asked(); len(got) < 2 || !strings.HasPrefix(got[1], "<goal_status>") {
		t.Errorf("the model was sent %q", got)
	}
}

// A goal that was not reached is there when the conversation is opened again, and gone
// once it is reached or the user has stopped it.
func TestAGoalCanGoOnLater(t *testing.T) {
	t.Parallel()
	url, asked := goalServer(t, "one", "two", "three GOAL REACHED", "four\nGOAL REACHED", "five", "six")
	homeDir, repoDir := newTUITestRepo(t, url, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("/goal resume\r")
	waitForOutput(t, out, "no goal to go on with")
	send("/goal x2 usd=3 it is done\r")
	waitForOutput(t, out, "goal not reached · 2 turns · ")
	waitForOutput(t, out, " · /goal resume goes on with it")
	end()

	send, out, end = openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, ResumeSession: "latest"})
	waitForOutput(t, out, "its goal was not reached")
	send("/goal\r")
	for _, want := range []string{"this was the last one", "It ended: not reached", "turn 2 of 2", "answered, but not looked through again yet", "/goal resume goes on with it:"} {
		waitForOutput(t, out, want)
	}
	send("\x1b")
	send("/goal resume\r")
	waitForOutput(t, out, "goal reached, as the model has shown · 2 turns")
	send("/goal resume\r")
	waitForOutput(t, out, "no goal to go on with")
	end()
	if got := asked(); len(got) < 4 || !strings.Contains(got[2], "<goal>\nit is done\n</goal>") {
		t.Errorf("the model was sent %q", got)
	}
}

func TestAGoalKeepsWhatItHasUsed(t *testing.T) {
	t.Parallel()
	a := &app{LLMRouter: &llm.Router{}, Workspace: config.WorkspacePaths{ProjectStateDir: t.TempDir()}}
	goal := func() *goalLoop {
		return &goalLoop{pin: noPin, app: a, active: &activeSession{id: "one"}, sessionID: "one", terminal: true, say: func(string) { /* nobody listens */ }}
	}
	g := goal()
	g.args, g.goal, g.turns, g.spent, g.unseen = "x9 usd=4 all is well", "all is well", 7, -1.5, true // the session has cost nothing, 1.5 more than before
	g.save("")
	if said := g.end(goalStopped); !strings.Contains(said, "/goal resume") {
		t.Errorf("esc ends it with %q", said)
	}
	g = goal()
	if _, err := g.command(t.Context(), goalResume); err != nil || g.goal != "all is well" || g.turns != 7 || g.most != 9 || g.usd != 4 || g.spent != -1.5 || !g.unseen {
		t.Errorf("%+v, %v", g, err)
	}
	g.turns = 9
	g.end("not reached")
	g = goal()
	if _, err := g.command(t.Context(), goalResume); err != nil || g.turns != 0 || g.spent != -1.5 {
		t.Errorf("with its turns used up, but not its money: %+v, %v", g, err)
	}
	g.turns, g.spent = 2, -4
	var said []string
	g.say = func(line string) { said = append(said, line) }
	g.turnFailed(llm.ErrSpendCap)
	if len(said) != 1 || !strings.HasPrefix(said[0], "goal not reached: its limit of $4 is used up · 3 turns") && !strings.HasPrefix(said[0], "goal not reached: its limit of $4.00 is used up · 3 turns") || !strings.Contains(said[0], "/goal resume gives it $4") {
		t.Errorf("with its money used up it says %q", said)
	}
	g = goal()
	if _, err := g.command(t.Context(), goalResume); err != nil || g.turns != 3 || g.spent != 0 {
		t.Errorf("with its money used up, but not its turns: %+v, %v", g, err)
	}
	g.end(goalStopped) // esc, and then kode is started again
	g = goal()
	if _, err := g.command(t.Context(), "stop"); err != nil {
		t.Errorf("a goal from before cannot be stopped: %v", err)
	}
	if _, err := g.command(t.Context(), goalResume); err == nil {
		t.Error("it is still there")
	}
}

// A check that fails in the same way, but for the time it took, is no progress.
func TestAGoalSeesThatNothingChanges(t *testing.T) {
	t.Parallel()
	instance := &app{LLMRouter: &llm.Router{}}
	g := &goalLoop{pin: noPin, app: instance, goal: "g", check: "make", most: 100}
	enough := func(g *goalLoop, failure string, waiting bool) string {
		g.failure = failure
		return g.enough(agent.TurnOutcome{Steps: 9}, waiting)
	}
	why := ""
	for i := range goalPatience {
		why = enough(g, fmt.Sprintf("exit code 1: FAIL pkg 0.%ds", i), false)
	}
	if why := enough(g, "exit code 1: FAIL pkg 9s", true); why != "" {
		t.Errorf("given up while a command runs that it may wait for: %q", why)
	}
	if !strings.Contains(why, "failed in the same way") {
		t.Errorf("after %d equal failures: %q", goalPatience, why)
	}
	// A check that says nothing hides what the turns change.
	g = &goalLoop{pin: noPin, app: instance, goal: "g", check: "test -s out", most: 100}
	for i := range 3 * goalPatience {
		if why := enough(g, "exit code 1. "+goalSilent, false); (why != "") != (i == 3*goalPatience-1) {
			t.Errorf("turn %d with a silent check: %q", i+1, why)
		}
	}
	g = &goalLoop{pin: noPin, app: instance, goal: "g", check: "make", most: 100}
	for i := range 2 * goalPatience {
		if why := enough(g, "exit code 1: "+strings.Repeat("x", i+1), false); why != "" {
			t.Errorf("given up although the failure changes: %q", why)
		}
	}
}

// A check whose tests open a port fails without network on macOS, whatever the model
// does. kode asks once whether it may have it.
func TestTheCheckOfAGoalAsksForTheNetworkOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		approver tools.Approver
		mode     agent.Mode
		codes    []int
		runs     string
	}{
		"allowed":            {approveShell{}, agent.ModeAcceptEdits, []int{0, 0}, "offline online online "},
		"nobody can say yes": {nil, agent.ModeAcceptEdits, []int{1, 1}, "offline offline "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, repo := t.TempDir(), t.TempDir()
			writeTestProviderConfig(t, home, "http://127.0.0.1:1/v1")
			a, err := newApp(cliOptions{HomeDir: home, CWD: repo})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.Close() })
			runs := ""
			a.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
			a.commandRunner = func(_ context.Context, _ procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
				if p.AllowNetwork {
					runs += "online "
					return procgroup.Result{}, nil
				}
				runs += "offline "
				return procgroup.Result{ExitCode: 1, Stdout: []byte("listen tcp 127.0.0.1:0: bind: operation not permitted\n")}, nil
			}
			if err := errors.Join(a.attachTools(t.Context(), tc.approver, nil), a.Authorizer.SetMode(tc.mode)); err != nil {
				t.Fatal(err)
			}
			g := &goalLoop{pin: noPin, app: a, goal: "g", check: "go test ./..."}
			for i, want := range tc.codes {
				code, output, err := g.runCheck(t.Context())
				if told := strings.Contains(output, "Do not change the code for that"); err != nil || code != want || told != (want != 0) {
					t.Errorf("look %d: code %d, %q, %v", i+1, code, output, err)
				}
			}
			if runs != tc.runs {
				t.Errorf("it ran %q, want %q", runs, tc.runs)
			}
		})
	}
}

// A check may fail for something that is no part of the goal. The model can say so, and
// is believed once it has shown it; without that way out it bent the code until the
// check passed.
func TestAGoalEndsWhenItsCheckCannotPass(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), t.TempDir()
	writeTestProviderConfig(t, home, "http://127.0.0.1:1/v1")
	a, err := newApp(cliOptions{HomeDir: home, CWD: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	code := 1
	a.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
	a.commandRunner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
		return procgroup.Result{ExitCode: code, Stdout: []byte("mkdir ~/.shop: operation not permitted\n")}, nil
	}
	if err := a.attachTools(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	g := &goalLoop{pin: noPin, app: a, goal: "g", check: "make check", say: func(string) { /* nobody listens */ },
		interrupt: func(ctx context.Context) (context.Context, func()) { return ctx, func() { /* nobody presses it */ } }}
	const claim = "Done.\n\n**GOAL NOT REACHED: the home directory is closed**"
	for i, tc := range []struct {
		answer     string
		code       int
		over, next string
	}{
		{"Done.", 1, "", "Go on."},
		{claim, 1, "", "Show it"},
		{"It can pass after all.", 1, "", "Go on."},
		{claim, 1, "", "Show it"},
		{claim, 1, "not reached: the home directory is closed", ""},
		{claim, 0, "reached", ""},
	} {
		code = tc.code
		over, next := g.look(t.Context(), agent.TurnOutcome{FinalMessage: llm.Message{Content: tc.answer}})
		if over != tc.over || !strings.Contains(next, tc.next) || (next == "") != (tc.next == "") {
			t.Errorf("answer %d: over %q, next %q", i+1, over, next)
		}
	}
	// What kode says to such an answer is no change of the failure.
	g.asked, g.most, code = false, 100, 1
	why := ""
	for i := range goalPatience {
		answer := []string{claim, "Tried again."}[i%2]
		outcome := agent.TurnOutcome{Steps: 5, FinalMessage: llm.Message{Content: answer}}
		if over, _ := g.look(t.Context(), outcome); over != "" {
			t.Fatalf("over after %q: %s", answer, over)
		}
		why = g.enough(outcome, false)
	}
	if !strings.Contains(why, "failed in the same way") {
		t.Errorf("after %d equal failures: %q", goalPatience, why)
	}
}

// waitsForTheBackground checks a goal of a, in which a command runs beside the
// conversation: its turn counts, and what ends wakes it however often it has. A
// server has no end, so the goal goes on by itself after a while.
func waitsForTheBackground(t *testing.T, a *app) {
	t.Helper()
	a.pace = &pace{now: time.Now}
	a.wake = newBackgroundWake(func() []string { return []string{"it has ended"} }, a.pace)
	g := &goalLoop{
		pin: noPin,
		app: a, active: &activeSession{}, goal: "g", most: 100, ready: make(chan struct{}, 1), say: func(string) { /* nobody listens */ },
		retries: []time.Duration{20 * time.Millisecond, time.Hour},
	}
	for i := range 10 {
		g.turnEnded(t.Context(), agent.TurnOutcome{Steps: 2})
		if _, woken := a.wake.Take(); !woken || g.turns != i+1 || a.goesOn.Load() == nil {
			t.Fatalf("after turn %d: woken %v, %d turns, waits %v", i+1, woken, g.turns, a.goesOn.Load() != nil)
		}
		select {
		case <-g.Ready():
		case <-time.After(5 * time.Second):
			t.Fatal("the goal waits for ever for a command that has no end")
		}
		if line, ok := g.Take(); !ok || !strings.Contains(line.text, "Go through the goal once more") {
			t.Fatalf("after the wait: %+v, %v", line, ok)
		}
	}
}

// The rows, the line under the box and the page have the same turn, also when turns
// break off and while the check runs, and say what happens at the moment.
func TestAGoalSaysWhereItIs(t *testing.T) {
	t.Parallel()
	a := &app{LLMRouter: &llm.Router{}}
	var pinned *ui.GoalState
	g := &goalLoop{app: a, active: &activeSession{}, goal: "g", most: 9, began: time.Now(), ready: make(chan struct{}, 1), retries: []time.Duration{time.Hour, time.Hour},
		pin: func(st *ui.GoalState) { pinned = st }, say: func(string) { /* nobody listens */ }}
	at := func(turn int, now string) {
		t.Helper()
		if status := *a.loopStatus.Load(); pinned.Turn != turn || !strings.Contains(pinned.Now, now) || status != fmt.Sprintf("goal %d/9", turn) || a.goalState.Load() != pinned {
			t.Errorf("turn %d, %q, %s; want turn %d, %q", pinned.Turn, pinned.Now, status, turn, now)
		}
	}
	g.turnBegins()
	at(1, "the model works on it")
	g.turnFailed(errors.New("HTTP 500"))
	at(1, "broke off: HTTP 500 · it goes on at ")
	g.turnBegins() // the user has written something
	at(1, "the model goes on after an error")
	g.turnEnded(t.Context(), agent.TurnOutcome{Steps: 2})
	at(2, "the model goes through it once more")
	g.turnBegins()
	g.turnFailed(errors.New("HTTP 500"))
	var numbers []int
	for _, turn := range pinned.Past {
		numbers = append(numbers, turn.Number)
	}
	if want := []int{1, 1, 2}; !slices.Equal(numbers, want) {
		t.Errorf("the turns have the numbers %v, want %v", numbers, want)
	}
	g.show(g.turns, "kode checks it")
	at(1, "kode checks it")
	if g.turnFailed(context.Canceled); pinned != nil || a.loopStatus.Load() != nil || a.goalState.Load().Now != "stopped" {
		t.Errorf("after its end: %+v, %+v", pinned, a.goalState.Load())
	}
}

// A goal that waits after an error ends with its conversation, and with ctrl+c.
func TestAGoalThatWaitsCanBeLeft(t *testing.T) {
	t.Parallel()
	for name, steps := range map[string][][2]string{ // what is typed, and what kode says then
		"clear":                           {{"/clear\r", "goal stopped, as its conversation is closed"}},
		"ctrl+c":                          {{"\x03", "goal stopped · "}},
		"ctrl+c in the panel of the goal": {{"/goal", "go on until something is true"}, {"\r", "So far"}, {"\x03", "goal stopped · "}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"error":{"message":"The model is overloaded"}}`+"\n\n")
			}))
			t.Cleanup(srv.Close)
			homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
			send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
			send("/goal it is done\r")
			waitForOutput(t, out, "the goal goes on in 1m,")
			for _, step := range steps {
				send(step[0])
				waitForOutput(t, out, step[1])
			}
			end()
		})
	}
}

// The model may never answer, so what ends the goal does not wait for its turn.
func TestAGoalWhoseModelNeverAnswersCanBeStopped(t *testing.T) {
	t.Parallel()
	asked := make(chan struct{}, 9)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		asked <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	interrupt := make(chan os.Signal, 1)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, InterruptCh: interrupt, Interrupt: func() { interrupt <- os.Interrupt }})
	send("/goal it is done\r")
	<-asked
	send("/goal stop\r")
	waitForOutput(t, out, "goal stopped · 0 turns")
	waitForOutput(t, out, "/goal resume goes on with it")
	send("/goal stop\r") // nothing goes on now, so it is the goal itself that shall go
	waitForOutput(t, out, "goal dropped, so /goal resume does not go on with it")
	send("/goal resume\r")
	waitForOutput(t, out, "no goal to go on with")
	end()
}

// A provider that fails for a while in the night does not end the goal; the user
// and a limit do.
func TestAGoalOutlivesATurnThatBrokeOff(t *testing.T) {
	t.Parallel()
	var said []string
	a := &app{LLMRouter: &llm.Router{}}
	goal := func() *goalLoop {
		return &goalLoop{pin: noPin, app: a, active: &activeSession{}, goal: "g", most: 9, ready: make(chan struct{}, 1), retries: []time.Duration{50 * time.Millisecond, 60 * time.Millisecond}, say: func(line string) { said = append(said, line) }}
	}
	g := goal()
	for i := range g.retries {
		g.turnFailed(errors.New("HTTP 500: overloaded"))
		if !a.agentsAtWork() {
			t.Error("the computer may fall asleep while the goal waits")
		}
		if line, ok := g.Take(); ok { // another source has woken the session
			t.Errorf("it does not wait: %+v", line)
		}
		<-g.Ready()
		if line, ok := g.Take(); !ok || !strings.Contains(line.text, "HTTP 500: overloaded") || !strings.Contains(line.text, "go on with the goal") || a.agentsAtWork() {
			t.Fatalf("after failure %d the next turn is %+v, %v", i+1, line, ok)
		}
	}
	g.turnEnded(t.Context(), agent.TurnOutcome{Steps: 2}) // one that works is a new start
	if g.failed != 0 || g.goal == "" {
		t.Errorf("after a turn that worked: %+v", g)
	}
	for range 20 {
		g.turnFailed(errors.New("HTTP 500: overloaded"))
	}
	if g.goal == "" || !a.agentsAtWork() {
		t.Errorf("it gives up: %q", said)
	}
	for err, help := range map[error]string{
		llm.NewAPIError(&httpclient.StatusError{StatusCode: 401}, "m"): "/provider", llm.NewAPIError(&httpclient.StatusError{StatusCode: 404}, "m"): "/model",
		fmt.Errorf("turn: %w; run kode init", llm.ErrNoAPIKey): "kode init",
	} {
		g = goal()
		g.turnFailed(err)
		if now := a.goalState.Load().Now; g.goal == "" || !strings.Contains(now, help) || !strings.Contains(now, "it goes on at ") || time.Until(g.due) < 14*time.Minute {
			t.Errorf("after %v the goal says %q, and goes on at %s", err, now, g.due)
		}
		g.next, g.due = "go on", time.Time{}
		if g.turnFailed(agent.NotSentError{}); g.goal == "" || g.next != "go on" {
			t.Error("a message with a picture that the model cannot take ended the goal")
		}
	}
	g = goal()
	g.most, g.retries = 1, []time.Duration{0}
	g.turnFailed(errors.New("HTTP 500: overloaded"))
	if g.turnEnded(t.Context(), agent.TurnOutcome{Steps: 2}); strings.Contains(g.next, "broke off") {
		t.Errorf("after a turn that worked the model hears %q", g.next)
	}
	g = goal()
	g.usd, g.spent = 3, -5 // the session has cost nothing, 5 more than before
	if g.turnFailed(errors.New("HTTP 500: overloaded")); g.goal != "" || !strings.Contains(said[len(said)-1], "goal not reached: its limit of $3.00 is used up · ") {
		t.Errorf("a goal without money goes on: %q", said[len(said)-1])
	}
	for _, end := range []error{context.Canceled, ui.ErrInputInterrupted, fmt.Errorf("turn: %w", llm.ErrSpendCap), agent.NotSentError{}} {
		g = goal()
		if g.turnFailed(end); g.goal != "" {
			t.Errorf("the goal goes on after %v", end)
		}
	}
}

func TestTheLastLineSaysWhetherTheGoalIsReached(t *testing.T) {
	t.Parallel()
	for answer, reached := range map[string]bool{
		"I ran the tests.\nGOAL REACHED": true, "I ran the tests.\n\n**GOAL REACHED**\n": true, "\n\nI ran the tests.\nGOAL REACHED": true,
		"  I ran go test.\nGOAL REACHED": true, "GOAL REACHED": true, "GOAL REACHED\nnot quite": false,
	} {
		g := &goalLoop{goal: "g", most: 9, asked: true, say: func(string) { /* nobody listens */ }}
		if over, _ := g.lookAtAnswer(answer); (over != "") != reached {
			t.Errorf("%q: %q, want reached %v", answer, over, reached)
		}
	}
}

func TestAGoalNeedsASessionThatStaysOpen(t *testing.T) {
	t.Parallel()
	g := &goalLoop{pin: noPin, app: &app{LLMRouter: &llm.Router{}}, active: &activeSession{}}
	if _, err := g.command(t.Context(), "all tests pass"); err == nil || !strings.Contains(err.Error(), "needs a terminal") || g.goal != "" {
		t.Errorf("%v, goal %q", err, g.goal)
	}
}

func TestAGoalStaysInItsOwnConversation(t *testing.T) {
	t.Parallel()
	var said []string
	active := &activeSession{id: "one"}
	g := &goalLoop{pin: noPin, app: &app{LLMRouter: &llm.Router{}}, active: active, sessionID: "one", goal: "g", next: "go on", most: 9, say: func(line string) { said = append(said, line) }}
	if line, ok := g.Take(); !ok || !line.fromTeam || !strings.Contains(line.text, "go on") {
		t.Fatalf("the next turn is %+v, %v", line, ok)
	}
	g.next, active.id = "go on", "two"
	g.due = time.Now().Add(time.Hour) // it waits for the provider
	if line, ok := g.Take(); ok || g.goal != "" || len(said) != 1 || !strings.Contains(said[0], "its conversation is closed") {
		t.Errorf("another conversation got %+v; goal %q, said %q", line, g.goal, said)
	}
	g.goal, g.retries = "g", []time.Duration{time.Hour}
	if g.turnFailed(errors.New("HTTP 500: overloaded")); g.goal != "" || g.next != "" {
		t.Errorf("a turn of another conversation goes on with the goal: %+v", g)
	}
}

// Between turns /btw answers in its panel, and the next turn knows nothing of it.
func TestASideQuestionStaysOutOfTheConversation(t *testing.T) {
	t.Parallel()
	url, asked := goalServer(t, "hello there", "it is blue", "done")
	homeDir, repoDir := newTUITestRepo(t, url, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("hello\r")
	waitForOutput(t, out, "hello there")
	send("/btw\r")
	waitForOutput(t, out, "/btw <question> asks something beside the work")
	send("/btw which colour?\r")
	waitForOutput(t, out, "it is blue")
	send("go on\r")
	waitForOutput(t, out, "done")
	end()
	if got := asked(); len(got) != 3 || !strings.Contains(got[1], "which colour?") || got[2] != "go on" {
		t.Errorf("the model was sent %q", got)
	}
}
