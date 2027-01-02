//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The command of the user says when a goal is reached, and not the model. A turn
// that the provider breaks off does not end it.
func TestAGoalGoesOnUntilItsCheckPasses(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		last := req.Messages[len(req.Messages)-1].Content
		mu.Lock()
		seen = append(seen, last)
		n := len(seen)
		mu.Unlock()
		delta := `{"content":"I think it is done"}`
		switch {
		case n == 2: // the turn after the first look
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"error":{"message":"The model is overloaded"}}`+"\n\n")
			return
		case strings.Contains(last, "carry on"):
			delta = `{"tool_calls":[` + toolCallJSON(0, "write_file", map[string]string{"path": "shop.txt", "content": "open\n"}) + `]}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":`+delta+`,"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5}}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	r := newChangesRigWith(t, srv.URL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\npermissions:\n  default_mode: acceptEdits\n")
	home := r.app.Workspace.HomeDir
	_ = r.app.Close()

	k := startKode(t, home, r.repo)
	k.say(`/goal check="grep open shop.txt" x9 the shop is open`)
	k.sees("kode goes on until this passes: grep open shop.txt")
	k.sees("not yet: exit code 2 · turn 1 of 9")
	k.sees("the goal goes on at ")
	k.say("/goal")
	k.sees("So far: turn 2 of 9")
	k.say("carry on")
	k.sees("goal reached · ")
	k.say("/goal stop")
	k.sees("there is no goal ·")
	k.quit()
	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 || !strings.Contains(seen[1], "grep open shop.txt ended with exit code 2") || !strings.Contains(seen[1], "shop.txt: No such file") {
		t.Errorf("after the first look the model reads %q", seen)
	}
}
