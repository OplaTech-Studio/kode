package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// taskServer is a model that starts a task in the background when the user
// says "start", sends task-1 a message when they say "tell it", and otherwise
// answers "answer N". The task waits for release.
type taskServer struct {
	*httptest.Server
	release chan string
	mu      sync.Mutex
	started int
	main    []string // the last message of the requests that were answered
}

func newTaskServer(t *testing.T) *taskServer {
	t.Helper()
	s := &taskServer{release: make(chan string)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		var last string
		if n := len(body.Messages); n > 0 {
			last = body.Messages[n-1].Content
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var frames []string
		switch {
		case strings.HasPrefix(last, "Task ("):
			select {
			case text := <-s.release:
				frames = sseAnswerFrames(text)
			case <-r.Context().Done():
				return
			}
		case strings.HasSuffix(last, "tell it"):
			frames = []string{sseToolCallFrame("m", "task", map[string]any{"description": "narrow it down", "prompt": "only the tests", "resume": "task-1"}), "data: [DONE]"}
		case last == "only the tests":
			frames = sseAnswerFrames("the tests are fine")
		case strings.HasSuffix(last, "work on"), strings.HasPrefix(last, "no files"):
			// Step after step until the result of the task is there.
			time.Sleep(5 * time.Millisecond)
			frames = []string{sseToolCallFrame("g", "glob", map[string]any{"pattern": "*.none"}), "data: [DONE]"}
		case strings.HasSuffix(last, "start"):
			s.mu.Lock()
			s.started++
			id := fmt.Sprint("t", s.started)
			s.mu.Unlock()
			frames = []string{sseToolCallFrame(id, "task", map[string]any{"description": "look around", "prompt": "p", "background": true}), "data: [DONE]"}
		default:
			s.mu.Lock()
			s.main = append(s.main, last)
			frames = sseAnswerFrames(fmt.Sprint("answer ", len(s.main)))
			s.mu.Unlock()
		}
		for _, frame := range frames {
			_, _ = io.WriteString(w, frame+"\n\n")
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// waitForAnswer waits until answer n of the main agent shows and kode writes
// nothing more, so that the prompt is open again.
func waitForAnswer(t *testing.T, out *lockedTestBuf, n int) {
	t.Helper()
	waitForOutput(t, out, fmt.Sprint("answer ", n))
	for size := 0; size != len(out.String()); time.Sleep(200 * time.Millisecond) {
		size = len(out.String())
	}
}

func (s *taskServer) lastMain() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.main[len(s.main)-1]
}

// openSession runs kode at a terminal until the returned function ends it.
func openSession(t *testing.T, opts cliOptions) (send func(string), out *lockedTestBuf, end func()) {
	t.Helper()
	inR, inW := io.Pipe()
	out = &lockedTestBuf{}
	done := make(chan error, 1)
	opts.Terminal, opts.OutputTerminal = smallTTY{100, 30}, true
	go func() { done <- runApp(context.Background(), opts, inR, out, &bytes.Buffer{}) }()
	send = func(s string) {
		t.Helper()
		if _, err := io.WriteString(inW, s); err != nil {
			t.Fatalf("input: %v", err)
		}
	}
	return send, out, func() {
		t.Helper()
		defer func() { _ = inR.Close() }()
		send("\x04")
		// What a test sends while a turn runs may still wait in the box: an Enter
		// with more behind it is taken for the line break of a paste. Ctrl+C
		// empties the box, as it would for a user.
		for range 24 {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				return
			case <-time.After(5 * time.Second):
				go func() { // it may end just now, and then nobody reads
					_, _ = io.WriteString(inW, "\x03")
					time.Sleep(50 * time.Millisecond)
					_, _ = io.WriteString(inW, "\x04")
				}()
			}
		}
		got := plainOutput(out.String())
		t.Fatalf("ctrl+d does not end the session, which shows\n%s", got[max(0, len(got)-3000):])
	}
}

func TestBackgroundTaskReportsWhileTheSessionGoesOn(t *testing.T) {
	t.Parallel()
	for _, tui := range []string{"classic", "fullscreen"} {
		t.Run(tui, func(t *testing.T) {
			t.Parallel()
			srv := newTaskServer(t)
			homeDir, repoDir := newTUITestRepo(t, srv.URL, "agent:\n  background_tasks: true\nui:\n  tui: "+tui+"\n")
			// In plan mode every task is read-only, so none needs a worktree.
			send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "plan"})
			send("start\r")
			waitForAnswer(t, out, 1)
			waitForOutput(t, out, "1 bg")

			send("/bashes list\r")
			waitForOutput(t, out, "[running] task-1")
			waitForOutput(t, out, "task: look around")
			send("half a mess")
			srv.release <- "the answer is 42"
			waitForOutput(t, out, "task-1 done: look around")
			// The session goes on with the result by itself, beside what is typed.
			waitForAnswer(t, out, 2)
			if got := srv.lastMain(); !strings.HasPrefix(got, "<background_task>\nThe result of task-1 (\"look around\")") || !strings.Contains(got, "the answer is 42") ||
				!strings.HasSuffix(got, ui.ContextBlock("from_kode", nobodyTyped)) || ui.TypedText(got) != "" {
				t.Errorf("the model was sent %q", got)
			}
			send("age\r")
			waitForAnswer(t, out, 3)

			send("/bashes task-1\r")
			waitForOutput(t, out, "the answer is 42")
			if got := srv.lastMain(); got != "half a message" {
				t.Errorf("the next message is %q", got)
			}
			send("start\r")
			waitForAnswer(t, out, 4)
			end()
			// Leaving fullscreen prints the conversation once more.
			shown := out.String()[strings.LastIndex(out.String(), "\x1b[?1049l")+1:]
			for _, want := range []string{"task-1 done: look around\n\n", "task-2 stopped: look around\n"} {
				if !strings.Contains(strings.ReplaceAll(shown, "\r", ""), want) {
					t.Errorf("the conversation lacks %q:\n%s", want, shown)
				}
			}
			if strings.Index(shown, "Resume this session") < strings.LastIndex(shown, "task-2 stopped") {
				t.Errorf("the resume hint is not the last line:\n%s", shown)
			}
		})
	}
}

