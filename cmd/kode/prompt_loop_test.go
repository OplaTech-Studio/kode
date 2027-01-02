package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// loopServer is a model that answers "answer N" to what the user says, except
// to "fail" and "hang". It notes when each request came and was answered.
type loopServer struct {
	*httptest.Server
	mu          sync.Mutex
	busy        bool
	overlapped  bool
	asked       []string
	bodies      []string
	came, ended []time.Time
	hanging     chan struct{} // told when "hang" is asked
	summary     string        // "fail" or "hang": what it does when asked to compact
}

func newLoopServer(t *testing.T, takes time.Duration) *loopServer {
	t.Helper()
	s := &loopServer{hanging: make(chan struct{}, 1)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // /model asks for its list
			http.NotFound(w, r)
			return
		}
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		last := body.Messages[len(body.Messages)-1].Content
		if strings.Contains(last, "about to be replaced by a summary") {
			last = s.summary
		}
		s.mu.Lock()
		s.overlapped = s.overlapped || s.busy
		s.busy = true
		s.asked, s.came, s.bodies = append(s.asked, last), append(s.came, time.Now()), append(s.bodies, string(raw))
		n := len(s.asked)
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.busy, s.ended = false, append(s.ended, time.Now())
			s.mu.Unlock()
		}()
		switch {
		case strings.HasSuffix(last, "fail"):
			http.Error(w, "no such model", http.StatusNotFound)
			return
		case strings.HasSuffix(last, "hang"):
			s.hanging <- struct{}{}
			<-r.Context().Done()
			return
		}
		time.Sleep(takes)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range sseAnswerFrames(fmt.Sprint("answer ", n)) {
			_, _ = io.WriteString(w, frame+"\n\n")
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *loopServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.asked...)
}

func openLoopSession(t *testing.T, srv *loopServer, tui string, interrupt chan os.Signal) (send func(string), out *lockedTestBuf, end func()) {
	t.Helper()
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: "+tui+"\n")
	return openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, InterruptCh: interrupt, Interrupt: func() { interrupt <- os.Interrupt }})
}

func TestLoopSendsThePromptAgainAndKeepsWhatIsTyped(t *testing.T) {
	t.Parallel()
	for _, tui := range []string{"classic", "fullscreen"} {
		t.Run(tui, func(t *testing.T) {
			t.Parallel()
			srv := newLoopServer(t, 1200*time.Millisecond) // longer than the interval
			send, out, end := openLoopSession(t, srv, tui, nil)
			send("/loop 1s x3 check it\r")
			waitForOutput(t, out, "3 runs, 1s apart")
			waitForOutput(t, out, "answer 1")
			waitForOutput(t, out, "loop 1/3, next ")
			send("half a mess")
			waitForOutput(t, out, "answer 2")
			waitForOutput(t, out, "loop 2/3, next ")
			send("age\r")
			waitForOutput(t, out, "answer 3")
			waitForOutput(t, out, "loop finished after 3 of 3 runs")
			end()

			want := []string{"check it", "check it", "half a message", "check it"}
			got := srv.requests()
			if len(got) != len(want) {
				t.Fatalf("the model was sent %q, want %q", got, want)
			}
			for i := range want {
				if !strings.HasSuffix(got[i], want[i]) {
					t.Errorf("message %d is %q, want %q", i, got[i], want[i])
				}
			}
			if tui == "classic" && strings.Count(out.String(), "J> check it") != 3 {
				t.Errorf("the conversation does not show each run:\n%s", out.String())
			}
			if srv.overlapped {
				t.Error("two turns ran at once")
			}
			if pause := srv.came[1].Sub(srv.ended[0]); pause < 900*time.Millisecond {
				t.Errorf("run 2 came %s after run 1 was over", pause)
			}
		})
	}
}

type loopRig struct {
	srv       *loopServer
	interrupt chan os.Signal
	send      func(string)
	out       *lockedTestBuf
}

