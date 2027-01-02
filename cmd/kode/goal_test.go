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
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

// An iPhone writes “ for " and — for --. The check was a part of the goal then, and no command ran.
func TestTheCheckOfAGoalThatAPhoneHasTyped(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`check=“test -f done.txt” x3 it is done`:         `test -f done.txt`,
		`check=“grep —quiet “a b” notes.txt” it is done`: `grep --quiet "a b" notes.txt`,
		`x3 check=“sh -c ‘exit 0’” it is done`:           `sh -c 'exit 0'`,
		`check="printf '“'" it is done`:                  `printf '“'`,
	} {
		if got, err := parseGoal(in); err != nil || got.check != want || got.goal != "it is done" {
			t.Errorf("%s: check %q, goal %q, %v", in, got.check, got.goal, err)
		}
	}
	for _, in := range []string{`check=make it is done`, `check=“make it is done`, `check='make' it is done`} {
		if got, err := parseGoal(in); err == nil || !strings.Contains(err.Error(), "has to stand in quotes") {
			t.Errorf("%s: %+v, %v", in, got, err)
		}
	}
}

func TestParseGoal(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]goalLoop{
		"all tests pass": {goal: "all tests pass"},
		`check="go test ./..." x5 usd=1.5 all tests pass`: {goal: "all tests pass", check: "go test ./...", most: 5, usd: 1.5},
		`x3 check="grep -q \"ok\" out" it says ok`:        {goal: "it says ok", check: `grep -q "ok" out`, most: 3},
		"x is five": {goal: "x is five"},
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
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			url, asked := goalServer(t, tc.answers...)
			homeDir, repoDir := newTUITestRepo(t, url, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
			send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
			send("/goal the docs name every flag\r")
			waitForOutput(t, out, "in auto mode it goes on alone") // as a session starts in default mode
			waitForOutput(t, out, tc.ends)
			waitForOutput(t, out, "goal · turn 2: the model goes through it once more before it counts")
			send("/goal\r")
			waitForOutput(t, out, "there is no goal now, this was the last one")
			waitForOutput(t, out, "answered, but not looked through again yet") // of the first turn
			if said := plainOutput(out.String()); strings.Contains(said, "**It ended:**") || strings.Contains(said, "|---|") {
				t.Errorf("the page of the goal is not drawn:\n%s", said)
			}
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
	homeDir, repoDir := newTUITestRepo(t, url, "    pricing: {input_per_1m: 1, output_per_1m: 1}\nui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("/goal resume\r")
	waitForOutput(t, out, "no goal to go on with")
	send("/goal x2 usd=3 it is done\r")
	waitForOutput(t, out, "goal not reached · 2 turns in ")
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

// The check of a goal may read closed files only when a person has read it. One that the user types is
// read, and of one that an older kode has saved nobody knows.
func TestWhoHasReadTheCheckOfAGoal(t *testing.T) {
	t.Parallel()
	a := &app{LLMRouter: &llm.Router{}, Workspace: config.WorkspacePaths{ProjectStateDir: t.TempDir()}}
	for saved, unseen := range map[string]bool{
		"": false, `{"args":"check=\"make\" it works"}`: true, `{"args":"check=\"make\" it works","seen":true}`: false,
	} {
		g := &goalLoop{pin: noPin, app: a, active: &activeSession{id: "one"}, sessionID: "one", terminal: true, say: func(string) { /* nobody listens */ }}
		args := `check="make" it works`
		if saved != "" {
			args = goalResume
			if err := os.WriteFile(a.keptFile(keptGoal, "one"), []byte(saved), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := g.command(t.Context(), args); err != nil || g.unseen != unseen {
			t.Errorf("%q: unseen %v, %v", saved, g.unseen, err)
		}
		g.end(goalStopped)
	}
}

func pricedTestRouter(t *testing.T) *llm.Router {
	t.Helper()
	r, err := llm.NewRouter(map[string]llm.Client{"default": nil}, config.ModelsConfig{
		Main: config.ModelSpec{Model: "test-main", Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAGoalKeepsWhatItHasUsed(t *testing.T) {
	t.Parallel()
	a := &app{LLMRouter: pricedTestRouter(t), Workspace: config.WorkspacePaths{ProjectStateDir: t.TempDir()}}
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

// A model that only talks is asked again more and more slowly: nobody may be there to help,
// and nobody has said that the goal shall end.
func TestAGoalThatGetsNowhereGoesOnSlowly(t *testing.T) {
	t.Parallel()
	url, asked := goalServer(t, "I will do it")
	homeDir, repoDir := newTUITestRepo(t, url, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("/goal the docs name every flag\r")
	waitForOutput(t, out, "the model only answered and did nothing in 3 turns in a row, so the goal")
	send("do it now\r")
	waitForOutput(t, out, "goal · turn 5: ") // at full speed, as the user has said something
	send("/goal stop\r")
	waitForOutput(t, out, "goal stopped · ")
	end()
	if got := asked(); len(got) < 4 || got[3] != "do it now" {
		t.Errorf("the model was sent %q", got)
	}
}

// A goal without a limit of the user runs at full speed as long as it gets on,
// even past 50 turns without a word of theirs, and slows down only when it treads water.
func TestAGoalHasAsManyTurnsAsItTakes(t *testing.T) {
	t.Parallel()
	var said []string
	var pinned *ui.GoalState
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	var hist []llm.Message
	a := &app{LLMRouter: &llm.Router{}, pace: &pace{now: time.Now}, Workspace: config.WorkspacePaths{WorktreeRoot: dir}, WorkspaceRoot: root}
	g := &goalLoop{
		pin: func(st *ui.GoalState) { pinned = st }, app: a, active: &activeSession{}, goal: "g",
		began: time.Now(), ready: make(chan struct{}, 1), say: func(line string) { said = append(said, line) },
		history: func() []llm.Message { return hist },
	}
	works := agent.TurnOutcome{Steps: 2}
	for i := range manyTurns + 5 {
		name := fmt.Sprintf("f%03d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		hist = []llm.Message{
			{Role: llm.RoleUser, Content: "go"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "write_file", Arguments: fmt.Sprintf(`{"path":%q}`, name)}}},
			{Role: llm.RoleTool, ToolCallID: "1", Content: "wrote " + name},
		}
		g.turnEnded(t.Context(), works)
		if g.goal == "" || !g.due.IsZero() {
			t.Fatalf("turn %d while getting on: goal %q, due %s", i+1, g.goal, g.due)
		}
	}
	if status := *a.loopStatus.Load(); status != fmt.Sprintf("goal, turn %d", manyTurns+6) {
		t.Fatalf("after %d turns: status %q", manyTurns+5, status)
	}
	// Once it stops getting on, it slows down and says why in the goal line and /goal.
	for range goalPatience {
		g.turnEnded(t.Context(), agent.TurnOutcome{Steps: 1})
	}
	if time.Until(g.due) < time.Minute || !strings.Contains(said[len(said)-1], "the model only answered and did nothing in 3 turns in a row") || !strings.Contains(g.next, "does not help") {
		t.Errorf("after treading water: due %s, said %q, next %q", g.due, said[len(said)-1], g.next)
	}
	if pinned == nil || !strings.Contains(pinned.Now, "the model only answered and did nothing in 3 turns in a row") || !strings.Contains(pinned.Now, "it goes on at ") {
		t.Errorf("goal line does not say why it waits: %+v", pinned)
	}
	if page := a.goalPage(); !strings.Contains(page, "the model only answered and did nothing in 3 turns in a row") || !strings.Contains(page, "it goes on at ") {
		t.Errorf("/goal does not say why it waits:\n%s", page)
	}
	if got := a.goesOnBeside("", a.comesBack(), "the last answer"); got != "goes on at "+g.due.Format("15:04")+": the model only answered and did nothing in 3 turns in a row" {
		t.Errorf("elsewhere it waits because %q", got)
	}
	g.userCame()
	if err := os.WriteFile(filepath.Join(dir, "fresh.txt"), []byte("fresh"), 0o600); err != nil {
		t.Fatal(err)
	}
	hist = []llm.Message{
		{Role: llm.RoleUser, Content: "go"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "write_file", Arguments: `{"path":"fresh.txt"}`}}},
		{Role: llm.RoleTool, ToolCallID: "1", Content: "wrote fresh.txt"},
	}
	if g.turnEnded(t.Context(), works); !g.due.IsZero() {
		t.Errorf("with the user there it waits until %s", g.due)
	}
}

// Numbers are progress, but for those that are others in each run of the same check.
func TestTheCheckOfAGoalGetsOn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		failures []string
		gotOn    string // for each of them, + when it is news
	}{
		"fewer are left":        {[]string{"218 pieces are left", "205 pieces are left", "205 pieces are left", "204 pieces are left"}, "++-+"},
		"more of it is covered": {[]string{"coverage 41.5%, want 80%", "coverage 47.0%, want 80%"}, "++"},
		"it goes up and down":   {[]string{"21 left", "18 left", "20 left", "19 left", "21 left", "18 left", "17 left"}, "++----+"},
		"how long it took":      {[]string{"FAIL pkg 0.1s", "FAIL pkg 12.35s", "FAIL pkg 1m2.5s", "FAIL pkg 840ms", "FAIL pkg 3 seconds", "FAIL pkg 00:01.234", "FAIL pkg 00:02.987"}, "+------"},
		"when it was":           {[]string{"2026-12-31T23:59:59Z FAIL at 23:59:59.120", "2027-01-01T00:00:01Z FAIL at 00:00:01.001", "2027/01/02 18:24:01 FAIL at 18:24:05.002"}, "+--"},
		"clock without seconds": {[]string{"18:24 FAIL", "18:25 FAIL", "18:26 FAIL"}, "+--"},
		"file line and column":  {[]string{"file.go:12:34: err", "file.go:12:35: err", "file.go:12:34: err"}, "++-"},
		"unix float timestamps": {[]string{"FAIL 1798889096.123", "FAIL 1798889097.456", "FAIL 1798889098.789"}, "+--"},
		"pids and ports":        {[]string{"FAIL pid=10042 listen 127.0.0.1:51001", "FAIL pid=10043 listen 127.0.0.1:51002", "FAIL pid 10044 listen 127.0.0.1:51003"}, "+--"},
		"run and elapsed":       {[]string{"FAIL run #1 elapsed 1.23", "FAIL run #2 elapsed 1.98", "FAIL run #3 elapsed 2.45"}, "+--"},
		"names that are random": {[]string{"0xc000123 /tmp/Test2183746512/001 1f0c2c5e-8d52-4b57-9d3c-0d5f7c2f6a11", "0xC0FFE12 /tmp/Test993746512/001 9A0C2C5E-1D52-4B57-9D3C-AA5F7C2F6A12"}, "+-"},
		"two that take turns":   {[]string{"FAIL TestA", "FAIL TestB", "FAIL TestA", "FAIL TestB"}, "++--"},
		"in any order":          {[]string{"FAIL TestA\nFAIL TestB\n", "FAIL TestB\nFAIL TestA\n"}, "+-"},
		"numbered in any order": {[]string{"FAIL subtest 1\nFAIL subtest 2\n", "FAIL subtest 2\nFAIL subtest 1\n"}, "+-"},
		"one test less":         {[]string{"FAIL TestA\nFAIL TestB\n", "FAIL TestB\n"}, "++"},
	} {
		var p checkProgress
		got := ""
		for _, failure := range tc.failures {
			got += map[bool]string{true: "+", false: "-"}[p.gotOn(failure)]
		}
		if got != tc.gotOn {
			t.Errorf("%s: %s, want %s", name, got, tc.gotOn)
		}
	}
}

type goalProgressRig struct {
	t      *testing.T
	g      *goalLoop
	dir    string
	hist   []llm.Message
	pinned *ui.GoalState
}

func newGoalProgressRig(t *testing.T, check string) *goalProgressRig {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	r := &goalProgressRig{t: t, dir: dir}
	a := &app{LLMRouter: &llm.Router{}, Workspace: config.WorkspacePaths{WorktreeRoot: dir}, WorkspaceRoot: root}
	r.g = &goalLoop{
		pin: func(st *ui.GoalState) { r.pinned = st }, app: a, active: &activeSession{},
		goal: "g", check: check, began: time.Now(), ready: make(chan struct{}, 1),
		say: func(string) {}, history: func() []llm.Message { return r.hist },
	}
	return r
}

func (r *goalProgressRig) writeTurn(name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.hist = []llm.Message{
		{Role: llm.RoleUser, Content: "go"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "write_file", Arguments: fmt.Sprintf(`{"path":%q,"content":%q}`, name, content)}}},
		{Role: llm.RoleTool, ToolCallID: "1", Content: "wrote " + name},
	}
}

func (r *goalProgressRig) progressManyTurns() {
	r.t.Helper()
	for i := range manyTurns + 5 {
		r.writeTurn(fmt.Sprintf("p%03d.txt", i), fmt.Sprintf("v%d", i))
		if r.g.check != "" {
			r.g.failure = fmt.Sprintf("exit code 1: %d pieces are left", 100-i)
		}
		if wait, why := r.g.stuck(r.t.Context(), agent.TurnOutcome{Steps: 2}); wait > 0 {
			r.t.Fatalf("turn %d slowed during real progress: %s (%s)", i+1, wait, why)
		}
	}
}

// A checked goal that seems to get on — two failures taking turns, the same file changed
// there and back, or a check with a changing time or number — still slows down after 50 turns.
func TestAGoalWithCheckSlowsWhenItTreadsWaterAfterManyTurns(t *testing.T) {
	t.Parallel()
	t.Run("two failures take turns", func(t *testing.T) {
		t.Parallel()
		r := newGoalProgressRig(t, "go test ./...")
		r.progressManyTurns()
		var waits []time.Duration
		var why string
		for i := range 6 {
			r.writeTurn("work.go", fmt.Sprintf("try-%d", i))
			r.g.failure = []string{"exit code 1: FAIL TestAlpha", "exit code 1: FAIL TestBeta"}[i%2]
			var w time.Duration
			w, why = r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
			waits = append(waits, w)
		}
		if want := []time.Duration{0, 0, 0, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute}; !slices.Equal(waits, want) {
			t.Errorf("waits = %v, want %v (why %q)", waits, want, why)
		}
		if !strings.Contains(why, "repeated earlier failures") {
			t.Errorf("why = %q", why)
		}
	})

	t.Run("same file changed back and forth", func(t *testing.T) {
		t.Parallel()
		r := newGoalProgressRig(t, "go test ./...")
		r.progressManyTurns()
		var waits []time.Duration
		var why string
		for i := range 6 {
			r.writeTurn("flip.go", []string{"A", "B"}[i%2])
			r.g.failure = fmt.Sprintf("exit code 1: flaky error %s", strings.Repeat("x", i+1))
			var w time.Duration
			w, why = r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
			waits = append(waits, w)
		}
		if want := []time.Duration{0, 0, 0, 0, 2 * time.Minute, 4 * time.Minute}; !slices.Equal(waits, want) {
			t.Errorf("waits = %v, want %v (why %q)", waits, want, why)
		}
		if !strings.Contains(why, "back and forth") {
			t.Errorf("why = %q", why)
		}
	})

	t.Run("changing number without file changes", func(t *testing.T) {
		t.Parallel()
		r := newGoalProgressRig(t, "go test ./...")
		r.progressManyTurns()
		r.hist = []llm.Message{
			{Role: llm.RoleUser, Content: "go"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "read_file", Arguments: `{"path":"p000.txt"}`}}},
			{Role: llm.RoleTool, ToolCallID: "1", Content: "v0"},
		}
		var waits []time.Duration
		var why string
		for i := range 5 {
			r.g.failure = fmt.Sprintf("exit code 1: score %d", 100+i)
			var w time.Duration
			w, why = r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
			waits = append(waits, w)
		}
		if want := []time.Duration{0, 0, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute}; !slices.Equal(waits, want) {
			t.Errorf("waits = %v, want %v (why %q)", waits, want, why)
		}
		if why == "" {
			t.Error("empty why")
		}
	})
}

// Without a check, a goal that treads water after 50 turns slows down the same way,
// and the goal line and /goal say why.
func TestAGoalWithoutCheckSlowsWhenItTreadsWaterAfterManyTurns(t *testing.T) {
	t.Parallel()
	t.Run("two failures take turns", func(t *testing.T) {
		t.Parallel()
		r := newGoalProgressRig(t, "")
		r.progressManyTurns()
		var waits []time.Duration
		var why string
		for i := range 6 {
			out := []string{"FAIL TestAlpha 0.1s", "FAIL TestBeta 0.2s"}[i%2]
			r.hist = []llm.Message{
				{Role: llm.RoleUser, Content: "go"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "bash", Arguments: `{"command":"go test"}`}}},
				{Role: llm.RoleTool, ToolCallID: "1", Content: out},
			}
			var w time.Duration
			w, why = r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
			waits = append(waits, w)
		}
		if want := []time.Duration{0, 0, 0, 0, 2 * time.Minute, 4 * time.Minute}; !slices.Equal(waits, want) {
			t.Errorf("waits = %v, want %v (why %q)", waits, want, why)
		}
		if why == "" {
			t.Error("empty why")
		}
	})

	t.Run("same file changed back and forth despite different reads", func(t *testing.T) {
		t.Parallel()
		r := newGoalProgressRig(t, "")
		r.progressManyTurns()
		var waits []time.Duration
		var why string
		for i := range 6 {
			content := []string{"A", "B"}[i%2]
			if err := os.WriteFile(filepath.Join(r.dir, "flip.go"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			r.hist = []llm.Message{
				{Role: llm.RoleUser, Content: "go"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "1", Name: "read_file", Arguments: fmt.Sprintf(`{"path":"p%03d.txt"}`, i)},
					{ID: "2", Name: "write_file", Arguments: fmt.Sprintf(`{"path":"flip.go","content":%q}`, content)},
				}},
				{Role: llm.RoleTool, ToolCallID: "1", Content: "ok"},
				{Role: llm.RoleTool, ToolCallID: "2", Content: "wrote flip.go"},
			}
			var w time.Duration
			w, why = r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 3})
			waits = append(waits, w)
		}
		if want := []time.Duration{0, 0, 0, 0, 2 * time.Minute, 4 * time.Minute}; !slices.Equal(waits, want) {
			t.Errorf("waits = %v, want %v (why %q)", waits, want, why)
		}
		if !strings.Contains(why, "back and forth") {
			t.Errorf("why = %q", why)
		}
	})

	t.Run("changing numbers in tool output", func(t *testing.T) {
		t.Parallel()
		r := newGoalProgressRig(t, "")
		r.progressManyTurns()
		var waits []time.Duration
		for i := range 5 {
			r.hist = []llm.Message{
				{Role: llm.RoleUser, Content: "go"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "bash", Arguments: `{"command":"go test"}`}}},
				{Role: llm.RoleTool, ToolCallID: "1", Content: fmt.Sprintf("FAIL run #%d at 18:24:0%d pid=%d", i+1, i, 1000+i)},
			}
			w, _ := r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
			waits = append(waits, w)
		}
		if want := []time.Duration{0, 0, 0, 2 * time.Minute, 4 * time.Minute}; !slices.Equal(waits, want) {
			t.Errorf("waits = %v, want %v", waits, want)
		}
	})

	t.Run("mixed treading water cannot escape slowing", func(t *testing.T) {
		t.Parallel()
		r := newGoalProgressRig(t, "")
		r.writeTurn("flip.go", "A")
		_, _ = r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
		r.writeTurn("flip.go", "B")
		_, _ = r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
		r.writeTurn("flip.go", "A")
		w1, _ := r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
		w2, _ := r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 1})
		r.writeTurn("flip.go", "B")
		w3, why := r.g.stuck(t.Context(), agent.TurnOutcome{Steps: 2})
		if w1 != 0 || w2 != 0 || w3 != 2*time.Minute || why == "" {
			t.Errorf("mixed waits = (%s, %s, %s) why %q", w1, w2, w3, why)
		}
	})
}

