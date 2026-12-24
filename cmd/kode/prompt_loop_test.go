package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// loopServer is a model that answers "answer N" to what the user says, except
// to "fail" and "hang". It notes when each request came and was answered.
type loopServer struct {
	*httptest.Server
	mu          sync.Mutex
	busy        bool
	overlapped  bool
	asked       []string
	came, ended []time.Time
	hanging     chan struct{} // told when "hang" is asked
}

func newLoopServer(t *testing.T, takes time.Duration) *loopServer {
	t.Helper()
	s := &loopServer{hanging: make(chan struct{}, 1)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		last := body.Messages[len(body.Messages)-1].Content
		s.mu.Lock()
		s.overlapped = s.overlapped || s.busy
		s.busy = true
		s.asked, s.came = append(s.asked, last), append(s.came, time.Now())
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

func openLoopSession(t *testing.T, srv *loopServer, tui string, interrupt <-chan os.Signal) (send func(string), out *lockedTestBuf, end func()) {
	t.Helper()
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: "+tui+"\n")
	return openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, InterruptCh: interrupt})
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
		"a run that fails": {prompt: "fail", want: "loop stopped after 1 of 5 runs"},
		"/loop stop": {prompt: "check", want: "loop stopped after 1 of 5 runs", stop: func(r loopRig) {
			waitForOutput(t, r.out, "loop 1/5, next ")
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
		"10m check it":       "10m0s x10 check it",
		"1h30m x6  check it": "1h30m0s x6 check it",
		"1s x1 /review 47":   "1s x1 /review 47",
		"24h x1000 a\nb":     "24h0m0s x1000 a\nb",
		"5m xargs is odd":    "5m0s x10 xargs is odd",
		"5m x":               "5m0s x10 x",
		"5m /looper":         "5m0s x10 /looper",
		"999ms check":        "the interval has to be between 1s and 24h0m0s",
		"-5m check":          "the interval has to be between 1s and 24h0m0s",
		"24h1s check":        "the interval has to be between 1s and 24h0m0s",
		"5m x0 check":        "a loop has between 1 and 1000 runs",
		"5m x-1 check":       "a loop has between 1 and 1000 runs",
		"5m x1001 check":     "a loop has between 1 and 1000 runs",
		"5m /loop 5m check":  "a loop cannot start another one",
		"5m":                 loopUsage,
		"5m x3":              loopUsage,
		"5 check":            loopUsage,
		"check it":           loopUsage,
	} {
		every, runs, prompt, err := parseLoop(args)
		got := fmt.Sprintf("%s x%d %s", every, runs, prompt)
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("/loop %q = %q, want %q", args, got, want)
		}
	}
}