// Whatever ends the loop, no run comes after it.
func TestLoopStops(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prompt string
		stop   func(r loopRig)
		want   string
	}{
		"ctrl+c in the empty box": {prompt: "check", want: "loop stopped after 1 of 5 runs", stop: func(r loopRig) {
			waitForOutput(t, r.out, "loop 1/5, next ")
			r.send("\x03")
		}},
		"ctrl+c during a run": {prompt: "hang", want: "loop stopped after 1 of 5 runs", stop: func(r loopRig) {
			<-r.srv.hanging
			r.interrupt <- os.Interrupt
		}},
		"/loop stop": {prompt: "check", want: "loop stopped after 1 of 5 runs", stop: func(r loopRig) {
			waitForOutput(t, r.out, "loop 1/5, next ")
			r.send("/diff nonsense\r") // the user's own mistake is no failed run
			waitForOutput(t, r.out, "usage: /diff [session]")
			r.send("/loop\r")
			waitForOutput(t, r.out, "run 2 of 5 is next, every 1s: check")
			r.send("/loop stop\r")
		}},
		"/clear": {prompt: "check", want: "as its conversation is closed after 1 of 5 runs", stop: func(r loopRig) {
			waitForOutput(t, r.out, "loop 1/5, next ")
			r.send("/clear\r")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := loopRig{srv: newLoopServer(t, 0), interrupt: make(chan os.Signal, 1)}
			var end func()
			r.send, r.out, end = openLoopSession(t, r.srv, "classic", r.interrupt)
			r.send("/loop 1s x5 " + tc.prompt + "\r")
			if tc.stop != nil {
				tc.stop(r)
			}
			waitForOutput(t, r.out, tc.want)
			time.Sleep(1300 * time.Millisecond)
			if _, after, _ := strings.Cut(r.out.String(), tc.want); strings.Contains(after, " · loop ") {
				t.Errorf("the footer still has the loop:\n%s", after)
			}
			if got := r.srv.requests(); len(got) != 1 {
				t.Errorf("the model was sent %q, want one run", got)
			}
			end()
		})
	}
}

// A provider that refuses one run may take the next.
func TestLoopGoesOnAfterAProviderThatFailed(t *testing.T) {
	t.Parallel()
	for name, prompt := range map[string]string{"a message": "fail", "a compaction": "/compact"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newLoopServer(t, 0)
			srv.summary = "fail"
			send, out, end := openLoopSession(t, srv, "classic", make(chan os.Signal, 1))
			send("hello\r")
			waitForOutput(t, out, "answer 1")
			send("/loop 1s x2 " + prompt + "\r")
			waitForOutput(t, out, "no such model")
			waitForOutput(t, out, "loop finished after 2 of 2 runs")
			end()
		})
	}
}