// The user sees what the main agent tells a task that runs: in the conversation,
// and in the view of the task.
func TestTheMainAgentTellsARunningTask(t *testing.T) {
	t.Parallel()
	srv := newTaskServer(t)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "agent:\n  background_tasks: true\nui:\n  tui: fullscreen\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "plan"})
	send("start\r")
	waitForAnswer(t, out, 1)
	send("tell it\r")
	waitForAnswer(t, out, 2)
	waitForOutput(t, out, "told task-1: only the tests")
	if got := srv.lastMain(); !strings.HasPrefix(got, "[Sent to task-1, which still runs") {
		t.Errorf("the main agent was told %q", got)
	}
	send("\x1b[B\r")
	waitForOutput(t, out, "> only the tests")
	send("\x1b\x1b[99~") // out of the view: a key after it, so that nothing waits for the rest of a sequence
	srv.release <- "the code is fine"
	waitForAnswer(t, out, 3)
	if got := srv.lastMain(); strings.Count(got, "<background_task>") != 1 || !strings.Contains(got, "the code is fine\n\nthe tests are fine") {
		t.Errorf("the result is %q", got)
	}
	end()
}

func TestClearStopsBackgroundTasks(t *testing.T) {
	t.Parallel()
	srv := newTaskServer(t)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "agent:\n  background_tasks: true\nui:\n  tui: classic\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "plan"})
	send("start\r")
	waitForAnswer(t, out, 1)
	send("/clear\r")
	waitForOutput(t, out, "task-1 stopped: look around")
	send("/bashes\r")
	waitForOutput(t, out, "no background processes")
	send("start\r")
	waitForAnswer(t, out, 2)
	send("/bashes kill task-2\r")
	waitForOutput(t, out, "killed task-2")
	if strings.Contains(out.String(), "task-2 killed") {
		t.Errorf("the stop is told twice:\n%s", out.String())
	}
	send("and now\r")
	waitForAnswer(t, out, 3)
	send("start\r")
	waitForAnswer(t, out, 4)
	end()
	if got := srv.main; !strings.Contains(strings.Join(got, "\n---\n"), "The user stopped it before it was done.") {
		t.Errorf("the model was not told that task-2 was stopped: %q", got)
	}
	for _, got := range srv.main {
		if strings.Contains(got, "result of task-1") {
			t.Errorf("a new conversation was told of a task of the old one: %q", got)
		}
	}
}

