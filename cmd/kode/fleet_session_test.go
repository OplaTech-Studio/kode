package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// taskModel does what the first message of a turn says: "steps=3" reads a file
// so many times, ASK asks the user, WRITE writes out.txt, DELEGATE starts a
// sub-agent in the background, WAKE has kode wake it in an hour; then it answers
// "Did: " and the message, or what the tool returned.
type taskModel struct {
	*httptest.Server
	mu   sync.Mutex
	asks []modelAsk
	keys map[string]bool // the API keys it was given
	hold chan struct{}   // closed once answers may go out
}

type modelAsk struct {
	task    string // the message that began the turn
	results int    // of tools in the turn
	users   []string
	model   string
}

var stepsWord = regexp.MustCompile(`steps=(\d+)`)

func newTaskModel(t *testing.T) *taskModel {
	t.Helper()
	m := &taskModel{keys: map[string]bool{}, hold: make(chan struct{})}
	close(m.hold)
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string        `json:"model"`
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) == 0 { // /cost asks for the balance
			http.NotFound(w, r)
			return
		}
		ask, last := modelAsk{model: body.Model}, body.Messages[len(body.Messages)-1]
		for _, msg := range body.Messages {
			switch msg.Role {
			case llm.RoleTool:
				ask.results++
			case llm.RoleUser:
				ask.users = append(ask.users, msg.Content)
				ask.task, ask.results = msg.Content, 0
				if _, typed, told := strings.Cut(msg.Content, "</files_changed>\n\n"); told { // what others changed meanwhile
					ask.task = typed
				}
			}
		}
		m.mu.Lock()
		m.asks = append(m.asks, ask)
		m.keys[r.Header.Get("Authorization")] = true
		hold := m.hold
		m.mu.Unlock()
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
		if strings.Contains(ask.task, "digging") { // a sub-agent, for longer than the turn
			time.Sleep(200 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		delta := map[string]any{"content": "Did: " + ask.task}
		if tool, args := toolFor(ask); tool != "" {
			delta = map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprint("c", ask.results), "type": "function",
				"function": map[string]any{"name": tool, "arguments": args}}}}
		} else if last.Role == llm.RoleTool && strings.Contains(ask.task, "ASK") {
			delta["content"] = "It said: " + last.Content
		}
		frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", frame,
			`{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100}}`)
	}))
	t.Cleanup(m.Close)
	return m
}

func toolFor(ask modelAsk) (name, args string) {
	if n := stepsWord.FindStringSubmatch(ask.task); n != nil {
		if want, _ := strconv.Atoi(n[1]); ask.results < want {
			return "read_file", fmt.Sprintf(`{"path":"a.txt","offset":%d,"limit":1}`, ask.results+1)
		}
	}
	switch {
	case ask.results > 0:
	case strings.Contains(ask.task, "ASK"):
		return "ask_user", `{"questions":[{"header":"Retry","question":"Retry on 429?","options":[{"label":"Yes, retry"},{"label":"No"}]}]}`
	case strings.Contains(ask.task, "DELEGATE"):
		return "task", `{"description":"dig deep","prompt":"digging steps=1000","background":true}`
	case strings.Contains(ask.task, "WAKE"):
		return wakeToolName, `{"after_seconds":3600,"reason":"the build"}`
	case strings.Contains(ask.task, "WRITE"):
		return "write_file", `{"path":"out.txt","content":"written\n"}`
	}
	return "", ""
}

func (m *taskModel) requests(task string) (out []modelAsk) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.asks {
		if strings.Contains(a.task, task) {
			out = append(out, a)
		}
	}
	return out
}

// waitAsked waits for a request about task.
func (r *fleetRig) waitAsked(task string) {
	r.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); len(r.model.requests(task)) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("the model was not asked about %q", task)
		}
	}
}

// holdAnswers keeps the model from answering until the func it returns runs.
func (m *taskModel) holdAnswers() (release func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hold := make(chan struct{})
	m.hold = hold
	return func() { close(hold) }
}

// fleetRig has background sessions that run inside the test.
type fleetRig struct {
	t          *testing.T
	home, repo string
	model      *taskModel
	s          *supervisor
	running    sync.WaitGroup
}

func newFleetRig(t *testing.T, extra string) *fleetRig {
	t.Helper()
	r := &fleetRig{t: t, model: newTaskModel(t)}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r.home, r.repo = filepath.Join(base, "home"), filepath.Join(base, "notes")
	if err := os.MkdirAll(r.repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.repo, "a.txt"), []byte(strings.Repeat("line\n", 50)), 0o644); err != nil {
		t.Fatal(err)
	}
	writePricedProviderConfig(t, r.home, r.model.URL) // $0.003 a request
	appendConfig(t, r.home, extra)
	r.supervise()
	return r
}

// supervise starts the sessions of the rig in this process, and ends them with the test.
func (r *fleetRig) supervise() {
	r.s = newSupervisor(r.home)
	r.s.launch = r.launch
	// The process of a session is the one of the test.
	r.s.kill = func(pid int, sig syscall.Signal) error {
		r.t.Errorf("signal %v to process %d", sig, pid)
		return nil
	}
	r.s.confirm = func(context.Context, string, string, ...string) (bool, error) { return true, nil }
	r.t.Cleanup(func() {
		rows, _ := r.s.store.List(context.Background())
		for _, row := range rows {
			_, _ = r.s.stop(context.Background(), row)
		}
		r.running.Wait()
		r.s.Close()
	})
}

// launch runs the process of a session as a goroutine.
func (r *fleetRig) launch(ctx context.Context, row fleet.Session) error {
	if err := r.s.store.Launched(ctx, row.ID); err != nil {
		return err
	}
	r.running.Go(func() { _ = runBackgroundSession(context.WithoutCancel(ctx), r.home, row.ID, nil, io.Discard) })
	return nil
}

func (r *fleetRig) start(prompt string, change ...func(d *dispatch)) string {
	r.t.Helper()
	d := dispatch{opts: cliOptions{CWD: r.repo}, prompt: prompt}
	for _, c := range change {
		c(&d)
	}
	row, err := r.s.start(r.t.Context(), d)
	if err != nil {
		r.t.Fatal(err)
	}
	return row.ID
}

func (r *fleetRig) row(id string) fleet.Session {
	r.t.Helper()
	row, err := r.s.store.Find(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	return row
}

func (r *fleetRig) wait(id, what string, ok func(row fleet.Session) bool) fleet.Session {
	r.t.Helper()
	var row fleet.Session
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if row = r.row(id); ok(row) {
			return row
		}
	}
	r.t.Fatalf("session %s is not %s: %s, waits for %q: %s", id, what, row.State, row.Waiting, row.Summary)
	return row
}

func (r *fleetRig) waitState(id string, state fleet.State) fleet.Session {
	r.t.Helper()
	return r.wait(id, string(state), func(row fleet.Session) bool { return row.State == state })
}

func (r *fleetRig) send(id, text string) {
	r.t.Helper()
	if err := r.s.send(r.t.Context(), r.row(id), fleet.Message{Text: text}); err != nil {
		r.t.Fatal(err)
	}
}

