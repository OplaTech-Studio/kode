package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// judgeModel answers after a while, or when nobody waits any more.
type judgeModel struct {
	llm.Client
	after time.Duration
	says  string
	err   error
	asked atomic.Int32
}

func (m *judgeModel) StreamChat(ctx context.Context, _ llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	m.asked.Add(1)
	select {
	case <-ctx.Done():
		return llm.ChatResponse{}, ctx.Err()
	case <-time.After(m.after):
	}
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: m.says}}, m.err
}

// An agent waits for the second model, so a slow one is not waited for alone.
func TestASlowJudgeIsNotWaitedForAlone(t *testing.T) {
	t.Parallel()
	const yes, never = `{"allow": true, "reason": "fine"}`, time.Hour
	broken := errors.New("bad gateway")
	for name, c := range map[string]struct {
		fast, main   *judgeModel
		one          bool // both are the same model
		want         string
		asked, main2 int32
	}{
		"the fast one is fast":   {fast: &judgeModel{says: yes}, main: &judgeModel{says: "?"}, want: yes, asked: 1},
		"the fast one is slow":   {fast: &judgeModel{after: never}, main: &judgeModel{says: yes}, want: yes, asked: 1, main2: 1},
		"the fast one fails":     {fast: &judgeModel{err: broken}, main: &judgeModel{says: yes}, want: yes, asked: 1, main2: 1},
		"it says something else": {fast: &judgeModel{says: "well"}, main: &judgeModel{says: yes}, want: yes, asked: 1, main2: 1},
		"slow, but the first":    {fast: &judgeModel{after: 300 * time.Millisecond, says: yes}, main: &judgeModel{after: never}, want: yes, asked: 1, main2: 1},
		"there is only one":      {fast: &judgeModel{after: 300 * time.Millisecond, says: yes}, main: &judgeModel{}, one: true, want: yes, asked: 1},
		"neither of them can":    {fast: &judgeModel{err: broken}, main: &judgeModel{says: "well"}, want: "well", asked: 1, main2: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			models := config.ModelsConfig{Main: config.ModelSpec{Provider: "b", Model: "main"}, Fast: config.ModelSpec{Provider: "a", Model: "fast"}}
			if c.one {
				models.Main = models.Fast
			}
			router, err := llm.NewRouter(map[string]llm.Client{"a": c.fast, "b": c.main}, models)
			if err != nil {
				t.Fatal(err)
			}
			j := &autoJudge{app: &app{LLMRouter: router}, patience: 100 * time.Millisecond}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			answer, err := j.askModels(ctx, "may it?")
			if answer != c.want || c.want == yes && err != nil || c.fast.asked.Load() != c.asked || c.main.asked.Load() != c.main2 {
				t.Errorf("%q, %v; asked %d and %d times", answer, err, c.fast.asked.Load(), c.main.asked.Load())
			}
		})
	}
}

func TestAJudgeThatNeverAnswersIsGivenUp(t *testing.T) {
	t.Parallel()
	router, err := llm.NewRouter(map[string]llm.Client{"a": &judgeModel{after: time.Hour}}, config.ModelsConfig{Main: config.ModelSpec{Provider: "a", Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeoutCause(t.Context(), 200*time.Millisecond, errors.New("no answer in time"))
	defer cancel()
	j := &autoJudge{app: &app{LLMRouter: router}, patience: 50 * time.Millisecond}
	if answer, err := j.askModels(ctx, "may it?"); answer != "" || err == nil || !strings.Contains(err.Error(), "no answer in time") {
		t.Errorf("%q, %v", answer, err)
	}
}

// Of two models that fail in different ways the one that will be back counts: a key that is refused
// says nothing of the quota of the other.
func TestTheJudgeThatWillBeBackCounts(t *testing.T) {
	t.Parallel()
	status := func(code int) error {
		return llm.NewAPIError(&httpclient.StatusError{StatusCode: code, RetryAfter: time.Hour, Body: "quota"}, "m")
	}
	const soon = 50 * time.Millisecond
	for name, c := range map[string]struct {
		fast, main *judgeModel
		later      bool
	}{
		"the quota, then the key":          {&judgeModel{err: status(http.StatusTooManyRequests)}, &judgeModel{err: status(http.StatusUnauthorized), after: soon}, true},
		"the key, then the quota":          {&judgeModel{err: status(http.StatusUnauthorized)}, &judgeModel{err: status(http.StatusTooManyRequests), after: soon}, true},
		"the quota, then nonsense":         {&judgeModel{err: status(http.StatusTooManyRequests)}, &judgeModel{says: "well"}, true},
		"two keys":                         {&judgeModel{err: status(http.StatusUnauthorized)}, &judgeModel{err: status(http.StatusForbidden)}, false},
		"a key, then a model of that name": {&judgeModel{err: status(http.StatusUnauthorized)}, &judgeModel{err: status(http.StatusNotFound)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			router, err := llm.NewRouter(map[string]llm.Client{"a": c.fast, "b": c.main}, config.ModelsConfig{
				Main: config.ModelSpec{Provider: "b", Model: "main"}, Fast: config.ModelSpec{Provider: "a", Model: "fast"},
			})
			if err != nil {
				t.Fatal(err)
			}
			j := &autoJudge{app: &app{LLMRouter: router}, patience: time.Hour, pause: time.Minute}
			_, later, err := j.answer(t.Context(), "may it?", false)
			if later != c.later || later && err.Error() != "the quota is used up (HTTP 429)" || c.main.asked.Load() != 1 {
				t.Errorf("later %v, %v", later, err)
			}
		})
	}
}