// pressUntil presses key until kode shows want: a dialog drops the keys that
// came before it was drawn. It gives kode time to draw in between, or a second
// key answers what comes next.
func pressUntil(t *testing.T, send func(string), out *lockedTestBuf, key, want string) {
	t.Helper()
	shown := len(out.String())
	for range 100 {
		send(key)
		for range 80 {
			if strings.Contains(out.String()[shown:], want) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Fatalf("%q never showed %q:\n%s", key, want, out.String()[shown:])
}

// The next run is a minute away, so only what the case does can end the loop.
func TestLoopStopsWhateverTheRunIs(t *testing.T) {
	t.Parallel()
	interrupt := func(r loopRig) { r.interrupt <- os.Interrupt }
	for name, tc := range map[string]struct {
		prompt, summary string
		tui             string // the only one that reads during a turn, or "" for both
		stop            func(r loopRig)
		reason          string
	}{
		"a command that fails": {prompt: "/diff nonsense", reason: "usage: /diff [session]"},
		"an unknown command":   {prompt: "/nosuch", reason: "unknown command /nosuch (/help lists them)"},
		"ctrl+c during a compaction": {prompt: "/compact", summary: "hang", reason: "interrupted", stop: func(r loopRig) {
			<-r.srv.hanging
			interrupt(r)
		}},
		"/loop stop during a run": {prompt: "hang", tui: "fullscreen", reason: "interrupted", stop: func(r loopRig) {
			<-r.srv.hanging
			r.send("/loop stop\r")
		}},
		"ctrl+c in a picker": {prompt: "/model", reason: "cancelled", stop: func(r loopRig) {
			waitForOutput(t, r.out, "Select a model")
			pressUntil(t, r.send, r.out, "~", "search: ~")
			r.send("\x03")
		}},
		"ctrl+c as the answer ends": {prompt: "check", reason: "answer 2", stop: func(r loopRig) {
			waitForOutput(t, r.out, "answer 2")
			interrupt(r)
		}},
		"ctrl+c as the input box opens": {prompt: "check", reason: "answer 2", stop: func(r loopRig) {
			waitForOutput(t, r.out, "loop 1/5, next ")
			interrupt(r)
		}},
	} {
		for _, tui := range []string{"classic", "fullscreen"} {
			if tc.tui != "" && tc.tui != tui {
				continue
			}
			t.Run(name+" "+tui, func(t *testing.T) {
				t.Parallel()
				r := loopRig{srv: newLoopServer(t, 0), interrupt: make(chan os.Signal, 1)}
				r.srv.summary = tc.summary
				var end func()
				r.send, r.out, end = openLoopSession(t, r.srv, tui, r.interrupt)
				r.send("hello\r")
				waitForOutput(t, r.out, "answer 1")
				r.send("/loop 1m x5 " + tc.prompt + "\r")
				if tc.stop != nil {
					tc.stop(r)
				}
				waitForOutput(t, r.out, tc.reason)
				waitForOutput(t, r.out, "loop stopped after 1 of 5 runs")
				end()
			})
		}
	}
}

// A Ctrl+C counts whether what it interrupted still ran, had just ended, or had
// not started yet.
func TestLoopHearsEveryInterrupt(t *testing.T) {
	t.Parallel()
	ch := make(chan os.Signal, 1)
	l := &promptLoop{signals: ch, pressed: new(atomic.Bool)}
	ctx := context.WithValue(t.Context(), interruptNote{}, l.pressed)

	work, stop := withInterruptCancel(ctx, ch)
	ch <- os.Interrupt
	<-work.Done()
	stop()
	taken := l.interrupted()
	ch <- os.Interrupt
	if left := l.interrupted(); !taken || !left {
		t.Errorf("a signal that was taken counts: %v, one that was not: %v", taken, left)
	}
	if l.interrupted() {
		t.Error("the same signals count twice")
	}
}

func TestLoopSendsItsImageWithEveryRun(t *testing.T) {
	t.Parallel()
	shot := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(shot, pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		config string // continues models.main
		runs   int
		want   []string
	}{
		"a model with vision":    {"    vision: true\n", 2, []string{"loop finished after 2 of 2 runs"}},
		"a model without vision": {"", 0, []string{"does not accept images", "loop stopped after 1 of 2 runs"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newLoopServer(t, 0)
			homeDir, repoDir := newTUITestRepo(t, srv.URL, tc.config+"ui:\n  tui: classic\n")
			send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
			send("/loop 1s x2 describe ")
			send("\x1b[200~" + shot + "\x1b[201~")
			send("\r")
			for _, want := range tc.want {
				waitForOutput(t, out, want)
			}
			end()
			if len(srv.bodies) != tc.runs {
				t.Fatalf("the model got %d requests, want %d", len(srv.bodies), tc.runs)
			}
			for i, body := range srv.bodies {
				sent := body[strings.LastIndex(body, `"role":"user"`):]
				if !strings.Contains(sent, base64.StdEncoding.EncodeToString(pngHeader)) || !strings.Contains(sent, "describe [Image #1]") {
					t.Errorf("run %d lacks the image or its text: %s", i+1, sent)
				}
			}
		})
	}
}

// A message that the model cannot take is back in the box with its picture, to be sent
// to another one.
func TestARefusedPictureIsBackInTheBox(t *testing.T) {
	t.Parallel()
	shot := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(shot, pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := newLoopServer(t, 0)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("\x1b[200~" + shot + "\x1b[201~")
	send(" what is this?\r")
	waitForOutput(t, out, "does not accept images")
	send(" Look.")
	waitForOutput(t, out, "[Image #1] what is this? Look.")
	refused := len(out.String())
	send("\r")
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(out.String()[refused:], "does not accept images"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the picture was not sent again:\n%s", out.String()[refused:])
		}
	}
	end()
}

// The timer behind a deadline stands still while the computer sleeps, so the
// loop looks at the clock too.
func TestLoopIsDueByTheClock(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ jump, want time.Duration }{
		"a clock that just runs":   {0, time.Hour},
		"asleep for a while":       {20 * time.Minute, 40 * time.Minute},
		"asleep past the run":      {3 * time.Hour, time.Second},
		"a clock that is set back": {-3 * time.Hour, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var jump atomic.Int64
				l := &promptLoop{now: func() time.Time { return time.Now().Add(time.Duration(jump.Load())) }}
				start := time.Now()
				l.next = l.now().Add(time.Hour)
				due, stop := l.untilDue(t.Context())
				defer stop()
				synctest.Wait()
				jump.Store(int64(tc.jump))
				<-due.Done()
				if got := time.Since(start); got != tc.want {
					t.Errorf("due after %s, want %s", got, tc.want)
				}
			})
		})
	}
}

