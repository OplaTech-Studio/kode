//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// zone is a small memory-zone: one project with what is in facts, and a code index
// that finds what found says.
type zone struct {
	mu    sync.Mutex
	facts []map[string]any
	files []string // whose text was uploaded
	found map[string]any
}

func (z *zone) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID             string
		Facts          []map[string]any
		ClientRootHash string `json:"client_root_hash"`
		Files          []struct {
			RelPath string `json:"rel_path"`
		}
		Upserts []struct {
			RelPath string `json:"rel_path"`
		}
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	z.mu.Lock()
	defer z.mu.Unlock()
	answer := map[string]any{"status": "success", "facts": []any{}}
	switch path := r.URL.Path; {
	case path == "/projects":
		answer = map[string]any{"id": req.ID, "name": "shop", "instance": "db-1", "features": []string{"facts"}}
	case strings.HasSuffix(path, "/facts/snapshot"):
		answer = map[string]any{"status": "success", "feed_after": 1, "next_cursor": nil, "facts": z.facts}
	case strings.HasSuffix(path, "/facts/feed"):
		answer = map[string]any{"status": "success", "next_after": 1, "has_more": false, "changes": []any{}, "instance": "db-1"}
	case path == "/facts":
		z.facts = append(z.facts, req.Facts...)
	case path == "/memory/search":
		answer = map[string]any{"raw_edges": []any{}}
	case path == "/code/diff":
		missing := []string{}
		for _, f := range req.Files {
			missing = append(missing, f.RelPath)
		}
		answer = map[string]any{"missing_or_changed": missing, "extra_on_server": []string{}, "rejected_paths": []string{}}
	case path == "/code/sync":
		for _, f := range req.Upserts {
			z.files = append(z.files, f.RelPath)
		}
		answer = map[string]any{"in_sync": true, "server_root_hash": req.ClientRootHash, "indexed_files": len(z.files), "rejected_paths": []string{}}
	case path == "/code/search":
		answer = map[string]any{"hits": []any{z.found}}
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

func (z *zone) has(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		z.mu.Lock()
		there := ok()
		z.mu.Unlock()
		if there {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("memory-zone never got %s", what)
		}
	}
}

// kode and memory-zone as the user has them: what another machine knew is there
// with the first message, what is learned here goes there, and code is found on the
// server once the user has said that it may go there.
func TestASessionWithMemoryZone(t *testing.T) {
	t.Parallel()
	z := &zone{
		facts: []map[string]any{{"uuid": "0b7e4a52-0000-4000-8000-000000000001", "name": "uses", "fact": "checkout uses Stripe", "source": "checkout", "target": "Stripe",
			"created_at": "2026-12-01T08:00:00Z", "valid_at": "2026-12-01T08:00:00Z"}},
		found: map[string]any{"rel_path": "retry.go", "symbol_name": "backOff", "symbol_kind": "function", "start_line": 3, "end_line": 3, "content": "func backOff() {}", "score": 0.9, "channels": []string{"vector"}},
	}
	server := httptest.NewServer(z)
	t.Cleanup(server.Close)
	var mu sync.Mutex
	var seen []string // the last message of each request
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		last := req.Messages[len(req.Messages)-1].Content
		mu.Lock()
		seen = append(seen, last)
		mu.Unlock()
		delta := `{"content":"that is all"}`
		switch {
		case strings.Contains(last, "checkout -[uses]-> Stripe"): // what is known comes with the message
			delta = `{"tool_calls":[` + toolCallJSON(0, "memory_upsert", map[string]string{"subject": "webhook", "relation": "retries", "object": "five times"}) + `]}`
		case strings.Contains(last, "recorded fact"), strings.Contains(last, "where do we wait longer"):
			delta = `{"tool_calls":[` + toolCallJSON(0, "semantic_search", map[string]string{"query": "waiting longer after each failure"}) + `]}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":`+delta+`,"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5}}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(model.Close)

	r := newChangesRigWith(t, model.URL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\nremote:\n  mode: sync\n  url: "+server.URL+"\n")
	r.git(r.repo, "remote", "add", "origin", "https://github.com/acme/shop.git")
	put(t, r.repo, "retry.go", "package shop\n\nfunc backOff() {}\n", 0o644)
	put(t, r.repo, "settings.env", "TOKEN=never-send-this\n", 0o644)
	home := r.app.Workspace.HomeDir
	_ = r.app.Close()

	k := startKode(t, home, r.repo)
	k.sees("memory: connected to " + strings.TrimPrefix(server.URL, "http://") + " · 1 fact about this project")
	k.say("how do we pay at the checkout?")
	k.sees("Share the code and the conversations of this repository?")
	z.has(t, "the fact that was learned here", func() bool {
		return slices.ContainsFunc(z.facts, func(f map[string]any) bool { return f["subject"] == "webhook" && f["object"] == "five times" })
	})
	z.has(t, "nothing of the code before the answer", func() bool { return len(z.files) == 0 })
	k.presses("1")
	k.sees("that is all") // the first search is answered here, while the code goes up
	z.has(t, "the code", func() bool { return slices.Contains(z.files, "retry.go") })
	k.say("where do we wait longer?")
	k.seesAgain("that is all", 2)
	k.say("/memory sync")
	k.sees("in sync")
	k.quit()

	z.mu.Lock()
	defer z.mu.Unlock()
	if slices.Contains(z.files, "settings.env") {
		t.Error("a file with secrets went to the server")
	}
	mu.Lock()
	defer mu.Unlock()
	if last := seen[len(seen)-1]; !strings.Contains(last, "retry.go") {
		t.Errorf("the search on the server gives %q", last)
	}
}
