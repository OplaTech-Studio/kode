package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestLessonsAreAListOfTheirOwnInMemory(t *testing.T) {
	t.Parallel()
	mine := []string{"- [api] uses_db postgres", "# heading"}
	lines := withLessons(mine, []string{"a", "b"}, nil)
	if want := []string{mine[0], mine[1], lessonsHead, "- a", "- b"}; !slices.Equal(lines, want) {
		t.Fatalf("got %q", lines)
	}
	lines = withLessons(append(lines, "", "- pinned later"), []string{"c"}, []string{"a"})
	if want := []string{mine[0], mine[1], lessonsHead, "- b", "- c", "", "- pinned later"}; !slices.Equal(lines, want) {
		t.Fatalf("got %q", lines)
	}
	for i := range 20 {
		lines = withLessons(lines, []string{fmt.Sprint("n", i)}, nil)
	}
	_, lessons, after := splitLessons(lines)
	if len(lessons) != maxLessons || lessons[0] != "n8" || !slices.Equal(after, []string{"", "- pinned later"}) {
		t.Errorf("kept %q, then %q", lessons, after)
	}
	if got := withLessons(lines, nil, lessons); !slices.Equal(got, []string{mine[0], mine[1], "", "- pinned later"}) {
		t.Errorf("an empty list leaves %q", got)
	}
}

// What a long turn in auto mode had to find out is in MEMORY.md after it, where the
// next session reads it, and the user is told.
func TestALongTurnLeavesNotesForTheNextSession(t *testing.T) {
	t.Parallel()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		delta := map[string]any{"content": "It is done."}
		finish := "stop"
		var body struct{ Messages []llm.Message }
		_ = json.Unmarshal(raw, &body)
		switch last := body.Messages[len(body.Messages)-1].Content; {
		case strings.Contains(last, "[This is kode, not the user.] The next session"):
			delta["content"] = "+ `python3` is missing here, use awk\n+ the key is sk-abcdefghijklmnopqrstuvwxyz123456"
		case calls < lessonCalls:
			calls++
			path := fmt.Sprintf(`{"path":"missing-%d.txt"}`, calls)
			delta = map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprint("c", calls), "type": "function", "function": map[string]any{"name": "read_file", "arguments": path}}}}
			finish = "tool_calls"
		}
		frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": finish}},
			"usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 10, "prompt_tokens_details": map[string]any{"cached_tokens": 900}}})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
	}))
	t.Cleanup(srv.Close)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "permissions:\n  default_mode: auto\nui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("find it\r")
	waitForOutput(t, out, "noted for the next session: `python3` is missing here, use awk")
	end()
	found, _ := filepath.Glob(filepath.Join(homeDir, "projects", "*", "MEMORY.md"))
	if len(found) != 1 {
		t.Fatalf("MEMORY.md: %q", found)
	}
	text, err := os.ReadFile(found[0])
	if err != nil || !strings.HasPrefix(string(text), lessonsHead+"\n- `python3` is missing here, use awk\n- the key is ") || strings.Contains(string(text), "sk-abc") {
		t.Errorf("%v: %s", err, text)
	}
}

func TestTheModelIsAskedForNotesOnlyAfterLongWorkThatWentWrong(t *testing.T) {
	t.Parallel()
	good := agent.TurnOutcome{HasUsage: true, LastUsage: llm.TokenUsage{InputTokens: 100, CachedInputTokens: 90}}
	for name, change := range map[string]func(*learner, *agent.TurnOutcome){
		"default mode": func(l *learner, _ *agent.TurnOutcome) { _ = l.app.Authorizer.SetMode(agent.ModeDefault) },
		"turned off":   func(l *learner, _ *agent.TurnOutcome) { l.app.Config.Memory.Learn = false },
		"short":        func(l *learner, _ *agent.TurnOutcome) { l.calls.Add(-1) },
		"few failures": func(l *learner, _ *agent.TurnOutcome) { l.failed.Add(-1) },
		"not cached":   func(_ *learner, o *agent.TurnOutcome) { o.LastUsage.CachedInputTokens = 10 },
		"stopped":      func(_ *learner, o *agent.TurnOutcome) { o.StoppedByUser = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Config: config.PermissionsConfig{DefaultMode: "auto"}, WorktreeRoot: t.TempDir(), Shell: "zsh"})
			if err != nil {
				t.Fatal(err)
			}
			l := &learner{app: &app{Authorizer: auth, Config: config.Config{Memory: config.MemoryConfig{Learn: true}}}}
			l.calls.Store(lessonCalls)
			l.failed.Store(lessonFailures)
			outcome := good
			change(l, &outcome)
			l.afterTurn(context.Background(), outcome)
			if l.asking.Load() || l.failed.Load() == 0 {
				t.Error("the model is asked")
			}
		})
	}
}