func TestLoopRunsOnceAfterASleep(t *testing.T) {
	t.Parallel()
	srv := newLoopServer(t, 0)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	var slept atomic.Int64
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, Now: func() time.Time {
		return time.Now().Round(0).Add(time.Duration(slept.Load()))
	}})
	send("/loop 1h x9 check\r")
	waitForOutput(t, out, "loop 1/9, next ")
	slept.Store(int64(5 * time.Hour))
	waitForOutput(t, out, "loop 2/9, next ")
	end()
	if got := srv.requests(); len(got) != 2 {
		t.Errorf("the model was sent %q, want one run after the sleep", got)
	}
}

func TestLoopRunsCommandsToo(t *testing.T) {
	t.Parallel()
	srv := newLoopServer(t, 0)
	send, out, end := openLoopSession(t, srv, "classic", nil)
	send("/loop 1s x2 /review the locks\r")
	waitForOutput(t, out, "loop finished after 2 of 2 runs")
	end()
	got := srv.requests()
	if len(got) != 2 || !strings.Contains(got[1], "typed after the command: the locks") {
		t.Errorf("the model was sent %q", got)
	}
}

func TestLoopNeedsATerminal(t *testing.T) {
	t.Parallel()
	srv := newLoopServer(t, 0)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "")
	var stdout, stderr bytes.Buffer
	err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir}, strings.NewReader("/loop 1s check\n"), &stdout, &stderr)
	if err != nil || !strings.Contains(stdout.String()+stderr.String(), "/loop needs a terminal") || len(srv.requests()) != 0 {
		t.Errorf("err %v, requests %q, output:\n%s%s", err, srv.requests(), stdout.String(), stderr.String())
	}
}

func TestParseLoop(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		"10m check it":       "10m x10 check it",
		"1h30m x6  check it": "1h30m x6 check it",
		"1s x1 /review 47":   "1s x1 /review 47",
		"24h x1000 a\nb":     "24h x1000 a\nb",
		"5m xargs is odd":    "5m x10 xargs is odd",
		"5m x":               "5m x10 x",
		"5m /looper":         "5m x10 /looper",
		"999ms check":        "the interval has to be between 1s and 24h",
		"-5m check":          "the interval has to be between 1s and 24h",
		"24h1s check":        "the interval has to be between 1s and 24h",
		"5m x0 check":        "a loop has between 1 and 1000 runs",
		"5m x-1 check":       "a loop has between 1 and 1000 runs",
		"5m x1001 check":     "a loop has between 1 and 1000 runs",
		"5m /loop 5m check":  "a loop cannot start another one",
		"5m !date":           "a loop sends messages and / commands; it does not run ! commands",
		"5m x3 ! date":       "a loop sends messages and / commands; it does not run ! commands",
		"5m":                 loopUsage,
		"5m x3":              loopUsage,
		"5 check":            loopUsage,
		"check it":           loopUsage,
	} {
		every, runs, prompt, err := parseLoop(args)
		got := fmt.Sprintf("%s x%d %s", plainDuration(every), runs, prompt)
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("/loop %q = %q, want %q", args, got, want)
		}
	}
}

// Between the decision that a session rests and the end of its process a message can still come. Taken
// there, its turn was cut off as it began; the next process reads it.
func TestASessionThatRestsTakesNothingMore(t *testing.T) {
	t.Parallel()
	b := restingSession(t)
	store := b.store
	l := &promptLoop{app: &app{background: b}, sources: []wakeSource{b}}
	if !b.hasRested(t.Context(), 0) {
		t.Fatal("it does not rest")
	}
	if err := store.Send(t.Context(), "aa11", fleet.Message{Text: "one more thing"}); err != nil {
		t.Fatal(err)
	}
	if line, ok := l.takeWoken(); ok {
		t.Errorf("it begins a turn with %q as it ends", line.text)
	}
	if waiting, err := store.Pending(t.Context(), "aa11"); err != nil || len(waiting) != 1 {
		t.Errorf("for the next process there wait %q, %v", waiting, err)
	}
}