// A check that fails in the same way, but for the time it took, is no progress.
func TestAGoalSeesThatNothingChanges(t *testing.T) {
	t.Parallel()
	instance := &app{LLMRouter: &llm.Router{}}
	g := &goalLoop{pin: noPin, app: instance, goal: "g", check: "make", most: 100}
	stuck := func(g *goalLoop, failure string) (time.Duration, string) {
		g.failure = failure
		return g.stuck(t.Context(), agent.TurnOutcome{Steps: 9})
	}
	var waits []time.Duration
	why := ""
	for i := range 10 {
		var wait time.Duration
		wait, why = stuck(g, fmt.Sprintf("exit code 1: FAIL pkg 0.%ds", i))
		waits = append(waits, wait)
	}
	if want := []time.Duration{0, 0, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour, time.Hour}; !slices.Equal(waits, want) {
		t.Errorf("the goal waits %v, want %v", waits, want)
	}
	if !strings.Contains(why, "failed in the same way after 10 turns") {
		t.Errorf("after 10 equal failures: %q", why)
	}
	// A check that says nothing hides what the turns change.
	g = &goalLoop{pin: noPin, app: instance, goal: "g", check: "test -s out", most: 100}
	for i := range 3 * goalPatience {
		if wait, why := stuck(g, "exit code 1. "+goalSilent); (wait > 0) != (i == 3*goalPatience-1) {
			t.Errorf("turn %d with a silent check: %q", i+1, why)
		}
	}
	g = &goalLoop{pin: noPin, app: instance, goal: "g", check: "make", most: 100}
	for i := range 2 * goalPatience {
		if wait, why := stuck(g, "exit code 1: "+strings.Repeat("x", i+1)); wait > 0 {
			t.Errorf("it slows down although the failure changes: %q", why)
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
	code, starts := 1, error(nil)
	a.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
	a.commandRunner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
		return procgroup.Result{ExitCode: code, Stdout: []byte("mkdir ~/.shop: operation not permitted\n")}, starts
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
	// A machine that cannot start it now may do so later. Without a sandbox it never can.
	starts, g.asked = fmt.Errorf("start the shell: %w", syscall.EAGAIN), false
	if over, next := g.look(t.Context(), agent.TurnOutcome{}); over != "" || !strings.Contains(next, "could not start it: start the shell: resource temporarily unavailable") {
		t.Errorf("when the check could not start: over %q, next %q", over, next)
	}
	starts = errors.New("there is no OS sandbox to run commands in")
	if over, _ := g.look(t.Context(), agent.TurnOutcome{}); !strings.Contains(over, "the check cannot run: there is no OS sandbox") {
		t.Errorf("without a sandbox: over %q", over)
	}
	starts = nil
	// What kode says to such an answer is no change of the failure.
	g.asked, g.most, code = false, 100, 1
	why := ""
	for i := range goalPatience {
		answer := []string{claim, "Tried again."}[i%2]
		outcome := agent.TurnOutcome{Steps: 5, FinalMessage: llm.Message{Content: answer}}
		if over, _ := g.look(t.Context(), outcome); over != "" {
			t.Fatalf("over after %q: %s", answer, over)
		}
		_, why = g.stuck(t.Context(), outcome)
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
	a := &app{LLMRouter: &llm.Router{}, diary: &diary{dir: t.TempDir(), session: func() string { return "s" }, now: time.Now, clean: scrubSecretsOnly}}
	var pinned *ui.GoalState
	g := &goalLoop{app: a, active: &activeSession{}, goal: "g", most: 9, began: time.Now(), ready: make(chan struct{}, 1), retries: []time.Duration{time.Hour, time.Hour},
		pin: func(st *ui.GoalState) { pinned = st }, say: func(string) { /* nobody listens */ }}
	at := func(turn int, now string) {
		t.Helper()
		if status := *a.loopStatus.Load(); pinned.Turn != turn || !strings.Contains(pinned.Now, now) || status != fmt.Sprintf("goal, turn %d of 9", turn) || a.goalState.Load() != pinned {
			t.Errorf("turn %d, %q, %s; want turn %d, %q", pinned.Turn, pinned.Now, status, turn, now)
		}
	}
	g.turnBegins(t.Context())
	at(1, "the model works on it")
	g.providerAway(true) // nobody works on it then
	at(1, "waits until the provider answers again")
	g.providerAway(false)
	at(1, "the model works on it")
	g.providerAway(true)
	g.turnFailed(errors.New("HTTP 500"))
	g.providerAway(false) // what was shown since stays
	at(1, " · broke off: HTTP 500")
	if !strings.HasPrefix(pinned.Now, "it goes on at ") || a.goalWaits() != "broke off: HTTP 500" || a.goesOn.Load() == nil {
		t.Errorf("it waits with %q, %q", pinned.Now, a.goalWaits())
	}
	if g.due != g.due.Round(0) {
		t.Error("it goes by the clock that stands still while the computer sleeps")
	}
	g.turnBegins(t.Context()) // the user has written something
	at(1, "the model goes on after an error")
	if said := a.goesOn.Load(); said != nil {
		t.Errorf("it works, and says that it %s", *said)
	}
	g.turnEnded(t.Context(), agent.TurnOutcome{Steps: 2})
	at(2, "the model goes through it once more")
	g.turnBegins(t.Context())
	g.turnFailed(errors.New("HTTP 500"))
	var numbers []int
	for _, turn := range pinned.Past {
		numbers = append(numbers, turn.Number)
	}
	if want := []int{1, 1, 2}; !slices.Equal(numbers, want) {
		t.Errorf("the turns have the numbers %v, want %v", numbers, want)
	}
	if waits := (story{happened: a.diary.read("s")}).of(diaryWait); len(waits) != 2 || waits[0].Until-waits[0].At != time.Hour.Milliseconds() {
		t.Errorf("/recap hears of the waits %+v", waits)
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
			waitForOutput(t, out, "the goal goes on at ")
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
	waitForOutput(t, out, "goal stopped · 1 turn in ")
	waitForOutput(t, out, "/goal resume goes on with it")
	send("/goal stop\r") // nothing goes on now, so it is the goal itself that shall go
	waitForOutput(t, out, "goal dropped, so /goal resume does not go on with it")
	send("/goal resume\r")
	waitForOutput(t, out, "no goal to go on with")
	send("/recap all\r")
	waitForOutput(t, out, "goal stopped, and dropped: it is done")
	if said := out.String(); strings.Contains(said[strings.LastIndex(said, "/recap all"):], "needs you") {
		t.Error("the goal that was dropped is said to need the user")
	}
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

// /goal stop ends the turn, and the goal with it. When the turn has ended by itself in the same
// moment there is none to end, and the goal went on although the user had stopped it.
func TestAGoalThatIsStoppedAsItsTurnEndsDoesNotGoOn(t *testing.T) {
	t.Parallel()
	for name, ends := range map[string]func(g *goalLoop){
		"with an error": func(g *goalLoop) { g.turnFailed(errors.New("HTTP 500")) },
		"well":          func(g *goalLoop) { g.turnEnded(t.Context(), agent.TurnOutcome{Steps: 2}) },
	} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprint(name, late), func(t *testing.T) {
				t.Parallel()
				a, said := &app{LLMRouter: &llm.Router{}}, ""
				g := &goalLoop{app: a, active: &activeSession{}, goal: "g", began: time.Now(), ready: make(chan struct{}, 1), retries: llm.LaterTries,
					pin: func(*ui.GoalState) { /* nobody looks */ }, say: func(line string) { said = line }}
				r := &repl{app: a, goal: g, opts: cliOptions{Interrupt: func() { /* there is no turn to end */ }}, mover: &mover{}}
				g.turnBegins(t.Context())
				if late {
					ends(g)
				}
				r.besideTurn(t.Context(), "/goal stop", true)()
				if !late {
					ends(g)
				}
				select {
				case <-g.Ready():
				default:
					t.Fatal("nothing has it looked at")
				}
				if line, ok := g.Take(); ok || g.goal != "" || !strings.HasPrefix(said, "goal stopped") {
					t.Errorf("it goes on with %q, and says %q", line.text, said)
				}
			})
		}
	}
}

// The line above the box says which turn is at work. One that was begun has cost what it did, so the end
// counts it as well, and does not count the next one that kode only waits to begin.
func TestTheEndOfAGoalCountsTheTurnsThatWereBegun(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		does func(g *goalLoop)
		want string
	}{
		"in its first turn":          {func(g *goalLoop) { g.turnBegins(t.Context()) }, "goal stopped · 1 turn in "},
		"in its second turn":         {func(g *goalLoop) { g.turns = 1; g.turnBegins(t.Context()) }, "goal stopped · 2 turns in "},
		"after a turn broke off":     {func(g *goalLoop) { g.turnBegins(t.Context()); g.turnFailed(errors.New("no answer")) }, "goal stopped · 1 turn in "},
		"while the second one waits": {func(g *goalLoop) { g.turnBegins(t.Context()); g.turns = 1; g.turnOver(1); g.next = "go on" }, "goal stopped · 1 turn in "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := &app{LLMRouter: &llm.Router{}, Workspace: config.WorkspacePaths{ProjectStateDir: t.TempDir()}}
			g := &goalLoop{pin: noPin, say: func(string) {}, app: a, active: &activeSession{id: "one"}, ready: make(chan struct{}, 1), retries: llm.LaterTries}
			set, err := parseGoal("all is well")
			if err != nil {
				t.Fatal(err)
			}
			if err := g.begin(set, savedGoal{Args: "all is well"}); err != nil {
				t.Fatal(err)
			}
			tc.does(g)
			if got := g.stop(); !strings.HasPrefix(got, tc.want) {
				t.Errorf("it says %q, want %q", got, tc.want)
			}

			// Later it goes on with all that it has used, and not with its turns alone.
			before, err := a.loadGoal("one")
			if err != nil {
				t.Fatal(err)
			}
			before.Took, before.Turns = 3*time.Minute, 2
			if err := g.begin(set, before); err != nil {
				t.Fatal(err)
			}
			g.turnBegins(t.Context())
			if got := g.stop(); !strings.HasPrefix(got, "goal stopped · 3 turns in 3m 0s") {
				t.Errorf("once resumed it says %q", got)
			}
		})
	}
}

