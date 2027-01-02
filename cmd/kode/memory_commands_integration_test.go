//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

const (
	keyDown  = "\x1b[B"
	keyEnter = "\r"
)

func (k *kodeAt) presses(keys ...string) {
	for _, key := range keys {
		_, _ = io.WriteString(k.in, key)
	}
}

// What the user notes counts at once, in the conversation that has read MEMORY.md
// already, and a fact that is not true any more is taken back from the list. A rule
// is made and moved in the same way.
func TestTheUserKeepsTheMemoryAndTheRules(t *testing.T) {
	t.Parallel()
	asked := make(chan []string, 9)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var texts []string
		for _, m := range req.Messages {
			texts = append(texts, m.Role+": "+m.Content)
		}
		asked <- texts
		delta := `{"content":"it is kept"}`
		if strings.Contains(texts[len(texts)-1], "we pay with Stripe") {
			delta = `{"tool_calls":[` + toolCallJSON(0, "memory_upsert", map[string]string{"subject": "checkout", "relation": "uses", "object": "Stripe"}) + `]}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":`+delta+`,"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5}}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	r := newChangesRigWith(t, srv.URL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\n")
	home := r.app.Workspace.HomeDir
	_ = r.app.Close()

	k := startKode(t, home, r.repo)
	k.say("/memory facts")
	k.sees("no facts yet: kode keeps them by itself")
	k.say("/memory add never push on Friday")
	k.sees("kode knows it from your next message on")
	k.say("/memory facts")
	k.sees("What you noted")
	k.say("we pay with Stripe")
	k.sees("it is kept")
	first := <-asked
	if last := first[len(first)-1]; !strings.Contains(last, "never push on Friday") || !strings.Contains(last, "we pay with Stripe") {
		t.Errorf("the note does not stand with the next message: %q", last)
	}
	if slices.ContainsFunc(first[:1], func(m string) bool { return strings.Contains(m, "never push on Friday") }) {
		t.Error("the note changed the beginning of the conversation, which is in the prompt cache")
	}
	k.say("/memory facts")
	k.sees("Facts · 1 current")
	k.presses(keyEnter)
	k.sees("It is not true any more")
	k.presses(keyDown, keyEnter)
	k.sees("forgotten: checkout uses Stripe")
	k.say("/memory graph")
	k.sees("Memory graph")
	k.presses("/", "zebra", keyEnter)
	k.sees("Nothing matches")
	k.sees(`search "zebra"`)
	drawn := strings.Count(k.out.String(), "? for shortcuts")
	k.presses("q")
	k.seesAgain("? for shortcuts", drawn+1) // a view that closes drops what was typed ahead
	k.say("/permissions")
	k.sees("Add a rule")
	k.presses(keyDown, keyEnter)
	k.sees("Command prefix (for example: go test)")
	k.say("make test")
	k.sees("run without asking")
	k.presses(keyEnter)
	k.sees("Keep the rule for")
	k.presses(keyEnter)
	k.sees("added allow rule make test (this project")
	k.say("/permissions")
	k.seesAgain("Add a rule", 2)
	k.presses(keyDown, keyEnter)
	k.sees("Move to deny")
	k.presses(keyDown, keyDown, keyEnter)
	k.sees("moved make test from allow to deny")
	k.quit()
}