// restingSession is a session in the background that waits at its prompt, with an inbox.
func restingSession(t *testing.T) *bgSession {
	t.Helper()
	store := fleet.Open(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Create(t.Context(), fleet.Session{ID: "aa11", SessionID: "x", State: fleet.Completed, Launch: json.RawMessage(`{}`)}, nil); err != nil {
		t.Fatal(err)
	}
	return &bgSession{store: store, id: "aa11", ctx: t.Context(), errs: io.Discard, open: true, here: true, ready: make(chan struct{}, 1), repl: &repl{app: &app{}, active: newActiveSession()}}
}

// The last member of a team stops, and the session has rested for long by then. Its process ended before
// the registry had heard that nothing is at work any more, and kode web started it again.
func TestASessionDoesNotRestBeforeItTellsThatItsTeamIsDone(t *testing.T) {
	t.Parallel()
	b := restingSession(t)
	b.repl.app = newTeamworkForTest(t).app
	b.ended = fleet.Report{State: fleet.Completed, Summary: "asked the two"}
	b.publish(fleet.Report{State: fleet.Working, Summary: "swarm 1/2"}) // and who was at work has just stopped
	if b.hasRested(t.Context(), 0) {
		t.Error("it rests while the lists say that it works")
	}
	if !b.hasRested(t.Context(), 0) {
		t.Error("it does not rest once it has told")
	}
	if row, err := b.store.Find(t.Context(), "aa11"); err != nil || row.State != fleet.Completed || row.Summary != "asked the two" {
		t.Errorf("the registry has %+v, %v", row, err)
	}
}

// A command that is answered beside a turn is out of the inbox before its answer is there. A process
// that ended in between, as it had nothing to do, took the answer with it.
func TestASessionDoesNotRestBeforeItHasAnswered(t *testing.T) {
	t.Parallel()
	b := restingSession(t)
	rested := make(chan bool, 1)
	router := slash.NewRouter(slash.Options{Conversation: slash.ConversationCommands{Recap: func(ctx context.Context, _ string) (slash.Result, error) {
		rested <- b.hasRested(ctx, 0)
		return slash.Result{}, nil
	}}})
	b.repl.opts.Background = b
	b.repl.activity = ui.NewActivity(ui.NewRenderer(io.Discard, ui.NewStyles(false)), false, nil)
	b.repl.router.Store(router)
	if err := b.store.Send(t.Context(), b.id, fleet.Message{Text: "/recap"}); err != nil {
		t.Fatal(err)
	}
	b.answerNow()
	if <-rested {
		t.Error("it ends before the answer is there")
	}
	for end := time.Now().Add(20 * time.Second); !b.hasRested(t.Context(), 0); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it never rests again")
		}
	}
	if b.answers(1) {
		t.Error("it takes a command as it ends")
	}
}

// A message whose turn could not be saved comes back after a crash, whatever was dealt with after it.
func TestOnlyWhatIsDealtWithIsSettled(t *testing.T) {
	t.Parallel()
	b := restingSession(t)
	session, err := agent.NewSession(agent.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b.repl.session = session
	for _, m := range []fleet.Message{{Text: "not saved yet"}, {Resume: true}} {
		if err := b.store.Send(t.Context(), b.id, m); err != nil {
			t.Fatal(err)
		}
	}
	if line, ok := b.Take(); !ok || line.text != "not saved yet" {
		t.Fatalf("it takes %+v, %v", line, ok)
	}
	if line, ok := b.Take(); ok {
		t.Fatalf("there is no turn to go on with, and it takes %+v", line)
	}
	if err := b.store.Recover(t.Context(), b.id, b.savedRevision()); err != nil {
		t.Fatal(err)
	}
	if waiting, err := b.store.Pending(t.Context(), b.id); err != nil || len(waiting) != 1 || waiting[0] != "not saved yet" {
		t.Errorf("after a crash there wait %q, %v", waiting, err)
	}
}