// What still runs ends with kode, so /quit names it and asks; ctrl+d in the question leaves.
func TestLeavingAsksWhileSomethingRuns(t *testing.T) {
	t.Parallel()
	srv := newTaskServer(t)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "agent:\n  background_tasks: true\nui:\n  tui: classic\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "plan"})
	send("start\r")
	waitForAnswer(t, out, 1)
	send("/quit\r")
	waitForOutput(t, out, "Stop it and leave?")
	if got := plainOutput(out.String()); !strings.Contains(got, "task-1 look around") {
		t.Errorf("the question does not name what runs:\n%s", got)
	}
	answerQuestion(t, send, out, "2", "kode stays open")
	send("work on\r")
	waitForOutput(t, out, "Glob(") // the session goes on
	srv.release <- "the answer is 42"
	waitForAnswer(t, out, 2)
	end()
}

func TestBackgroundResultReachesTheRunningTurn(t *testing.T) {
	t.Parallel()
	srv := newTaskServer(t)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "agent:\n  background_tasks: true\nui:\n  tui: classic\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "plan"})
	send("start\r")
	waitForAnswer(t, out, 1)
	send("work on\r")
	waitForOutput(t, out, "Glob(") // the turn is past its first request
	srv.release <- "the answer is 42"
	waitForAnswer(t, out, 2)
	end()
	if got := srv.lastMain(); !strings.HasPrefix(got, "<background_task>") || !strings.Contains(got, "the answer is 42") {
		t.Errorf("the running turn was sent %q", got)
	}
}

func TestResumingAnotherSessionStopsBackgroundTasks(t *testing.T) {
	t.Parallel()
	srv := newTaskServer(t)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "agent:\n  background_tasks: true\nui:\n  tui: classic\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "plan"})
	send("an old session\r")
	waitForAnswer(t, out, 1)
	send("/clear\r")
	waitForOutput(t, out, "conversation history cleared")
	send("start\r")
	waitForAnswer(t, out, 2)
	send("/resume 2\r")
	waitForOutput(t, out, "task-1 stopped: look around")
	end()
}

func TestBackgroundTasksAreNotForSessionsThatTurnThemOffOrPrint(t *testing.T) {
	t.Parallel()
	srv := newTaskServer(t)
	offHome, offRepo := newTUITestRepo(t, srv.URL, "agent:\n  background_tasks: false\nui:\n  tui: classic\n")
	send, shown, end := openSession(t, cliOptions{CWD: offRepo, HomeDir: offHome, PermissionMode: "plan"})
	send("start\r")
	waitForAnswer(t, shown, 1)
	end()
	if got := srv.lastMain(); !strings.Contains(got, "tasks cannot run in the background in this session") {
		t.Errorf("turned off, the task call returned %q", got)
	}

	homeDir, repoDir := newTUITestRepo(t, srv.URL, "agent:\n  background_tasks: true\n")
	var out, errOut bytes.Buffer
	if err := runApp(t.Context(), cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "plan", PrintPrompt: "start"},
		strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if got := srv.lastMain(); !strings.Contains(got, "tasks cannot run in the background in this session") {
		t.Errorf("with -p the task call returned %q", got)
	}
}
