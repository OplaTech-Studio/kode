package agent_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// slowClient answers for every model but main, which does what slow says.
type slowClient struct {
	llm.Client
	asked []string
	slow  func(ctx context.Context, onEvent func(llm.StreamEvent) error) error
}

func (c *slowClient) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.asked = append(c.asked, req.Model)
	if req.Model == "main" {
		if err := c.slow(ctx, onEvent); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "answer from " + req.Model}}, nil
}

// untilStopped waits like a provider that does not answer.
func untilStopped(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return errors.New("nobody stopped the request")
	}
}

func TestAnotherModelTakesOverARequestThatOnlyWaits(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		slow func(choose func(string)) func(context.Context, func(llm.StreamEvent) error) error
		want []string
	}{
		"nothing has come yet": {func(choose func(string)) func(context.Context, func(llm.StreamEvent) error) error {
			return func(ctx context.Context, _ func(llm.StreamEvent) error) error {
				choose("small")
				return untilStopped(ctx)
			}
		}, []string{"main", "small"}},
		"the answer is on its way": {func(choose func(string)) func(context.Context, func(llm.StreamEvent) error) error {
			return func(ctx context.Context, onEvent func(llm.StreamEvent) error) error {
				_ = onEvent(llm.StreamEvent{TextDelta: "answer"})
				choose("small")
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(50 * time.Millisecond):
					return nil
				}
			}
		}, []string{"main"}},
		"the answer broke off and the next try is far": {func(choose func(string)) func(context.Context, func(llm.StreamEvent) error) error {
			return func(ctx context.Context, onEvent func(llm.StreamEvent) error) error {
				_ = onEvent(llm.StreamEvent{TextDelta: "answ"})
				choose("small")
				llm.RetryNoticeFromContext(ctx)(llm.Retry{Attempt: 2, Most: 10, Delay: time.Minute, Err: errors.New("cut")})
				return untilStopped(ctx)
			}
		}, []string{"main", "small"}},
		"the same model with more thought": {func(choose func(string)) func(context.Context, func(llm.StreamEvent) error) error {
			return func(ctx context.Context, _ func(llm.StreamEvent) error) error {
				choose("main")
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(50 * time.Millisecond):
					return nil
				}
			}
		}, []string{"main"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var router *llm.Router
			client := &slowClient{}
			client.slow = tc.slow(func(model string) {
				if _, _, err := router.SelectMain(model, ""); err != nil {
					t.Error(err)
				}
			})
			var err error
			router, err = llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
				Main:    config.ModelSpec{Model: "main", ContextWindow: 100_000},
				Choices: []config.ModelSpec{{Model: "small", ContextWindow: 100_000}, {Model: "main", ContextWindow: 100_000}},
			})
			if err != nil {
				t.Fatal(err)
			}
			sess, err := agent.NewSession(agent.SessionOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ctx := llm.WithRetryNotice(t.Context(), func(llm.Retry) {})
			out, err := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router}).RunTurn(ctx, "hello", agent.TurnHooks{
				OnStreamDelta: func(llm.StreamEvent) error { return nil },
			})
			if want := "answer from " + tc.want[len(tc.want)-1]; err != nil || out.FinalMessage.Content != want || !slices.Equal(client.asked, tc.want) {
				t.Fatalf("%q, %v, asked %v; want %q from %v", out.FinalMessage.Content, err, client.asked, want, tc.want)
			}
		})
	}
}

// The user who stops the turn and the one who switches are told apart.
func TestStoppingATurnIsNotASwitch(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(t.Context())
	client := &slowClient{slow: func(ctx context.Context, _ func(llm.StreamEvent) error) error {
		stop()
		return untilStopped(ctx)
	}}
	router, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{Main: config.ModelSpec{Model: "main", ContextWindow: 100_000}})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := agent.NewSession(agent.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router}).RunTurn(ctx, "hello", agent.TurnHooks{}); !errors.Is(err, context.Canceled) || len(client.asked) != 1 {
		t.Fatalf("%v after asking %v, want the turn canceled", err, client.asked)
	}
}

// A backup that is set while the provider keeps the request waiting helps that
// request, too.
func TestABackupHelpsTheRequestThatWaits(t *testing.T) {
	t.Parallel()
	var router *llm.Router
	client := &slowClient{}
	client.slow = func(ctx context.Context, _ func(llm.StreamEvent) error) error {
		if len(client.asked) == 1 {
			router.SetFallbacks([]string{"small"})
			return untilStopped(ctx)
		}
		return llm.NewAPIError(&httpclient.StatusError{StatusCode: http.StatusTooManyRequests}, "main")
	}
	router, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
		Main:    config.ModelSpec{Model: "main", ContextWindow: 100_000},
		Choices: []config.ModelSpec{{Model: "small", ContextWindow: 100_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := agent.NewSession(agent.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router}).RunTurn(t.Context(), "hello", agent.TurnHooks{})
	if want := []string{"main", "main", "small"}; err != nil || out.FinalMessage.Content != "answer from small" || !slices.Equal(client.asked, want) {
		t.Fatalf("%q, %v, asked %v; want an answer from %v", out.FinalMessage.Content, err, client.asked, want)
	}
}
