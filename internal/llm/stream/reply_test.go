package stream_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

func fakeEndpoint(t *testing.T, respond func(*http.Request) (*http.Response, error)) *stream.Endpoint {
	t.Helper()
	e := stream.New(stream.Endpoint{
		BaseURL: "https://provider.invalid", APIKey: config.NewSecret(testKey),
		IdleTimeout: 2 * time.Second, RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond,
		HTTPClient: httpclient.New(httpclient.WithTransport(roundTripFunc(respond))),
	})
	return e
}

func okStream(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {testType}},
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

func chatBuild(e *stream.Endpoint) func(context.Context, llm.ChatRequest) (*http.Request, error) {
	return func(ctx context.Context, _ llm.ChatRequest) (*http.Request, error) {
		return stream.Post(ctx, e.BaseURL+"/chat", testType, http.Header{"X-Key": {testKey}}, []byte("{}"))
	}
}

func decodeWith(fn func(*stream.Reply) error) func(io.Reader, *stream.Reply) error {
	return func(_ io.Reader, reply *stream.Reply) error { return fn(reply) }
}

func TestToolCallsAssembleAcrossDeltasAndReportProgress(t *testing.T) {
	t.Parallel()
	e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
	var events []llm.StreamEvent
	resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, func(ev llm.StreamEvent) error {
		events = append(events, ev)
		return nil
	}, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		if err := reply.AddToolCall(stream.ToolCallDelta{Index: 0, ID: "call_1", Name: "read", Arguments: `{"pa`}); err != nil {
			return err
		}
		if err := reply.AddToolCall(stream.ToolCallDelta{Index: 0, Arguments: `th":"a.md"}`}); err != nil {
			return err
		}
		return reply.AddToolCall(stream.ToolCallDelta{Index: 2, ID: "call_2", Name: "noargs"})
	}))
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	calls := resp.Message.ToolCalls
	if len(calls) != 2 {
		t.Fatalf("tool calls = %+v, want 2", calls)
	}
	if calls[0].ID != "call_1" || calls[0].Name != "read" || calls[0].Arguments != `{"path":"a.md"}` {
		t.Errorf("first call = %+v", calls[0])
	}
	if calls[1].ID != "call_2" || calls[1].Name != "noargs" || calls[1].Arguments != "{}" {
		t.Errorf("second call = %+v", calls[1])
	}
	if len(events) != 3 || events[0].ToolName != "read" || events[0].ToolBytes != len(`{"pa`) ||
		events[1].ToolName != "read" || events[1].ToolBytes != len(`{"path":"a.md"}`) ||
		events[2].ToolName != "noargs" || events[2].ToolBytes != 0 {
		t.Errorf("events = %+v", events)
	}
}

func TestToolCallsGroupByIndexAndSeparateWholeParallelCalls(t *testing.T) {
	t.Parallel()
	e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
	resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		for _, d := range []stream.ToolCallDelta{
			{Index: 3, ID: "id3", Name: "third", Arguments: "{}"},
			{Index: 1, ID: "id1", Name: "first", Arguments: "{}"},
			{Index: 0, ID: "id0a", Name: "zero-a", Arguments: "{}"},
			{Index: 0, ID: "id0b", Name: "zero-b", Arguments: "{}"},
		} {
			if err := reply.AddToolCall(d); err != nil {
				return err
			}
		}
		return nil
	}))
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	calls := resp.Message.ToolCalls
	if len(calls) != 4 {
		t.Fatalf("calls = %+v, want 4", calls)
	}
	want := []string{"id0a", "id0b", "id1", "id3"}
	for i, id := range want {
		if calls[i].ID != id {
			t.Errorf("call %d = %+v, want ID %s", i, calls[i], id)
		}
	}

	resp, err = e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		if err := reply.AddToolCall(stream.ToolCallDelta{Index: 4, ID: "old", Name: "fn", Arguments: `{"a":`}); err != nil {
			return err
		}
		return reply.AddToolCall(stream.ToolCallDelta{Index: 4, ID: "new", Name: "other", Arguments: `1}`})
	}))
	if err != nil {
		t.Fatalf("Chat said: %v", err)
	}
	calls = resp.Message.ToolCalls
	if len(calls) != 1 || calls[0].ID != "new" || calls[0].Name != "fn" || calls[0].Arguments != `{"a":1}` {
		t.Fatalf("partial arguments were not joined: %+v", calls)
	}
}

