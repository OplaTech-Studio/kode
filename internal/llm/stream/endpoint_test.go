package stream_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

const (
	testKey  = "sk-very-secret-1"
	testType = "application/x-test-stream"
)

// endpointFor serves handler and returns an endpoint for it, with the function
// that asks it for one answer.
func endpointFor(t *testing.T, handler http.HandlerFunc) (*stream.Endpoint, func(context.Context, llm.ChatRequest) (*http.Request, error)) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return endpointAt(srv.URL)
}

// endpointAt is endpointFor of a server that runs already.
func endpointAt(url string) (*stream.Endpoint, func(context.Context, llm.ChatRequest) (*http.Request, error)) {
	e := stream.New(stream.Endpoint{
		BaseURL: url + "/", APIKey: config.NewSecret(testKey),
		IdleTimeout: 5 * time.Second, RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond,
	})
	return e, func(ctx context.Context, req llm.ChatRequest) (*http.Request, error) {
		payload, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		return stream.Post(ctx, e.BaseURL+"/chat", testType, http.Header{"X-Key": {testKey}}, payload)
	}
}

// readText shows the whole body as text.
func readText(body io.Reader, reply *stream.Reply) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return reply.Emit(llm.StreamEvent{TextDelta: string(data)})
}

func TestTheKeyIsInNoErrorAndNoLog(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	e, build := endpointFor(t, func(w http.ResponseWriter, r *http.Request) {
		status := http.StatusTooManyRequests
		if calls.Add(1) > 1 {
			status = http.StatusBadRequest
		}
		http.Error(w, fmt.Sprintf(`{"error":{"message":"bad key %s"}}`, r.Header.Get("X-Key")), status)
	})
	core, logs := observer.New(zap.DebugLevel)
	ctx := logging.WithLogger(context.Background(), zap.New(core))
	var seen []error
	ctx = llm.WithRetryNotice(ctx, func(next llm.Retry) { seen = append(seen, next.Err) })

	_, err := e.Chat(ctx, llm.ChatRequest{Model: "m"}, nil, build, readText)
	seen = append(seen, err)
	seen = append(seen, e.Embed(ctx, "m", nil, func(ctx context.Context) (*http.Request, error) {
		return build(ctx, llm.ChatRequest{})
	}))

	if len(seen) != 3 || logs.Len() != 2 {
		t.Fatalf("got %d errors and %d log entries, want 3 and 2", len(seen), logs.Len())
	}
	for _, err := range seen {
		text := fmt.Sprintf("%v %+v", err, err)
		if api, ok := errors.AsType[*llm.APIError](err); ok {
			text += api.Status.Error()
		}
		if strings.Contains(text, testKey) || !strings.Contains(text, "bad key [REDACTED]") {
			t.Errorf("error = %s", text)
		}
	}
	for _, entry := range logs.All() {
		if text := fmt.Sprint(entry.Message, entry.ContextMap()); strings.Contains(text, testKey) || !strings.Contains(text, "bad key [REDACTED]") {
			t.Errorf("log entry = %s", text)
		}
	}
}