func TestGoalUSDRefusesUnpricedModelAtOnce(t *testing.T) {
	t.Parallel()
	t.Run("unpriced rejected and goal without usd untouched", func(t *testing.T) {
		t.Parallel()
		url, asked := goalServer(t, "one", "two\nGOAL REACHED")
		homeDir, repoDir := newTUITestRepo(t, url, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
		send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
		send("/goal usd=1.00 make all tests pass\r")
		waitForOutput(t, out, "cannot limit this goal to $1.00")
		waitForOutput(t, out, "/model")
		waitForOutput(t, out, "without usd=")
		if got := asked(); len(got) != 0 {
			t.Fatalf("%d requests sent for an unpriced model: %q", len(got), got)
		}
		// Without usd= the same unpriced model goes on untouched.
		send("/goal x2 make all tests pass\r")
		waitForOutput(t, out, "goal reached, as the model has shown · 2 turns")
		end()
		if got := asked(); len(got) != 2 {
			t.Errorf("%d requests, want 2", len(got))
		}
	})

	t.Run("switching to an unpriced model mid-goal stops before overspending", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var models []string
		asked := make(chan struct{}, 2)
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Model string `json:"model"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			models = append(models, body.Model)
			first := len(models) == 1
			mu.Unlock()
			if first {
				asked <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, frame := range sseAnswerFrames("working on it") {
				_, _ = io.WriteString(w, frame+"\n\n")
			}
		}))
		t.Cleanup(srv.Close)
		extra := "    pricing: {input_per_1m: 1, output_per_1m: 1}\n" +
			"  choices:\n" +
			"    - provider: \"default\"\n" +
			"      model: \"free-one\"\n" +
			"      context_window: 100000\n" +
			"ui:\n  tui: fullscreen\n  prompt_suggestions: off\n"
		homeDir, repoDir := newTUITestRepo(t, srv.URL, extra)
		send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
		send("/goal usd=1.00 make all tests pass\r")
		<-asked
		send("/model free-one\r")
		waitForPlain(t, out, "model set to free-one")
		releaseOnce()
		waitForPlain(t, out, "free-one has no input and output pricing")
		waitForPlain(t, out, "goal stopped")
		end()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(models, []string{"test-main"}) {
			t.Errorf("sent requests to %q, want only [test-main]", models)
		}
	})

	t.Run("provider that reports its own cost works without static pricing", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := newFakeSSEServer(t, func(int, int) []string {
			calls.Add(1)
			return []string{
				`data: {"choices":[{"delta":{"content":"still working"}}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"cost":0.40}}`,
				`data: [DONE]`,
			}
		})
		homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
		send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
		send("hello\r")
		waitForOutput(t, out, "still working")
		send("/goal usd=0.50 make all tests pass\r")
		waitForOutput(t, out, "its limit of $0.50 is used up · 2 turns")
		end()
		if got := calls.Load(); got != 3 {
			t.Errorf("%d requests, want 3 (1 before goal + 2 at $0.40 each)", got)
		}
	})
}
