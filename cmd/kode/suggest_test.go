package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestSuggestionsAreAskedForOnlyWhenTheyHelp(t *testing.T) {
	t.Parallel()
	cached := llm.TokenUsage{InputTokens: 1000, CachedInputTokens: 900}
	for _, tc := range []struct {
		name, mode string
		outcome    agent.TurnOutcome
		change     func(*suggester)
		want       bool
	}{
		{"auto, cached", "auto", agent.TurnOutcome{HasUsage: true, LastUsage: cached}, nil, true},
		{"auto, cold", "auto", agent.TurnOutcome{HasUsage: true, LastUsage: llm.TokenUsage{InputTokens: 1000, CachedInputTokens: 200}}, nil, false},
		{"auto, not known", "auto", agent.TurnOutcome{}, nil, false},
		{"on, cold", "on", agent.TurnOutcome{}, nil, true},
		{"off, cached", "off", agent.TurnOutcome{HasUsage: true, LastUsage: cached}, nil, false},
		{"cut short", "on", agent.TurnOutcome{Incomplete: true}, nil, false},
		{"declined", "on", agent.TurnOutcome{StoppedByUser: true}, nil, false},
		{"plan mode", "on", agent.TurnOutcome{}, func(s *suggester) { _ = s.app.Authorizer.SetMode(agent.ModePlan) }, false},
		{"a loop sends the next one", "on", agent.TurnOutcome{}, func(s *suggester) { s.loopCmd.prompt = "is it green?" }, false},
		{"the next one comes by itself", "on", agent.TurnOutcome{}, func(s *suggester) { s.app.looksAgain.Store(new(string)) }, false},
		{"nobody watches", "on", agent.TurnOutcome{}, func(s *suggester) { s.screen = false }, false},
		{"the model cannot do it", "on", agent.TurnOutcome{}, func(s *suggester) { s.misses.Store(maxSuggestMisses) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{WorktreeRoot: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			s := &suggester{app: &app{Authorizer: auth}, loopCmd: &promptLoop{}, screen: true}
			s.mode.Store(&tc.mode)
			if tc.change != nil {
				tc.change(s)
			}
			if got := s.wanted(tc.outcome); got != tc.want {
				t.Errorf("wanted = %v, want %v", got, tc.want)
			}
		})
	}
}

// A turn, the suggestion after it taken with tab and sent, and none any more
// once /config turned them off, which the config keeps.
func TestSuggestedMessageIsTakenAndSent(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) == 0 {
			return // it asks which models there are
		}
		last, answer := req.Messages[len(req.Messages)-1].Content, "fixed"
		if strings.Contains(last, "not the user") {
			last, answer = "SUGGEST", "run the tests"
		}
		mu.Lock()
		asked = append(asked, last)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"`+answer+`"},"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":900}}}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	requests := func(n int) []string {
		deadline := time.Now().Add(20 * time.Second)
		for {
			mu.Lock()
			got := slices.Clone(asked)
			mu.Unlock()
			if len(got) >= n || time.Now().After(deadline) {
				return got
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	inR, inW := io.Pipe()
	var out lockedTestBuf
	done := make(chan error, 1)
	go func() {
		done <- runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, Terminal: ui.Terminal(fakeAppTTY{}), OutputTerminal: true}, inR, &out, &bytes.Buffer{})
	}()
	_, _ = io.WriteString(inW, "fix it\r")
	waitForLockedBuf(t, &out, "run the tests")
	_, _ = io.WriteString(inW, "\t\r")
	requests(4) // fix it, its suggestion, run the tests, its suggestion
	_, _ = io.WriteString(inW, "/config prompt_suggestions=off\r")
	waitForLockedBuf(t, &out, "saved as ui.prompt_suggestions")
	_, _ = io.WriteString(inW, "thanks\r")
	requests(5)
	_, _ = io.WriteString(inW, "/cost\r")                    // no line under an answer has them
	waitForLockedBuf(t, &out, "for suggested messages, in ") // one or two: the key that takes one ends what is asked for the next
	_, _ = io.WriteString(inW, "/quit\r")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, want := requests(0), []string{"fix it", "SUGGEST", "run the tests", "SUGGEST", "thanks"}; !slices.Equal(got, want) {
		t.Errorf("asked %q, want %q", got, want)
	}
	raw, err := os.ReadFile(filepath.Join(homeDir, "config.yaml"))
	if err != nil || !strings.Contains(string(raw), "prompt_suggestions: "+config.SuggestionsOff) {
		t.Errorf("config.yaml: %v\n%s", err, raw)
	}
}