// A background session that a test starts by accident is this binary with other
// arguments, and it must not run the tests.
func TestTheTestBinaryIsNoSession(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, os.Args[0], sessionCommand, "ab12").CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 3 || !strings.Contains(string(out), execMainEnv) {
		t.Errorf("it ended with %v:\n%s", err, out)
	}
}

// A session that began with a command which asks no model has no turn, and waits for a message then.
// It would seem to start for ever.
func TestASessionThatBeganWithACommandWaits(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	for _, line := range []string{"/recap", "/cost"} {
		id := r.start(line)
		if row := r.waitState(id, fleet.Idle); row.Summary != "has answered "+line+", and waits for your message" {
			t.Errorf("%s: it says %q", line, row.Summary)
		}
		r.send(id, "hello after "+line)
		r.waitState(id, fleet.Completed)
	}
}

func TestEveryPromptIsASessionOfItsOwn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	one, two := r.start("the first task steps=2"), r.start("the second task")
	a, b := r.waitState(one, fleet.Completed), r.waitState(two, fleet.Completed)
	if a.SessionID == b.SessionID || one == two {
		t.Errorf("sessions %s/%s and %s/%s", one, a.SessionID, two, b.SessionID)
	}
	if a.Name != "first task steps=2" || a.Summary != "Did: the first task steps=2" || a.Result != a.Summary || a.InTurn || !a.Alive {
		t.Errorf("the first is %+v", a)
	}
	if u := a.Usage; u.Steps != 3 || u.InputTokens != 3000 || u.OutputTokens != 300 || !u.HasCost {
		t.Errorf("its usage is %+v", u)
	}
	for _, task := range []string{"first task", "second task"} {
		for _, ask := range r.model.requests(task) {
			if len(ask.users) != 1 || !strings.Contains(ask.users[0], task) {
				t.Errorf("the model got %q for the %s", ask.users, task)
			}
		}
	}
}

func TestAQuestionIsAnsweredFromOutsideOnce(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("ASK the user")
	row := r.waitState(id, fleet.NeedsInput)
	if row.Waiting != fleet.WaitQuestion || row.Summary != "Retry on 429?" || row.Question == nil || len(row.Question.Parts[0].Options) != 2 {
		t.Fatalf("it waits for %q: %q, %+v", row.Waiting, row.Summary, row.Question)
	}
	raw, _ := json.Marshal([]ui.AskAnswer{{Header: "Retry", Question: "Retry on 429?", Selected: []string{"No"}}})
	answer := fleet.Message{Text: string(raw), QuestionID: row.Question.ID}
	if err := r.s.send(t.Context(), row, answer); err != nil {
		t.Fatal(err)
	}
	if err := r.s.send(t.Context(), row, answer); !errors.Is(err, fleet.ErrAnswered) {
		t.Errorf("a second answer: %v", err)
	}
	if row = r.waitState(id, fleet.Completed); !strings.Contains(row.Result, `"No"`) || row.Question != nil {
		t.Errorf("it went on with %q", row.Result)
	}
	if n := len(r.model.requests("ASK")); n != 2 {
		t.Errorf("%d requests", n)
	}
}

// An answer that arrives when the question is gone still says what it is about.
func TestALateAnswerNamesItsQuestion(t *testing.T) {
	t.Parallel()
	raw, _ := json.Marshal([]ui.AskAnswer{{Question: "Which one?", Selected: []string{"A", "B"}}, {Question: "Why?", Custom: "because"}})
	want := "You asked: Which one?\nMy answer: A, B\n\nYou asked: Why?\nMy answer: because"
	if got := lateAnswer(string(raw)); got != want {
		t.Errorf("late answer %q", got)
	}
}

// attached is a user at a terminal that shows a session.
type attached struct {
	t     *testing.T
	goes  context.CancelFunc // the terminal is closed
	typed chan string
	seen  *lockedTestBuf
	left  chan error
	why   string // what the session said when it let the terminal go, once left has a value
}

func (r *fleetRig) attach(id string) *attached {
	r.t.Helper()
	row, err := r.s.run(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	// One that has just left is there for the session until it has noticed, and holds up the next.
	r.wait(id, "free", func(row fleet.Session) bool { return row.AttachedBy == "" })
	ctx, goes := context.WithCancel(r.t.Context())
	a := &attached{t: r.t, goes: goes, typed: make(chan string), seen: &lockedTestBuf{}, left: make(chan error, 1)}
	go func() {
		why, err := fleet.Attach(ctx, row, fleet.Screen{
			Name: "a test", Out: a.seen, Size: func() (int, int) { return 100, 30 },
			Read: func(ctx context.Context, p []byte) (int, error) {
				select {
				case s := <-a.typed:
					return copy(p, s), nil
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			},
		})
		a.why = why
		a.left <- err
	}()
	return a
}

// The session has started without a terminal, so it asks each one that opens it whether that is a
// light one.
func TestEachTerminalIsAskedForItsBackground(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	r := newFleetRig(t, "")
	id := r.start("begin")
	r.waitAsked("begin")
	for range 2 {
		a := r.attach(id)
		waitForOutput(t, a.seen, "\x1b]11;?")
		a.goes()
		a.leaves()
	}
}

func (a *attached) leaves() {
	a.t.Helper()
	select {
	case err := <-a.left:
		if err != nil {
			a.t.Error(err)
		}
	case <-time.After(10 * time.Second):
		a.t.Fatalf("still attached; it shows\n%s", a.seen.String())
	}
}

func TestAPermissionIsGivenInTheSession(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("WRITE a file")
	row := r.waitState(id, fleet.NeedsInput)
	if row.Waiting != fleet.WaitPermission || !strings.Contains(row.Summary, "Create file · out.txt") || row.Question != nil {
		t.Fatalf("it waits for %q: %q", row.Waiting, row.Summary)
	}
	a := r.attach(id)
	waitForOutput(t, a.seen, "Do you want to create out.txt?")
	time.Sleep(dialogQuiet + 200*time.Millisecond) // a key that comes earlier is not meant for it
	a.typed <- "1"
	r.waitState(id, fleet.Completed)
	if raw, err := os.ReadFile(filepath.Join(r.repo, "out.txt")); string(raw) != "written\n" {
		t.Errorf("the file has %q, %v", raw, err)
	}
	waitForOutput(t, a.seen, "Did: WRITE a file")
	if r.row(id).AttachedBy != fmt.Sprintf("a test (process %d)", os.Getpid()) {
		t.Errorf("it is shown by %q", r.row(id).AttachedBy)
	}
	// ← goes back to where the session was opened, and the others out of kode.
	for leave, why := range map[string]string{"\x1b[D": "", "/exit\r": leftKode, "\x04": leftKode} {
		a.typed <- leave
		if a.leaves(); a.why != why {
			t.Errorf("%q: the terminal hears %q, want %q", leave, a.why, why)
		}
		if row := r.wait(id, "left alone", func(row fleet.Session) bool { return row.AttachedBy == "" }); !row.Alive {
			t.Fatalf("%q ended the session", leave)
		}
		a = r.attach(id)
		waitForOutput(t, a.seen, "Did: WRITE a file")
	}
	a.typed <- "/stop\r"
	a.leaves()
	if row := r.waitState(id, fleet.Stopped); row.Summary != "stopped by you" {
		t.Errorf("it says %q", row.Summary)
	}
}

func TestCtrlCInTheAttachedTerminalInterruptsTheTurn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	defer release()
	id := r.start("take your time")
	r.waitAsked("take your time")
	a := r.attach(id)
	waitForOutput(t, a.seen, "take your time")
	a.typed <- "\x03"
	if row := r.waitState(id, fleet.Idle); row.Summary != "interrupted by you" || !row.Alive {
		t.Errorf("it is %+v", row)
	}
}

func TestLimitsOfASession(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		limits   fleet.Limits
		requests int
		says     string
		raise    string
	}{
		"steps":         {fleet.Limits{Steps: 3}, 3, "the turn made 3 steps", "/limits steps=20"},
		"input tokens":  {fleet.Limits{InputTokens: 2500}, 3, "3000 input tokens of 2500", "/limits input=0"},
		"output tokens": {fleet.Limits{OutputTokens: 200}, 2, "200 output tokens of 200", "/limits output=5000"},
		"cost":          {fleet.Limits{CostUSD: 0.005}, 2, "spent of $0.005", "/limits cost=1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			id := r.start("walk steps=9", func(d *dispatch) { d.limits = tc.limits })
			other := r.start("another one steps=4")
			row := r.waitState(id, fleet.NeedsInput)
			if row.Waiting != fleet.WaitLimit || !strings.HasPrefix(row.Summary, "limit reached: ") || !strings.Contains(row.Summary, tc.says) {
				t.Errorf("it waits for %q: %q", row.Waiting, row.Summary)
			}
			r.waitState(other, fleet.Completed)
			if n := len(r.model.requests("walk")); n != tc.requests {
				t.Errorf("%d requests, want %d", n, tc.requests)
			}
			r.send(id, tc.raise)
			if row := r.waitState(id, fleet.Idle); row.Waiting != "" || row.Summary != "the limit is raised; a message goes on from there" {
				t.Errorf("with a higher limit it waits for %q: %q", row.Waiting, row.Summary)
			}
			r.send(id, "now steps=5")
			r.waitState(id, fleet.Completed)
			if n := len(r.model.requests("now steps=5")); n != 6 {
				t.Errorf("%d requests after the limit was raised, want 6", n)
			}
		})
	}
}