func TestToolCallsRefuseBadIndexesNamesAndTooMany(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		decode func(*stream.Reply) error
		want   string
	}{
		{"negative index", func(r *stream.Reply) error {
			return r.AddToolCall(stream.ToolCallDelta{Index: -1, Name: "f"})
		}, "out of bounds"},
		{"index too high", func(r *stream.Reply) error {
			return r.AddToolCall(stream.ToolCallDelta{Index: 128, Name: "f"})
		}, "out of bounds"},
		{"too many calls", func(r *stream.Reply) error {
			if err := r.AddToolCall(stream.ToolCallDelta{Index: 0, ID: "base", Name: "f", Arguments: "{}"}); err != nil {
				return err
			}
			for i := 1; i < 128; i++ {
				if err := r.AddToolCall(stream.ToolCallDelta{Index: i, ID: "id", Name: "g", Arguments: "{}"}); err != nil {
					return err
				}
			}
			return r.AddToolCall(stream.ToolCallDelta{Index: 0, ID: "more", Name: "h", Arguments: "{}"})
		}, "more than 128 tool calls"},
		{"missing name", func(r *stream.Reply) error {
			return r.AddToolCall(stream.ToolCallDelta{Index: 0, ID: "id", Arguments: "{}"})
		}, "missing function name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return okStream(req)
			})
			_, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(tc.decode))
			if err == nil || !strings.Contains(err.Error(), tc.want) || calls.Load() != 1 {
				t.Errorf("err = %v after %d calls, want %q once", err, calls.Load(), tc.want)
			}
		})
	}
}

func TestToolCallIDsAreAlwaysUniqueAndArgumentsAreNeverMissing(t *testing.T) {
	t.Parallel()
	e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
	resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		reply.FinishReason = "length"
		for _, d := range []stream.ToolCallDelta{
			{Index: 0, ID: "same", Name: "a", Arguments: "{}"},
			{Index: 1, ID: "same", Name: "b", Arguments: "{}"},
			{Index: 2, Name: "c", Arguments: "   "},
		} {
			if err := reply.AddToolCall(d); err != nil {
				return err
			}
		}
		return nil
	}))
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	calls := resp.Message.ToolCalls
	if len(calls) != 3 || resp.FinishReason != "length" {
		t.Fatalf("calls = %+v, finish = %q", calls, resp.FinishReason)
	}
	seen := map[string]bool{}
	for i, c := range calls {
		if c.ID == "" || seen[c.ID] || c.ID == "call_" {
			t.Errorf("call %d has bad ID %q", i, c.ID)
		}
		seen[c.ID] = true
	}
	if calls[0].ID != "same" {
		t.Errorf("first duplicate ID = %q, want same", calls[0].ID)
	}
	if calls[2].Arguments != "{" {
		t.Errorf("cut empty arguments = %q, want {", calls[2].Arguments)
	}

	resp, err = e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		return reply.AddToolCall(stream.ToolCallDelta{Index: 0, ID: "id", Name: "f", Arguments: "  "})
	}))
	if err != nil {
		t.Fatalf("Chat without cut: %v", err)
	}
	if got := resp.Message.ToolCalls[0].Arguments; got != "{}" {
		t.Errorf("empty arguments = %q, want {}", got)
	}
}

func TestRepeatedTextEndsTheAnswerWithWhatCameBeforeTheLoop(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		emit func(*stream.Reply) error
		want func(llm.ChatResponse) bool
	}{
		{
			name: "text",
			emit: func(r *stream.Reply) error {
				for range 6 {
					if err := r.Emit(llm.StreamEvent{TextDelta: strings.Repeat("a", 800)}); err != nil {
						return err
					}
				}
				return nil
			},
			want: func(resp llm.ChatResponse) bool {
				return resp.Message.Content == "a" && resp.Message.ReasoningContent == "" && resp.FinishReason == llm.FinishRepeated
			},
		},
		{
			name: "reasoning",
			emit: func(r *stream.Reply) error {
				for range 6 {
					if err := r.Emit(llm.StreamEvent{ReasoningDelta: strings.Repeat("b", 800)}); err != nil {
						return err
					}
				}
				return nil
			},
			want: func(resp llm.ChatResponse) bool {
				return resp.Message.ReasoningContent == "b" && resp.Message.Content == "" && resp.FinishReason == llm.FinishRepeated
			},
		},
		{
			name: "under the window",
			emit: func(r *stream.Reply) error {
				for range 4 {
					if err := r.Emit(llm.StreamEvent{TextDelta: strings.Repeat("a", 800)}); err != nil {
						return err
					}
				}
				return nil
			},
			want: func(resp llm.ChatResponse) bool {
				return len(resp.Message.Content) == 3200 && resp.FinishReason != llm.FinishRepeated
			},
		},
		{
			name: "one big chunk is already sent",
			emit: func(r *stream.Reply) error {
				return r.Emit(llm.StreamEvent{TextDelta: strings.Repeat("a", 5000)})
			},
			want: func(resp llm.ChatResponse) bool {
				return len(resp.Message.Content) == 5000 && resp.FinishReason != llm.FinishRepeated
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
			resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(tc.emit))
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if !tc.want(resp) {
				t.Errorf("response = finish %q content %d reasoning %d", resp.FinishReason, len(resp.Message.Content), len(resp.Message.ReasoningContent))
			}
		})
	}
}

