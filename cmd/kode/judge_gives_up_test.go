package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// newJudgedApp is a session in auto mode, whose fast model is "quick".
func newJudgedApp(t *testing.T, url string) *app {
	t.Helper()
	home, repo := newTUITestRepo(t, url, "  fast: {provider: default, model: quick, context_window: 100000}\n")
	inst, err := newApp(cliOptions{CWD: repo, HomeDir: home, PermissionMode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	inst.activity = ui.NewActivity(ui.NewRenderer(io.Discard, ui.NewStyles(false)), false, nil)
	return inst
}

// The user is not asked because the fast model says something else than yes or no: the main
// one is asked first.
func TestTheMainModelJudgesWhenTheFastOneCannot(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		asked = append(asked, body.Model)
		mu.Unlock()
		answer := "I would rather not say"
		if body.Model != "quick" {
			answer = `{"allow": true, "reason": "asked for"}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range sseAnswerFrames(answer) {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	inst := newJudgedApp(t, srv.URL)
	res, ok := newAutoJudge(inst).decide(t.Context(), ui.ShellPrompt{Command: "make", Reason: "x"}.Request())
	if !ok || !res.Approved || !slices.Equal(asked, []string{"quick", "test-main"}) {
		t.Errorf("%+v, %v, after asking %q", res, ok, asked)
	}
}

// A question that the second model should have answered says why it comes to the user.
func TestTheUserLearnsWhyTheSecondModelDidNotDecide(t *testing.T) {
	t.Parallel()
	inst := newJudgedApp(t, "http://127.0.0.1:1")
	answer, answerErr := `{"allow": false, "reason": "it prints a key"}`, error(nil)
	j := &autoJudge{app: inst, auth: func(context.Context) *agent.Authorizer { return inst.Authorizer }, ask: func(context.Context, string) (string, error) { return answer, answerErr }}
	req := ui.ShellPrompt{Command: "make", Reason: "x"}.Request()
	left := func() string {
		t.Helper()
		res, ok := j.decide(t.Context(), req)
		if ok || res.Approved {
			t.Errorf("it decides: %+v", res)
		}
		return res.Feedback
	}
	for range maxJudgeRefusals {
		if res, ok := j.decide(t.Context(), req); !ok || res.Approved {
			t.Fatalf("a no gives %+v, %v", res, ok)
		}
	}
	if why := left(); !strings.Contains(why, "refused 3 times in a row, the last time because: it prints a key") {
		t.Errorf("after its refusals: %q", why)
	}
	answer = "hm"
	if why := left(); !strings.Contains(why, "no yes and no no") {
		t.Errorf("after an answer that is none: %q", why)
	}
	answerErr = errors.New("no connection")
	if why := left(); !strings.Contains(why, "did not answer: no connection") {
		t.Errorf("after an error: %q", why)
	}
	req.Person = true
	if why := left(); why != "" {
		t.Errorf("about what only a person can allow: %q", why)
	}
}