func TestASpentBudgetTakesNoNewMessage(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("walk steps=9", func(d *dispatch) { d.limits.CostUSD = 0.005 })
	r.waitState(id, fleet.NeedsInput)
	r.send(id, "go on")
	r.wait(id, "asked again", func(fleet.Session) bool { n, _ := r.s.store.Waiting(t.Context(), id); return n == 0 })
	r.waitState(id, fleet.NeedsInput)
	if n := len(r.model.requests("go on")); n != 0 {
		t.Errorf("%d requests went out over the budget", n)
	}
}

func TestSessionsWaitForASlot(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "agents:\n  max_running: 1\n")
	release := r.model.holdAnswers()
	r.start("the first")
	r.waitAsked("the first")
	second := r.start("ASK as the second")
	if row := r.waitState(second, fleet.Queued); row.Summary != "starts" {
		t.Errorf("it says %q", row.Summary)
	}
	r.wait(second, "in the queue", func(row fleet.Session) bool { return row.Summary == "waits: 1 sessions work already" })
	if n := len(r.model.requests("the second")); n != 0 {
		t.Errorf("%d requests while it waits", n)
	}
	release()
	// One that waits for the user does not keep the others from working.
	r.waitState(second, fleet.NeedsInput)
	r.waitState(r.start("the third"), fleet.Completed)
}

func TestAMessageStartsASessionThatEnded(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("remember the number 7")
	row := r.waitState(id, fleet.Completed)
	if said, err := r.s.stop(t.Context(), row); err != nil || !strings.HasPrefix(said, "stopped") {
		t.Fatal(said, err)
	}
	if said, err := r.s.stop(t.Context(), r.row(id)); err != nil || !strings.Contains(said, "does not run") {
		t.Errorf("stopped again: %q, %v", said, err)
	}
	before := r.row(id).Usage
	r.send(id, "which number?")
	r.wait(id, "done again", func(row fleet.Session) bool { return row.Summary == "Did: which number?" })
	got := r.model.requests("which number?")
	if len(got) != 1 || !slices.Equal(got[0].users, []string{"remember the number 7", "which number?"}) {
		t.Errorf("the model got %+v", got)
	}
	if now := r.row(id).Usage; now.InputTokens != before.InputTokens+1000 || now.CostUSD <= before.CostUSD {
		t.Errorf("usage %+v after %+v", now, before)
	}
}

// A session that works is started anew without losing or repeating a step.
func TestRespawnCarriesTheTurnOver(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("walk steps=5")
	r.waitAsked("walk")
	first := r.row(id)
	respawned := make(chan error, 1)
	go func() { respawned <- r.s.respawn(t.Context(), first) }()
	time.Sleep(100 * time.Millisecond) // it waits for the step that is under way
	release()
	if err := <-respawned; err != nil {
		t.Fatal(err)
	}
	r.waitState(id, fleet.Completed)
	var results []int
	for _, ask := range r.model.requests("walk") {
		results = append(results, ask.results)
	}
	if !slices.Equal(results, []int{0, 1, 2, 3, 4, 5}) {
		t.Errorf("requests after %v results", results)
	}
	if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
	if row := r.row(id); row.State != fleet.Completed || !row.Alive || len(r.model.requests("walk")) != 6 {
		t.Errorf("a session at rest became %s, alive %v", row.State, row.Alive)
	}
}