func TestFailureInTheStream(t *testing.T) {
	t.Parallel()
	overloaded := []byte(`{"type":"overloaded_error","message":"Overloaded, key ` + testKey + `"}`)
	for _, tc := range []struct {
		name      string
		decode    func(attempt int32, reply *stream.Reply) error
		wantCalls int32
		wantErr   string
	}{
		{
			name: "a status before anything was seen is tried again",
			decode: func(attempt int32, reply *stream.Reply) error {
				if attempt == 1 {
					return reply.Fail(529, overloaded)
				}
				return reply.Emit(llm.StreamEvent{TextDelta: "ok"})
			},
			wantCalls: 2,
		},
		{
			name:      "a status that stays is that of the answer",
			decode:    func(_ int32, reply *stream.Reply) error { return reply.Fail(529, overloaded) },
			wantCalls: 10,
			wantErr:   "API 529: Overloaded, key [REDACTED]",
		},
		{
			name: "an answer that broke off is asked for twice more",
			decode: func(_ int32, reply *stream.Reply) error {
				if err := reply.Emit(llm.StreamEvent{TextDelta: "half"}); err != nil {
					return err
				}
				return reply.Fail(529, overloaded)
			},
			wantCalls: 3,
			wantErr:   "API 529: Overloaded, key [REDACTED]",
		},
		{
			name: "the text of the last try is the answer",
			decode: func(attempt int32, reply *stream.Reply) error {
				if attempt < 3 {
					_ = reply.Emit(llm.StreamEvent{TextDelta: "half"})
					return io.ErrUnexpectedEOF
				}
				return reply.Emit(llm.StreamEvent{TextDelta: "ok"})
			},
			wantCalls: 3,
		},
		{
			name: "reasoning may be shown once more",
			decode: func(attempt int32, reply *stream.Reply) error {
				if err := reply.Emit(llm.StreamEvent{ReasoningDelta: "hm"}); err != nil {
					return err
				}
				if attempt == 1 {
					return reply.Fail(529, overloaded)
				}
				return reply.Emit(llm.StreamEvent{TextDelta: "ok"})
			},
			wantCalls: 2,
		},
		{
			name:      "an error without a status is final",
			decode:    func(_ int32, reply *stream.Reply) error { return reply.Fail(0, []byte("broken")) },
			wantCalls: 1,
			wantErr:   "upstream stream error: broken",
		},
		{
			name:      "what the answer keeps is bounded",
			decode:    func(_ int32, reply *stream.Reply) error { return reply.Grow(17 << 20) },
			wantCalls: 1,
			wantErr:   "assistant response exceeds 16777216 bytes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", testType)
			})
			resp, err := e.Chat(context.Background(), llm.ChatRequest{Model: "m"}, nil, build,
				func(_ io.Reader, reply *stream.Reply) error { return tc.decode(calls.Load(), reply) })
			if got := fmt.Sprint(err); err != nil && got != tc.wantErr || err == nil && (tc.wantErr != "" || resp.Message.Content != "ok") {
				t.Errorf("content = %q, err = %v; want err %q", resp.Message.Content, err, tc.wantErr)
			}
			if calls.Load() != tc.wantCalls {
				t.Errorf("requests = %d, want %d", calls.Load(), tc.wantCalls)
			}
		})
	}
}

// failingClient answers twice with an error, each time after its usage.
type failingClient struct {
	*stream.Endpoint
	build    func(context.Context, llm.ChatRequest) (*http.Request, error)
	requests *atomic.Int32
}

func (c failingClient) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

func (c failingClient) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	return c.Chat(ctx, req, onEvent, c.build, func(_ io.Reader, reply *stream.Reply) error {
		reply.Usage = &llm.TokenUsage{InputTokens: 100_000, OutputTokens: 10_000}
		if c.requests.Load() < 3 {
			return reply.Fail(http.StatusBadGateway, []byte("a call nobody can read"))
		}
		return reply.Emit(llm.StreamEvent{TextDelta: "ok"})
	})
}

// A provider bills an answer that kode cannot use like any other.
func TestFailedAnswersAreSpent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		limit        float64
		wantRequests int32
		wantTokens   int // of the failed answers: the caller records the good one
		wantErr      string
	}{
		{"no limit", 0, 3, 200_000, ""},
		{"room for all", 1, 3, 200_000, ""},
		{"room for one", 0.1, 1, 100_000, "stopped by the spend cap: $0.2000 spent of $0.1 (the last answer failed: API 502: a call nobody can read)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := failingClient{requests: new(atomic.Int32)}
			client.Endpoint, client.build = endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
				client.requests.Add(1)
				w.Header().Set("Content-Type", testType)
			})
			router, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
				Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := router.SetSpendCap(tc.limit); err != nil {
				t.Fatal(err)
			}
			metered, _, err := router.Main()
			if err != nil {
				t.Fatal(err)
			}
			resp, err := metered.StreamChat(context.Background(), llm.ChatRequest{Model: "m"}, nil)
			if tc.wantErr == "" && (err != nil || resp.Message.Content != "ok") || tc.wantErr != "" && fmt.Sprint(err) != tc.wantErr {
				t.Errorf("content = %q, err = %v", resp.Message.Content, err)
			}
			if errors.Is(err, llm.ErrSpendCap) != (tc.wantErr != "") {
				t.Errorf("err = %v", err)
			}
			if got := router.Summary().InputTokens; client.requests.Load() != tc.wantRequests || got != tc.wantTokens {
				t.Errorf("%d requests and %d tokens of failed answers", client.requests.Load(), got)
			}
		})
	}
}

type decodingClient struct {
	*stream.Endpoint
	build  func(context.Context, llm.ChatRequest) (*http.Request, error)
	decode func(io.Reader, *stream.Reply) error
}

