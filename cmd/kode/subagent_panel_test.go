package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// In a session with two running tasks the user tells the first one something,
// stops the second, and kode learns of both.
func TestTheUserReachesRunningTasks(t *testing.T) {
	t.Parallel()
	started := make(chan string, 2) // the instructions each task was sent
	told := make(chan struct{})     // closed once the message was sent
	heard := make(chan string, 1)   // what the first task was asked after it
	results := make(chan string, 1) // what kode was told of the tasks
	const start = `{"choices":[{"delta":{"tool_calls":[` +
		`{"index":0,"id":"a","type":"function","function":{"name":"task","arguments":"{\"description\":\"Read path\",\"prompt\":\"check the read path\"}"}},` +
		`{"index":1,"id":"b","type":"function","function":{"name":"task","arguments":"{\"description\":\"Write path\",\"prompt\":\"check the write path\"}"}}]},"finish_reason":"tool_calls"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		last := req.Messages[len(req.Messages)-1]
		answer := `{"choices":[{"delta":{"content":"fine"},"finish_reason":"stop"}]}`
		switch {
		case last.Content == "go":
			answer = start
		case strings.Contains(last.Content, "check the read path"):
			started <- last.Content
			<-told
		case strings.Contains(last.Content, "check the write path"):
			started <- last.Content
			<-r.Context().Done()
			return
		case last.Role == "tool":
			results <- req.Messages[len(req.Messages)-2].Content + last.Content
		default:
			heard <- last.Content
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+answer+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\n")
	inR, inW := io.Pipe()
	var out lockedTestBuf
	done := make(chan error, 1)
	go func() {
		done <- runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, Terminal: ui.Terminal(fakeAppTTY{}), OutputTerminal: true}, inR, &out, &bytes.Buffer{})
	}()
	next := func(from chan string, wants ...string) {
		t.Helper()
		select {
		case got := <-from:
			for _, want := range wants {
				if !strings.Contains(got, want) {
					t.Errorf("got %q, want %q in it", got, want)
				}
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("no request with %q", wants)
		}
	}
	_, _ = io.WriteString(inW, "go\r")
	next(started)
	next(started)
	waitForLockedBuf(t, &out, "for sub-agents")
	_, _ = io.WriteString(inW, "\x1b[B\r")
	waitForLockedBuf(t, &out, "check the read path")
	_, _ = io.WriteString(inW, "only the tests\r")
	waitForLockedBuf(t, &out, "> only the tests")
	close(told)
	next(heard, "only the tests")
	_, _ = io.WriteString(inW, "\x1b[B\x1b[Bx") // from the first one to the second
	next(results, "only the tests", "The user stopped task-")
	_, _ = io.WriteString(inW, "\x1b\x1b[99~\x1b\x1b[99~/quit\r") // out of the list, then of the task
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