// After an update the process of a session is still the kode from before. Who opens one that waits gets
// the new one; one at work goes on as it is.
func TestASessionAtRestGetsTheKodeThatOpensIt(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	r.waitState(id, fleet.Completed)
	began := func() (n int) {
		t.Helper()
		events, err := r.s.store.Events(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.Kind == "started" {
				n++
			}
		}
		return n
	}
	old := func() {
		t.Helper()
		l := launchOf(r.row(id))
		l.Program = ""
		raw, err := json.Marshal(l)
		if err == nil {
			err = r.s.store.SetLaunch(t.Context(), id, raw, false)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	renew := func(what string, want int) {
		t.Helper()
		if err := r.s.renew(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		if n := began(); n != want {
			t.Errorf("%s: %d processes began, want %d", what, n, want)
		}
	}
	renew("the same kode", 1)
	old()
	renew("another one", 2)
	renew("once more", 2)
	w := r.webOf()
	for _, step := range []struct {
		within string
		want   int
	}{{id, 2}, {"", 3}} { // the process that serves the page would take it along
		old()
		w.within = step.within
		r.follow(w, id).wait("the answer", answered("begin"))
		if n := began(); n != step.want {
			t.Errorf("on the page that %q serves: %d processes began, want %d", step.within, n, step.want)
		}
	}
	release := r.model.holdAnswers()
	r.send(id, "go on")
	r.waitAsked("go on")
	old()
	renew("at work", 3)
	release()
	r.wait(id, "done", func(row fleet.Session) bool { return r.model.heard("go on") && row.State == fleet.Completed })
}

func TestAWaitingSessionIsRespawnedWithItsTurn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "agents:\n  max_running: 1\n")
	release := r.model.holdAnswers()
	r.start("the first")
	r.waitAsked("the first")
	id := r.start("the second")
	r.wait(id, "in the queue", func(row fleet.Session) bool { return strings.HasPrefix(row.Summary, "waits") })
	if err := r.s.respawn(t.Context(), r.row(id)); err != nil {
		t.Fatal(err)
	}
	release()
	r.waitState(id, fleet.Completed)
	if got := r.model.requests("the second"); len(got) != 1 || len(got[0].users) != 1 {
		t.Errorf("the model got %+v", got)
	}
}

// What the user has sent from the phone while kode works stands at the terminal, too, until kode reads it.
func TestAWaitingMessageFromElsewhereStandsInTheTerminal(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("look steps=1")
	r.waitAsked("look steps=1")
	a := r.attach(id)
	waitForPlain(t, a.seen, "esc to stop")
	r.send(id, "and the tests")
	waitForPlain(t, a.seen, "from another screen: and the tests · sending at the next step")
	release()
	waitForPlain(t, a.seen, "> and the tests")
	r.waitState(id, fleet.Completed)
	mark := len(a.seen.String())
	a.typed <- "\x0c" // everything is drawn again
	waitForPlain(t, a.seen, "for shortcuts")
	if got := plainOutput(a.seen.String()[mark:]); strings.Contains(got, "from another screen") {
		t.Errorf("it waits still, although it was read:\n%s", got)
	}
	a.typed <- pressLeft
	a.leaves()
}

// The view cannot be switched there, and so /help took it for the classic one and left out its keys.
func TestTheHelpInTheBackgroundHasTheKeysOfItsView(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("a short one")
	r.waitState(id, fleet.Completed)
	a := r.attach(id)
	a.typed <- "/help\r"
	waitForPlain(t, a.seen, "⎿ commands:")
	a.typed <- "\x1b[1;5F" // ctrl+end, as the page shows its beginning
	waitForPlain(t, a.seen, "jump to the top or the bottom")
	a.typed <- "/tui\r"
	waitForPlain(t, a.seen, "screen: fullscreen")
	a.typed <- "/tui classic\r"
	waitForPlain(t, a.seen, "keeps its screen")
	a.typed <- pressLeft
	a.leaves()
}

func TestAnIdleProcessEndsAndTheSessionStays(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "agents:\n  idle_exit: 400ms\n")
	id := r.start("a short one")
	row := r.wait(id, "without a process", func(row fleet.Session) bool { return row.State == fleet.Completed && !row.Alive })
	if row.Summary != "Did: a short one" || row.InTurn {
		t.Errorf("it is %+v", row)
	}
	a := r.attach(id) // which starts it, and keeps it
	waitForOutput(t, a.seen, "Did: a short one")
	time.Sleep(time.Second)
	if !r.row(id).Alive {
		t.Error("it ended although a terminal shows it")
	}
	a.typed <- pressLeft
	a.leaves()
	r.wait(id, "without a process", func(row fleet.Session) bool { return !row.Alive })
	r.send(id, "one more")
	r.wait(id, "done", func(row fleet.Session) bool { return row.Summary == "Did: one more" })
}