func (c decodingClient) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

func (c decodingClient) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	return c.Chat(ctx, req, onEvent, c.build, c.decode)
}

// say writes the same text again and again until kode has had enough, or n bytes once.
func say(reply *stream.Reply, n int) error {
	if n > 0 {
		return cmp.Or(reply.Emit(llm.StreamEvent{TextDelta: strings.Repeat("x", n)}), io.ErrUnexpectedEOF)
	}
	for {
		if err := reply.Emit(llm.StreamEvent{TextDelta: "the same again. "}); err != nil {
			return err
		}
	}
}

func callAgainAndAgain(reply *stream.Reply) error {
	for {
		if err := reply.AddToolCall(stream.ToolCallDelta{ID: "c", Name: "bash", Arguments: "echo again; "}); err != nil {
			return err
		}
	}
}

// The last count comes at the end of an answer. One that kode cut off, that broke on the way
// or that the user stopped has no end, and has cost its tokens all the same.
func TestAnswersWithoutAnEndAreSpent(t *testing.T) {
	t.Parallel()
	const asked = 4000 // bytes, so about a thousand tokens
	first := &llm.TokenUsage{InputTokens: 1000, CachedInputTokens: 900, OutputTokens: 1}
	for name, tc := range map[string]struct {
		sofar, usage *llm.TokenUsage // what the provider has said until then
		decode       func(context.CancelFunc, *stream.Reply) error
		in, out      int // in all tries
		finish       string
	}{
		"in circles, with no count":                   {nil, nil, func(_ context.CancelFunc, r *stream.Reply) error { return say(r, 0) }, 1000, 1100, llm.FinishRepeated},
		"in circles, with the first count":            {first, nil, func(_ context.CancelFunc, r *stream.Reply) error { return say(r, 0) }, 1000, 1100, llm.FinishRepeated},
		"in circles, with a count of the input alone": {nil, &llm.TokenUsage{InputTokens: 1000}, func(_ context.CancelFunc, r *stream.Reply) error { return say(r, 0) }, 1000, 1100, llm.FinishRepeated},
		"a call in circles":                           {nil, nil, func(_ context.CancelFunc, r *stream.Reply) error { return callAgainAndAgain(r) }, 1000, 4100, "length"},
		"it broke":                                    {nil, nil, func(_ context.CancelFunc, r *stream.Reply) error { return say(r, 400) }, 3000, 300, ""},
		"it broke after the first count":              {first, nil, func(_ context.CancelFunc, r *stream.Reply) error { return say(r, 400) }, 3000, 300, ""},
		"the user stopped it":                         {first, nil, func(stop context.CancelFunc, r *stream.Reply) error { _ = say(r, 400); stop(); return context.Canceled }, 1000, 100, ""},
		"it broke before anything came":               {nil, nil, func(context.CancelFunc, *stream.Reply) error { return io.ErrUnexpectedEOF }, 3000, 0, ""},
		"the provider opened it to refuse it": {first, nil, func(_ context.CancelFunc, r *stream.Reply) error {
			return r.Fail(http.StatusServiceUnavailable, []byte("overloaded"))
		}, 0, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			client := decodingClient{decode: func(_ io.Reader, r *stream.Reply) error {
				r.SoFar, r.Usage = tc.sofar, tc.usage
				return tc.decode(stop, r)
			}}
			client.Endpoint, client.build = endpointFor(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Type", testType) })
			got, resp, err := spentOn(ctx, t, client, strings.Repeat("x", asked))
			if resp.FinishReason != tc.finish || (err == nil) != (tc.finish != "") || err == nil && !resp.Usage.Estimated {
				t.Fatalf("%q, usage %+v, %v", resp.FinishReason, resp.Usage, err)
			}
			cached := 0
			if tc.sofar != nil {
				cached = tc.in * 9 / 10
			}
			// About as much as it was: an estimate may be some tokens beside it.
			near := func(got, want int) bool { return got >= want*9/10 && got <= want*11/10 }
			if !near(got.InputTokens, tc.in) || !near(got.OutputTokens, tc.out) || got.CachedInputTokens != cached {
				t.Errorf("counted %d in, %d of them cached, and %d out", got.InputTokens, got.CachedInputTokens, got.OutputTokens)
			}
		})
	}
}