func TestEmitEventsAndCallbackFailure(t *testing.T) {
	t.Parallel()
	e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
	var events []llm.StreamEvent
	resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, func(ev llm.StreamEvent) error {
		events = append(events, ev)
		return nil
	}, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		if err := reply.Emit(llm.StreamEvent{}); err != nil {
			return err
		}
		if err := reply.Emit(llm.StreamEvent{TextDelta: "hello "}); err != nil {
			return err
		}
		return reply.Emit(llm.StreamEvent{ReasoningDelta: "thinking"})
	}))
	if err != nil || resp.Message.Content != "hello " || resp.Message.ReasoningContent != "thinking" {
		t.Fatalf("Chat = %+v, %v", resp, err)
	}
	if len(events) != 2 || events[0].TextDelta != "hello " || events[1].ReasoningDelta != "thinking" {
		t.Errorf("events = %+v", events)
	}

	callbackErr := errors.New("screen gone")
	var calls atomic.Int32
	e = fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return okStream(req)
	})
	_, err = e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, func(llm.StreamEvent) error { return callbackErr }, chatBuild(e),
		decodeWith(func(reply *stream.Reply) error {
			return reply.Emit(llm.StreamEvent{TextDelta: "partial"})
		}))
	if !errors.Is(err, callbackErr) || calls.Load() != 1 {
		t.Errorf("callback error = %v after %d calls, want %v once", err, calls.Load(), callbackErr)
	}
}

func TestEmitGrowthIsBoundedAndFailTruncatesLongMessages(t *testing.T) {
	t.Parallel()
	e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
	_, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		return reply.Emit(llm.StreamEvent{TextDelta: strings.Repeat("x", 17<<20)})
	}))
	if err == nil || !strings.Contains(err.Error(), "assistant response exceeds") {
		t.Fatalf("oversized emit error = %v", err)
	}

	e = fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
	long := strings.Repeat("é", 300)
	_, err = e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		if err := reply.Emit(llm.StreamEvent{TextDelta: "half"}); err != nil {
			return err
		}
		return reply.Fail(0, []byte(long))
	}))
	if err == nil || !strings.HasPrefix(err.Error(), "upstream stream error: ") {
		t.Fatalf("Fail error = %v", err)
	}
	if got := len([]rune(strings.TrimPrefix(err.Error(), "upstream stream error: "))); got != 256 {
		t.Errorf("truncated message has %d runes, want 256", got)
	}

	e = fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
	_, err = e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		return reply.Fail(0, []byte(`{"message":"provider says no"}`))
	}))
	if err == nil || err.Error() != "upstream stream error: provider says no" {
		t.Errorf("JSON stream failure = %v", err)
	}
}

func TestStatusCodeReadsNumbersStringsAndKnownTypes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw  string
		want int
	}{
		{`{"code":429}`, 429},
		{`{"code":"503"}`, 503},
		{`{"code":200,"type":"overloaded_error"}`, 503},
		{`{"code":700,"type":"server_error"}`, 502},
		{`{"type":"api_error"}`, 502},
		{`{"type":"timeout_error"}`, 504},
		{`{"type":"rate_limit_error"}`, 429},
		{`{"type":"unknown"}`, 0},
		{`not json`, 0},
		{`{"code":302}`, 0},
	}
	for _, tc := range cases {
		if got := stream.StatusCode([]byte(tc.raw)); got != tc.want {
			t.Errorf("StatusCode(%s) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestReplyCarriesUsageAndFinishReason(t *testing.T) {
	t.Parallel()
	e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) { return okStream(req) })
	resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(reply *stream.Reply) error {
		reply.FinishReason = "stop"
		reply.Usage = &llm.TokenUsage{InputTokens: 7, OutputTokens: 3}
		reply.State = []byte(`{"sig":"x"}`)
		return reply.Emit(llm.StreamEvent{TextDelta: "done"})
	}))
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !resp.HasUsage || resp.Usage.InputTokens != 7 || resp.Usage.OutputTokens != 3 || resp.FinishReason != "stop" {
		t.Errorf("response = %+v", resp)
	}
	if resp.Message.State == nil || string(resp.Message.State.Data) != `{"sig":"x"}` {
		t.Errorf("state = %+v", resp.Message.State)
	}
	if _, err := json.Marshal(resp); err != nil {
		t.Errorf("response does not marshal: %v", err)
	}
}