// A turn may take longer than a session may rest. Between its end and the next prompt the
// process seemed to have rested since the prompt before the turn, and ended, at times
// before the result was written.
func TestTheRestOfASessionBeginsWithTheEndOfItsTurn(t *testing.T) {
	t.Parallel()
	store := fleet.Open(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	b := &bgSession{store: store, id: "none", ctx: t.Context(), errs: io.Discard, open: true,
		now: fleet.Report{State: fleet.Working, InTurn: true}, restedAt: time.Now().Add(-time.Hour)}
	b.publish(fleet.Report{State: fleet.Completed})
	if b.hasRested(t.Context(), time.Minute) {
		t.Error("it has rested for a minute as soon as the turn is over")
	}
}

// A process decides to end while there is nothing to do. What wakes the session in that moment waits
// for the decision, and keeps the process up once it is taken: its turn was cut off otherwise.
func TestASessionDoesNotRestAsItWakes(t *testing.T) {
	t.Parallel()
	b := &bgSession{ctx: t.Context(), errs: io.Discard, open: true, restedAt: time.Now().Add(-time.Hour)}
	taken, over := make(chan struct{}), make(chan struct{})
	l := &promptLoop{app: &app{background: b}, sources: []wakeSource{newBackgroundWake(func() []string {
		close(taken)
		return []string{"a command has ended"}
	}, &pace{now: time.Now, same: samePatience})}}
	b.telling.Lock() // as hasRested does while it looks
	go func() {
		defer close(over)
		_, _ = l.takeWoken()
	}()
	select {
	case <-taken:
		t.Error("something is taken while the process decides to end")
	case <-time.After(50 * time.Millisecond):
	}
	b.telling.Unlock()
	<-over
	if b.hasRested(t.Context(), time.Minute) {
		t.Error("it ends with what it has just taken")
	}
}

// The registry may be busy for longer than a write waits. A turn that was over then seemed
// cut off, once its process had rested.
func TestASessionDoesNotRestBeforeTheRegistryKnowsItsEnd(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	store := fleet.Open(home)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Create(t.Context(), fleet.Session{ID: "aa11", SessionID: "x", State: fleet.Working, InTurn: true, Launch: json.RawMessage(`{}`)}, nil); err != nil {
		t.Fatal(err)
	}
	lazy := sqlite.NewLazy(filepath.Join(home, "fleet.db"), fleet.Migrations())
	t.Cleanup(func() { _ = lazy.Close() })
	db, err := lazy.DB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	change := func(stmt string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	b := &bgSession{store: store, id: "aa11", ctx: t.Context(), errs: io.Discard, open: true, now: fleet.Report{State: fleet.Working, InTurn: true}, repl: &repl{app: &app{}}}
	change(`CREATE TRIGGER busy BEFORE UPDATE OF state ON sessions BEGIN SELECT RAISE(ABORT, 'busy'); END`)
	b.publish(fleet.Report{State: fleet.Completed, Summary: "done"})
	if b.hasRested(t.Context(), 0) {
		t.Error("it rests although its turn seems to go on")
	}
	change(`DROP TRIGGER busy`)
	if !b.hasRested(t.Context(), 0) {
		t.Error("it does not rest once the registry knows")
	}
	if row, err := store.Find(t.Context(), "aa11"); err != nil || row.State != fleet.Completed || row.InTurn {
		t.Errorf("the registry has %+v, %v", row, err)
	}
}

// Startup can take longer than idle_exit on a loaded machine. The idle clock
// starts once the session has opened, not before prepare finishes.
func TestTheRestOfASessionBeginsOnceItOpens(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home, repo := filepath.Join(base, "home"), filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	store := fleet.Open(home)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Create(t.Context(), fleet.Session{ID: "aa11", SessionID: "x", State: fleet.Completed, Summary: "done", Launch: json.RawMessage(`{}`)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Up(t.Context(), "aa11", fleet.Process{PID: os.Getpid(), Socket: "/tmp/s", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	writePricedProviderConfig(t, home, "http://127.0.0.1:1")
	inst, err := newApp(cliOptions{CWD: repo, HomeDir: home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	if err := inst.attachTools(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	sess, loop, err := inst.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatal(err)
	}
	r := &repl{app: inst, session: sess, loop: loop, active: newActiveSession(), renderer: ui.NewRenderer(io.Discard, ui.NewStyles(true))}
	b := &bgSession{
		store: store, id: "aa11", ctx: t.Context(), errs: io.Discard, repl: r,
		host: &fleet.Host{Feed: fleet.NewFeed()}, restedAt: time.Now().Add(-time.Hour),
	}
	b.opened(r)
	if b.hasRested(t.Context(), time.Minute) {
		t.Error("the session rested immediately after opening")
	}
}

// Once hasRested closes a session for idle exit, a racing turn publication must
// not mark it InTurn in the registry, which would make it look cut off mid-turn.
func TestASessionThatHasRestedPublishesNoTurn(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	store := fleet.Open(home)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Create(t.Context(), fleet.Session{ID: "aa11", SessionID: "x", State: fleet.Completed, Summary: "done", Launch: json.RawMessage(`{}`)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Up(t.Context(), "aa11", fleet.Process{PID: os.Getpid(), Socket: "/tmp/s", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	writePricedProviderConfig(t, home, "http://127.0.0.1:1")
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	inst, err := newApp(cliOptions{CWD: repo, HomeDir: home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	b := &bgSession{
		store: store, id: "aa11", ctx: t.Context(), errs: io.Discard, open: true,
		now: fleet.Report{State: fleet.Completed, Summary: "done"}, restedAt: time.Now().Add(-time.Hour),
		repl: &repl{app: inst},
	}
	if !b.hasRested(t.Context(), time.Minute) {
		t.Fatal("expected the idle session to rest")
	}
	b.works(fleet.Working, "", "Thinking")
	if row, err := store.Find(t.Context(), "aa11"); err != nil || row.InTurn || row.State != fleet.Completed {
		t.Errorf("registry after late works = %+v, %v; want Completed and not InTurn", row, err)
	}
}

// Idle exit must not end a process while the registry still holds a state that
// Session.honest treats as cut off (such as WaitBlocked before follow ticks).
func TestASessionDoesNotRestWhileMarkedAtWork(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		report    fleet.Report
		wantRests bool
	}{
		{"blocked with other work", fleet.Report{State: fleet.NeedsInput, Waiting: fleet.WaitBlocked, Summary: "blocked: Look one"}, false},
		{"working beside turn", fleet.Report{State: fleet.Working, Summary: "team works"}, false},
		{"queued before turn", fleet.Report{State: fleet.Queued, Summary: "queued"}, false},
		{"waiting for user only", fleet.Report{State: fleet.NeedsInput, Waiting: fleet.WaitLimit, Summary: "blocked: Look one"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			store := fleet.Open(home)
			t.Cleanup(func() { _ = store.Close() })
			if err := store.Create(t.Context(), fleet.Session{ID: "aa11", SessionID: "x", State: tc.report.State, Waiting: tc.report.Waiting, Summary: tc.report.Summary, Launch: json.RawMessage(`{}`)}, nil); err != nil {
				t.Fatal(err)
			}
			if err := store.Up(t.Context(), "aa11", fleet.Process{PID: os.Getpid(), Socket: "/tmp/s", Key: "k"}); err != nil {
				t.Fatal(err)
			}
			writePricedProviderConfig(t, home, "http://127.0.0.1:1")
			repo := filepath.Join(home, "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			inst, err := newApp(cliOptions{CWD: repo, HomeDir: home})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inst.Close() })
			b := &bgSession{
				store: store, id: "aa11", ctx: t.Context(), errs: io.Discard, open: true,
				now: tc.report, ended: tc.report, restedAt: time.Now().Add(-time.Hour),
				repl: &repl{app: inst, active: newActiveSession()},
			}
			if got := b.hasRested(t.Context(), time.Minute); got != tc.wantRests {
				t.Errorf("hasRested = %v, want %v", got, tc.wantRests)
			}
		})
	}
}

// comingUp adds a session whose process has the lease and is not up. earlier is
// the process that crashed before it, or 0.
func (r *fleetRig) comingUp(earlier int) (row fleet.Session, release func()) {
	r.t.Helper()
	row = fleet.Session{ID: "aa11", SessionID: "x", Name: "coming up", Origin: r.repo, CWD: r.repo, State: fleet.Queued, Mode: "default",
		Launch: json.RawMessage(`{"mode":"default"}`)}
	err := r.s.store.Create(r.t.Context(), row, &fleet.Message{Text: "do it"})
	if err == nil && earlier != 0 {
		err = r.s.store.Up(r.t.Context(), row.ID, fleet.Process{PID: earlier, Birth: "long ago", Socket: "gone", Key: "key"})
	}
	dir := r.s.store.Dir(row.ID)
	if err = errors.Join(err, r.s.store.Launched(r.t.Context(), row.ID), os.MkdirAll(dir, 0o700)); err != nil {
		r.t.Fatal(err)
	}
	// The lock alone, as at the moment the lease changes hands.
	if release, err = config.TryLockDir(dir); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(release)
	return row, release
}

// Between taking the lease and saying where it can be reached, a process is not
// known. A signal then would go to the process group of whoever asks (0), or to
// a stranger that has the number of the process before.
func TestNoSignalGoesToAProcessThatIsNotUp(t *testing.T) {
	t.Parallel()
	for name, earlier := range map[string]int{"never up before": 0, "after a crash": os.Getpid()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "") // a signal fails the test
			row, release := r.comingUp(earlier)
			stopped := make(chan string, 1)
			go func() {
				said, err := r.s.stop(t.Context(), r.row(row.ID))
				stopped <- fmt.Sprint(said, err)
			}()
			if _, err := r.s.remove(t.Context(), r.row(row.ID)); err == nil {
				t.Error("a session that comes up was removed")
			}
			resumer := &app{fleet: r.s.store}
			if held, ok := errors.AsType[errHeld](resumer.holdTranscript(t.Context(), row.SessionID)); !ok || !strings.Contains(held.Error(), "kode attach aa11") {
				t.Errorf("a session that comes up could be resumed: %v", held)
			}
			select {
			case got := <-stopped:
				t.Fatalf("it was not up, and: %s", got)
			case <-time.After(time.Second):
			}
			release()
			if err := r.launch(t.Context(), row); err != nil {
				t.Fatal(err)
			}
			if got := <-stopped; got != "stopped coming up<nil>" || r.row(row.ID).Alive {
				t.Errorf("%s, alive %v", got, r.row(row.ID).Alive)
			}
		})
	}
}

func TestAnUntrustedWorkspaceStartsNothing(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	d := dispatch{opts: cliOptions{CWD: r.repo}, prompt: "do it"}
	asked := 0
	r.s.confirm = nil
	if _, err := r.s.start(t.Context(), d); err == nil || !strings.HasPrefix(err.Error(), "Workspace not trusted") {
		t.Errorf("without a terminal: %v", err)
	}
	answer := false
	r.s.confirm = func(_ context.Context, _, question string, _ ...string) (bool, error) {
		asked++
		if !strings.Contains(question, "trust") {
			t.Errorf("asked %q", question)
		}
		return answer, nil
	}
	if _, err := r.s.start(t.Context(), d); !errors.Is(err, notTrustedError{}) {
		t.Errorf("after a no: %v", err)
	}
	if !r.s.store.Empty() || len(r.model.requests("")) != 0 {
		t.Error("something was started")
	}
	answer = true
	r.waitState(r.start("do it"), fleet.Completed)
	r.s.confirm = nil // the answer is kept
	r.waitState(r.start("do it again"), fleet.Completed)
	if asked != 2 {
		t.Errorf("asked %d times", asked)
	}
}

// Without a provider a session would show the setup to nobody.
func TestNothingStartsBeforeTheSetup(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	r := newFleetRig(t, "")
	r.trusts()
	if err := os.Remove(filepath.Join(r.home, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.start(t.Context(), dispatch{opts: cliOptions{CWD: r.repo}, prompt: "do it"}); err == nil || !strings.Contains(err.Error(), "kode init") {
		t.Errorf("started: %v", err)
	}
	if !r.s.store.Empty() {
		t.Error("something was started")
	}
}

func TestAutoModeIsNamedOrConfirmed(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "permissions:\n  default_mode: auto\n")
	r.waitState(r.start("trusted now"), fleet.Completed)
	r.s.confirm = nil
	d := dispatch{opts: cliOptions{CWD: r.repo}, prompt: "do it"}
	if _, err := r.s.start(t.Context(), d); err == nil || !strings.Contains(err.Error(), "--permission-mode auto") {
		t.Errorf("auto by default: %v", err)
	}
	id := r.start("do it", func(d *dispatch) { d.opts.PermissionMode = "auto" })
	if row := r.waitState(id, fleet.Completed); row.Mode != "auto" || !row.Unwatched {
		t.Errorf("mode %s, unwatched %v", row.Mode, row.Unwatched)
	}
	events, err := r.s.store.Events(t.Context(), id)
	if err != nil || !strings.Contains(events[0].Detail, "agreed to without watching") {
		t.Errorf("events %+v, %v", events, err)
	}
	id = r.start("only look", func(d *dispatch) { d.opts.PermissionMode = "plan" })
	if row := r.waitState(id, fleet.Completed); row.Mode != "plan" || row.Unwatched {
		t.Errorf("mode %s, unwatched %v", row.Mode, row.Unwatched)
	}
}

// What a repository asks for in its own settings starts nothing.
func TestAProjectCannotRaiseItsSessions(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.waitState(r.start("trusted now"), fleet.Completed)
	for _, settings := range []string{"permissions:\n  default_mode: auto\n", "agents:\n  max_running: 99\n"} {
		if err := os.WriteFile(filepath.Join(r.repo, ".kode.yaml"), []byte(settings), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.start(t.Context(), dispatch{opts: cliOptions{CWD: r.repo}, prompt: "do it"}); err == nil || !strings.Contains(err.Error(), "project config") {
			t.Errorf("with %q: %v", settings, err)
		}
	}
	if rows, err := r.s.store.List(t.Context()); len(rows) != 1 || err != nil {
		t.Errorf("%d sessions, %v", len(rows), err)
	}
}

func TestTheNextProcessIsNeverMorePermissive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ launched, last, want string }{
		{"default", "default", "default"}, {"default", "auto", "default"}, {"plan", "acceptEdits", "plan"},
		{"auto", "plan", "plan"}, {"auto", "auto", "auto"}, {"acceptEdits", "auto", "acceptEdits"}, {"acceptEdits", "default", "default"},
	} {
		opts, err := sessionOptions("", fleet.Session{Launch: json.RawMessage(`{"mode":"` + tc.launched + `"}`), Mode: tc.last})
		if err != nil || opts.PermissionMode != tc.want {
			t.Errorf("launched in %s and last in %s: %s, %v; want %s", tc.launched, tc.last, opts.PermissionMode, err, tc.want)
		}
	}
}

func TestLaunchSettingsReachTheNextProcess(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	path := filepath.Join(r.home, "config.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const choice = "models:\n  choices:\n    - {model: other, provider: default, context_window: 64000, pricing: {input_per_1m: 1, output_per_1m: 1}, efforts: [low, high]}\n"
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "models:\n", choice, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(filepath.Dir(r.repo), "extra")
	if err := os.Mkdir(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	id := r.start("begin", func(d *dispatch) {
		d.opts.ModelOverride, d.opts.EffortOverride, d.opts.AddDirs = "other", "low", []string{extra}
		d.opts.DisallowedTools, d.opts.AppendSystemPrompt = []string{"web"}, "Be brief."
		d.name = "mine"
	})
	row := r.waitState(id, fleet.Completed)
	if row.Name != "mine" || row.Model != "other" || row.Effort != "low" {
		t.Errorf("started as %+v", row)
	}
	opts, err := sessionOptions(r.home, row)
	if err != nil || opts.ModelOverride != "other" || opts.EffortOverride != "low" || !slices.Equal(opts.AddDirs, []string{extra}) ||
		!slices.Equal(opts.DisallowedTools, []string{"web"}) || opts.AppendSystemPrompt != "Be brief." {
		t.Errorf("the next process gets %+v, %v", opts, err)
	}
}

func TestATranscriptHasOneWriter(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("in the background")
	row := r.waitState(id, fleet.Completed)
	var out, errOut bytes.Buffer
	resume := cliOptions{HomeDir: r.home, CWD: r.repo, ResumeSession: row.SessionID, PrintPrompt: "hi"}
	err := runApp(t.Context(), resume, strings.NewReader(""), &out, &errOut)
	if held, ok := errors.AsType[errHeld](err); !ok || !strings.Contains(held.Error(), "kode attach "+id) {
		t.Errorf("resumed: %v", err)
	}
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	// A process that was started for it and does not have the lease yet counts.
	if err := r.s.store.Launched(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, ok := errors.AsType[errHeld]((&app{fleet: r.s.store}).holdTranscript(t.Context(), row.SessionID)); !ok {
		t.Error("it was taken from the process that starts")
	}
	if err := r.s.store.Down(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	send, screen, end := openSession(t, cliOptions{HomeDir: r.home, CWD: r.repo, ResumeSession: row.SessionID})
	waitForOutput(t, screen, "resumed session")
	if _, err := r.s.run(t.Context(), id); err == nil || !strings.Contains(err.Error(), "open in another terminal") {
		t.Errorf("its process started beside: %v", err)
	}
	send("/clear\r") // from here on it is another conversation
	waitForOutput(t, screen, "conversation history cleared")
	if _, err := r.s.run(t.Context(), id); err != nil {
		t.Errorf("after /clear: %v", err)
	}
	end()
}

// What the processes before used is in the store and in the registry. It must
// not be added to itself when the next one takes over both.
func TestARestartCountsNoTokenTwice(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	a, err := newApp(cliOptions{HomeDir: r.home, CWD: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	id := r.start("the first task")
	row := r.waitState(id, fleet.Completed)
	for turn := range 3 {
		if _, err := r.s.stop(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		before := row.Usage.InputTokens
		r.send(id, fmt.Sprintf("the next task %d", turn))
		row = r.wait(id, "done with the next task", func(now fleet.Session) bool {
			return now.State == fleet.Completed && now.Usage.InputTokens > before
		})
		if saved, err := a.Sessions.Find(t.Context(), r.repo, row.SessionID); err != nil || saved.Usage.InputTokens != row.Usage.InputTokens {
			t.Errorf("after restart %d the store has %d input tokens, the registry %d, %v", turn+1, saved.Usage.InputTokens, row.Usage.InputTokens, err)
		}
	}
}

// Whoever looks at what a terminal waits for sees one question or the next, and never none in
// between: the session would leave "Needs you" for a moment, and the phone be told twice.
func TestWhatATerminalAsksIsSeenWhole(t *testing.T) {
	t.Parallel()
	a := &app{Workspace: config.WorkspacePaths{ProjectStateDir: t.TempDir()}, Logger: zap.NewNop()}
	mark := a.openMark("one")
	if err := os.Mkdir(filepath.Dir(mark), 0o700); err != nil {
		t.Fatal(err)
	}
	a.marked, a.unmark = "one", func() { /* a kode that is killed while it asks gives nothing back */ }
	a.sayOpen(openSays{Waits: fleet.WaitQuestion, Summary: "of the one before"})
	a.marked, a.unmark = "", nil
	if a.markOpen("one") {
		t.Fatal("somebody else has it")
	}
	defer a.markOpen("")
	if row, open := inTerminal(fleet.Session{State: fleet.Completed}, mark); !open || row.State != fleet.Completed {
		t.Errorf("before it asks: open %v, %s: %q", open, row.State, row.Summary)
	}
	asks := []string{"short", strings.Repeat("a longer one ", 60)}
	a.sayOpen(openSays{Waits: fleet.WaitQuestion, Summary: asks[0]})
	over := make(chan struct{})
	var writing sync.WaitGroup
	writing.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-over:
				return
			default:
				a.sayOpen(openSays{Waits: fleet.WaitQuestion, Summary: asks[i%2]})
			}
		}
	})
	for range 20000 {
		if row, open := inTerminal(fleet.Session{State: fleet.Completed}, mark); !open || row.State != fleet.NeedsInput || !slices.Contains(asks, row.Summary) {
			t.Errorf("open %v, %s: %q", open, row.State, row.Summary)
			break
		}
	}
	close(over)
	writing.Wait()
	a.turnsRunning.Add(1) // the turn goes on with the answer, and the phone said only that it is open
	a.worksHere()
	if row, open := inTerminal(fleet.Session{State: fleet.Completed}, mark); !open || row.State != fleet.Working {
		t.Errorf("after the answer: open %v, %s", open, row.State)
	}
	a.turnsRunning.Add(-1)
	a.worksHere()
	if row, open := inTerminal(fleet.Session{State: fleet.Completed}, mark); !open || row.State != fleet.Completed {
		t.Errorf("after the turn: open %v, %s", open, row.State)
	}
}

func TestATranscriptIsGivenBackWhenAnotherIsResumed(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	one, two := r.start("the first task"), r.start("the second task")
	rows := map[string]fleet.Session{}
	for _, id := range []string{one, two} {
		rows[id] = r.waitState(id, fleet.Completed)
		if _, err := r.s.stop(t.Context(), rows[id]); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	inst, err := newApp(cliOptions{HomeDir: r.home, CWD: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	inst.fleet = r.s.store
	free := func(id string) bool {
		release, err := r.s.store.Hold(ctx, id)
		if err == nil {
			release()
		}
		return err == nil
	}
	for _, step := range []struct {
		transcript string
		one, two   bool // whether a process could have it afterwards
	}{
		{rows[one].SessionID, false, true},
		{rows[one].SessionID, false, true}, // the one that is open
		{rows[two].SessionID, true, false},
		{"not one of the background", true, true},
		{rows[one].SessionID, false, true},
	} {
		if err := inst.holdTranscript(ctx, step.transcript); err != nil {
			t.Fatalf("resume %s: %v", step.transcript, err)
		}
		if a, b := free(one), free(two); a != step.one || b != step.two {
			t.Errorf("after %s the sessions are free: %v and %v, want %v and %v", step.transcript, a, b, step.one, step.two)
		}
	}
	inst.fleet = nil // the rig closes it
}

func TestFlagsOfBackgroundSessions(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]string{
		"--bg|fix the test":               "start fix the test",
		"--background|fix":                "start fix",
		"--bg|fix|--name|x|--max-steps|3": "start fix name=x steps=3",
		"--name|x|--bg|--model|m|fix it":  "start fix it name=x model=m",
		"--bg|--|--bg is a flag|--name":   "start --bg is a flag --name",
		"explain what --bg does":          "prompt explain what --bg does",
		"--bg|explain --bg":               "start explain --bg",
		"--bg|-p|x":                       "--bg cannot be combined with -p/--print",
		"-p|x|--bg":                       "--bg cannot be combined with -p/--print",
		"--bg":                            "--bg needs a prompt: kode --bg \"fix the login test\"",
		"--bg|--resume|abc|x":             "--bg starts a new session; to move one there, open it and type /bg",
		"--name|x|hello":                  "--name, --max-input-tokens, --max-output-tokens and --max-time need --bg",
		"--bg|--max-time|30m|--max-input-tokens|5000|x": "start x input=5000 time=30m0s",
		"--bg|--max-time|soon|x":                        `invalid value "soon" for --max-time: time=soon: want a duration such as 30m, or 0 for no limit`,
		"--bg|fix|--max-time|soon":                      `invalid value "soon" for --max-time: time=soon: want a duration such as 30m, or 0 for no limit`,
		"agents":                                        "agents",
		"agents|--json|--all|--cwd|/x":                  "agents json all cwd=/x",
		"agents|--all":                                  "--all needs --json; the view shows every session",
		"agents|fix it":                                 "usage: kode agents [--cwd <dir>] [--json] [--all]; kode --bg \"<prompt>\" starts a session",
		"agents|--permission-mode|god":                  `--permission-mode "god": want one of default, acceptEdits, auto, plan, bypassPermissions`,
		"attach|ab12":                                   "attach ab12",
		"stop|ab12":                                     "stop ab12",
		"stop|the|server":                               "usage: kode stop <id or name>; a prompt that begins with this word needs quotes: kode \"stop ...\"",
		"rm":                                            "usage: kode rm <id or name>; a prompt that begins with this word needs quotes: kode \"rm ...\"",
		"stop the server":                               "prompt stop the server",
		"agent":                                         "there is no kode agent; did you mean kode agents?",
		"log":                                           "there is no kode log; did you mean kode logs <id>?",
		"list the files":                                "prompt list the files",
	} {
		opts, isFleet, err := parseFleetCommand(strings.Split(line, "|"))
		if !isFleet {
			opts, err = parseFlags(strings.Split(line, "|"))
		}
		if got := describeFleetFlags(opts, err); got != want {
			t.Errorf("kode %s:\n got %s\nwant %s", line, got, want)
		}
	}
}

func describeFleetFlags(opts cliOptions, err error) string {
	if err != nil {
		return err.Error()
	}
	f := opts.Fleet
	parts := []string{f.command, f.target, opts.InitialPrompt}
	switch {
	case f.start:
		parts[0] = "start"
	case f.command == "" || !slices.Contains(append(fleetCommands, "agents"), f.command):
		parts[0] = "prompt"
	}
	add := func(ok bool, text string) {
		if ok {
			parts = append(parts, text)
		}
	}
	add(f.json, "json")
	add(f.all, "all")
	add(opts.CWD != "", "cwd="+opts.CWD)
	add(f.name != "", "name="+f.name)
	add(opts.ModelOverride != "", "model="+opts.ModelOverride)
	add(opts.MaxSteps > 0, fmt.Sprint("steps=", opts.MaxSteps))
	add(f.limits.InputTokens > 0, fmt.Sprint("input=", f.limits.InputTokens))
	add(f.limits.Time > 0, "time="+time.Duration(f.limits.Time).String())
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " ")
}

// Two sessions with the same task are told apart by when the second one began. A name that the user
// gives stays as it is.
func TestSessionsWithTheSameTaskHaveTheirOwnNames(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	names := map[string]bool{}
	for range 3 {
		names[r.row(r.start("fix the login test")).Name] = true
	}
	if len(names) != 3 || !names["fix the login test"] {
		t.Errorf("they are called %v", names)
	}
	for name := range names {
		if !regexp.MustCompile(`^fix the login test( · (\d\d:\d\d|[0-9a-f]{6}))?$`).MatchString(name) {
			t.Errorf("one is called %q", name)
		}
	}
	for range 2 {
		if name := r.row(r.start("fix it", func(d *dispatch) { d.name = "bob" })).Name; name != "bob" {
			t.Errorf("bob is called %q", name)
		}
	}
}

func TestNamesComeFromThePrompt(t *testing.T) {
	t.Parallel()
	for prompt, want := range map[string]string{
		"Please fix the login test\nIt fails since Monday":                                                    "fix the login test",
		"can you add a dark mode toggle to the settings?":                                                     "add a dark mode toggle to the settings",
		"please go through the guide and find the pages that still show the old name of the command":          "go through the guide and find the pages that still show the",
		`/goal check="test -f done.txt && grep -q \"a b\" done.txt" x9 usd=2 giỏ hàng không nhận số lượng âm`: "giỏ hàng không nhận số lượng âm",
		"/goal the shop is open\nand sells bread":                                                             "shop is open",
		"/goal": "/goal",
		"/swarm members=3 usd=1.5 compare the three libraries": "compare the three libraries",
		"/teamwork build a shop":                               "build a shop",
		"/loop 10m x6 is the build green?":                     "is the build green",
		"the":                                                  "the",
		"sửa lỗi đăng nhập":                                    "sửa lỗi đăng nhập",
		strings.Repeat("x", 90):                                strings.Repeat("x", maxNameRunes),
		"/review the code.":                                    "/review the code",
		"  ":                                                   "session",
	} {
		if got := nameFromPrompt(prompt); got != want {
			t.Errorf("%q is called %q, want %q", prompt, got, want)
		}
	}
}

func TestTheJSONOfSessions(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	done := r.start("done soon", func(d *dispatch) { d.limits = fleet.Limits{Steps: 60, CostUSD: 1, Time: time.Minute} })
	r.waitState(done, fleet.Completed)
	asks := r.start("ASK it")
	r.waitState(asks, fleet.NeedsInput)
	list := func(all bool) (out []map[string]any, raw string) {
		t.Helper()
		var buf bytes.Buffer
		if err := r.s.printJSON(t.Context(), cliOptions{Fleet: fleetOptions{all: all}}, &buf); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
			t.Fatalf("%v:\n%s", err, buf.String())
		}
		return out, buf.String()
	}
	if open, _ := list(false); len(open) != 1 || open[0]["id"] != asks || open[0]["waitingFor"] != "question" || open[0]["summary"] != "Retry on 429?" {
		t.Errorf("without --all: %v", open)
	}
	all, raw := list(true)
	if len(all) != 2 {
		t.Fatalf("%d sessions", len(all))
	}
	got := all[1]
	for key, want := range map[string]any{
		"id": done, "name": "done soon", "cwd": r.repo, "worktree": nil, "kind": "background", "state": "completed", "process": "alive",
		"waitingFor": nil, "model": "default/test-main", "permissionMode": "default",
	} {
		if got[key] != want {
			t.Errorf("%s is %v, want %v", key, got[key], want)
		}
	}
	if u := got["usage"].(map[string]any); u["inputTokens"] != 1000.0 || u["outputTokens"] != 100.0 || u["estimatedCostUsd"] == nil {
		t.Errorf("usage %v", u)
	}
	if b := got["budget"].(map[string]any); b["maxCostUsd"] != 1.0 || b["maxSteps"] != 60.0 || b["maxSeconds"] != 60.0 {
		t.Errorf("budget %v", b)
	}
	for _, secret := range []string{"socket", "launch", "\"key\""} {
		if strings.Contains(raw, secret) {
			t.Errorf("the output has %s", secret)
		}
	}
}

// What the user pastes into a prompt by mistake is in the transcript, and not on a
// list that scripts read.
func TestTheListHasNoSecretOfThePrompt(t *testing.T) {
	t.Parallel()
	const key = "sk-0123456789abcdef0123"
	r := newFleetRig(t, "")
	path := filepath.Join(r.home, "config.yaml")
	raw, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(filepath.Join(r.home, ".env"), []byte("KODE_API_KEY="+key+"\n"), 0o600)
	}
	if err != nil || !strings.Contains(string(raw), "KODE_API_KEY") {
		t.Fatalf("%v in\n%s", err, raw)
	}
	r.waitState(r.start("use "+key+" there"), fleet.Completed)
	r.trusts()
	s := r.open()
	s.send("/bg try " + key + " here\r")
	s.ends()
	rows, err := r.s.store.List(t.Context())
	if err != nil || len(rows) != 2 {
		t.Fatal(len(rows), err)
	}
	for _, row := range rows {
		if row = r.waitState(row.ID, fleet.Completed); strings.Contains(row.Name+row.Prompt+row.Summary, key) || row.Name == "" {
			t.Errorf("the list has %q, %q and %q", row.Name, row.Prompt, row.Summary)
		}
	}
}

func TestSessionsUnderADirectory(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	below := filepath.Join(r.repo, "sub")
	if err := os.Mkdir(below, 0o755); err != nil {
		t.Fatal(err)
	}
	top := r.start("at the top")
	sub := r.start("below it", func(d *dispatch) { d.opts.CWD = below })
	for dir, want := range map[string][]string{"": {sub, top}, r.repo: {sub, top}, below: {sub}} {
		rows, err := r.s.startedIn(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		if !slices.Equal(ids, want) {
			t.Errorf("under %q: %q, want %q", dir, ids, want)
		}
	}
}

func TestLimitsComeFromTheFlagsOrTheConfig(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "agents:\n  limits: {steps: 9, cost_usd: 2, time: 1h}\n")
	opts, err := parseFlags([]string{"--bg", "x", "--max-budget-usd", "0.5", "--max-time", "0"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.s.startLimits(opts)
	if want := (fleet.Limits{Steps: 9, CostUSD: 0.5}); err != nil || got != want {
		t.Errorf("limits %+v, %v; want %+v", got, err, want)
	}
	if text := limitsText(toFleetLimits(config.AgentLimits{Steps: 9, InputTokens: 120000, CostUSD: 0.5})); text != "9 steps a turn · 120,000 input tokens · $0.5" {
		t.Errorf("limits read %q", text)
	}
}