// spentOn asks client through a Router with a cap, and returns what that has counted. The next
// request is refused only once the cap is below that.
func spentOn(ctx context.Context, t *testing.T, client llm.Client, prompt string) (llm.UsageSummary, llm.ChatResponse, error) {
	t.Helper()
	router, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
		Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 100, OutputPer1M: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	metered, spec, err := router.Main()
	if err != nil {
		t.Fatal(err)
	}
	req := llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: prompt}}}
	ask := func(limit float64) (llm.ChatResponse, error) {
		if err := router.SetSpendCap(limit); err != nil {
			t.Fatal(err)
		}
		return metered.StreamChat(llm.WithRetryNotice(ctx, func(llm.Retry) {}), req, nil)
	}
	resp, err := ask(100)
	if resp.HasUsage { // as the caller does
		router.RecordUsage(spec, resp.Usage)
	}
	got := router.Summary()
	if _, err := ask(100); errors.Is(err, llm.ErrSpendCap) {
		t.Errorf("the next request: %v", err)
	}
	if _, err := ask(0.01); errors.Is(err, llm.ErrSpendCap) != (got.TotalCostUSD > 0.01) {
		t.Errorf("a request over the cap: %v", err)
	}
	return got, resp, err
}

// The answer must be of the type the protocol asked for, which is not always
// server-sent events.
func TestAnswerOfAnotherMediaTypeIsRefused(t *testing.T) {
	t.Parallel()
	contentType := testType + "; charset=utf-8"
	e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, "hello")
	})
	resp, err := e.Chat(context.Background(), llm.ChatRequest{Model: "m"}, nil, build, readText)
	if err != nil || resp.Message.Content != "hello" {
		t.Fatalf("content = %q, err = %v", resp.Message.Content, err)
	}
	contentType = "text/event-stream"
	if _, err := e.Chat(context.Background(), llm.ChatRequest{Model: "m"}, nil, build, readText); !errors.Is(err, llm.ErrInvalidStreamContentType) {
		t.Errorf("err = %v, want ErrInvalidStreamContentType", err)
	}
}

func TestStateGoesBackOnlyToItsProtocolAndModel(t *testing.T) {
	t.Parallel()
	// Spaces, a tag and a line separator: what encoding JSON again would change.
	state := []byte("{ \"signature\" : \"<a&b>\u2028\" }\n")
	var sent []string
	e, build := endpointFor(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		w.Header().Set("Content-Type", testType)
	})
	e.Protocol = config.ProtocolAnthropic
	ask := func(model string, history []llm.Message) llm.Message {
		t.Helper()
		resp, err := e.Chat(context.Background(), llm.ChatRequest{Model: model, Messages: history}, nil, build, func(_ io.Reader, reply *stream.Reply) error {
			reply.State = state
			return reply.Emit(llm.StreamEvent{TextDelta: "ok"})
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp.Message
	}

	msg := ask("m1", nil)
	if s := msg.State; s == nil || s.Protocol != config.ProtocolAnthropic || s.Model != "m1" || !bytes.Equal(s.Data, state) {
		t.Fatalf("state = %+v", msg.State)
	}
	history := []llm.Message{{Role: llm.RoleUser, Content: "hi"}, msg}
	ask("m1", history)
	ask("m2", history)
	ask("m1", history)
	e.Protocol = config.ProtocolGemini
	ask("m1", history)

	if !strings.Contains(sent[1], "provider_state") || sent[1] != sent[3] {
		t.Errorf("the same history gave\n%s\nand then\n%s", sent[1], sent[3])
	}
	if strings.Contains(sent[2], "provider_state") {
		t.Errorf("another model got the state: %s", sent[2])
	}
	if strings.Contains(sent[4], "provider_state") {
		t.Errorf("another protocol got the state: %s", sent[4])
	}
	if history[1].State == nil {
		t.Error("a request to another model took the state out of the history")
	}
}

// The index asks for embeddings in the background, where nobody would end it.
func TestAStalledEmbeddingsAnswerEnds(t *testing.T) {
	t.Parallel()
	stop := make(chan struct{})
	e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[`)
		w.(http.Flusher).Flush()
		<-stop
	})
	t.Cleanup(func() { close(stop) })
	e.IdleTimeout = 50 * time.Millisecond
	err := e.Embed(t.Context(), "m", &struct{}{}, func(ctx context.Context) (*http.Request, error) {
		return build(ctx, llm.ChatRequest{})
	})
	if !errors.Is(err, llm.ErrStreamIdleTimeout) {
		t.Errorf("Embed = %v, want the idle timeout", err)
	}
}
