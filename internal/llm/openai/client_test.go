package openai_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

func TestStreamChatAssemblesTextReasoningToolCallsAndUsage(t *testing.T) {
	t.Parallel()

	var capturedBody map[string]any
	var capturedAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		flusher, _ := w.(http.Flusher)

		chunks := []string{
			`data: {"choices":[{"delta":{"role":"assistant","reasoning_content":"think-1 "}}]}`,
			`data: {"choices":[{"delta":{"reasoning_content":"think-2","content":"Xin "}}]}`,
			`data: {"choices":[{"delta":{"content":"chào","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"main.go\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":1200,"prompt_tokens_details":{"cached_tokens":900}}}`,
			`data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":85}}`, // some gateways send it in parts
			`data: [DONE]`,
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, c+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)

	client := openai.NewClient(openai.Options{
		BaseURL:     srv.URL,
		APIKey:      config.NewSecret("sk-unit-test"),
		CacheMode:   llm.CacheModeNone,
		HTTPClient:  httpclient.New(),
		IdleTimeout: 5 * time.Second,
	})

	var streamedText strings.Builder
	var written []string
	var streamedReasoning strings.Builder

	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{
		Model: "qwen3-coder-plus",
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "You are kode."},
			{
				Role:             llm.RoleAssistant,
				Content:          "prior",
				ReasoningContent: "prior-thought",
				ToolCalls:        []llm.ToolCall{{ID: "c0", Name: "glob", Arguments: `{"pattern":"*.go"}`}},
			},
			{Role: llm.RoleTool, ToolCallID: "c0", Content: "main.go"},
			{Role: llm.RoleUser, Content: "Read main.go"},
		},
		Tools: []llm.ToolSpec{
			{Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
	}, func(ev llm.StreamEvent) error {
		streamedText.WriteString(ev.TextDelta)
		streamedReasoning.WriteString(ev.ReasoningDelta)
		if ev.ToolName != "" {
			written = append(written, fmt.Sprint(ev.ToolName, " ", ev.ToolBytes))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	if capturedAuth != "Bearer sk-unit-test" {
		t.Errorf("Authorization = %q", capturedAuth)
	}
	streamOpts, _ := capturedBody["stream_options"].(map[string]any)
	if streamOpts["include_usage"] != true {
		t.Errorf("expected stream_options.include_usage=true, got %v", capturedBody["stream_options"])
	}

	// Reasoning is not replayed unless the provider sets send_reasoning: always.
	msgs, _ := capturedBody["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("len(messages) = %d, want 4", len(msgs))
	}
	priorAssistant, _ := msgs[1].(map[string]any)
	if _, has := priorAssistant["reasoning_content"]; has {
		t.Errorf("prior assistant reasoning_content = %v, want it dropped", priorAssistant["reasoning_content"])
	}

	if streamedText.String() != "Xin chào" || resp.Message.Content != "Xin chào" {
		t.Errorf("content = %q / %q, want 'Xin chào'", streamedText.String(), resp.Message.Content)
	}
	if streamedReasoning.String() != "think-1 think-2" || resp.Message.ReasoningContent != "think-1 think-2" {
		t.Errorf("reasoning = %q", resp.Message.ReasoningContent)
	}
	if !slices.Equal(written, []string{"read_file 8", "read_file 18"}) {
		t.Errorf("while the call was written: %q", written)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %+v", resp.Message.ToolCalls)
	}
	tc := resp.Message.ToolCalls[0]
	if tc.ID != "call_1" || tc.Name != "read_file" || tc.Arguments != `{"path":"main.go"}` {
		t.Errorf("ToolCall[0] = %+v", tc)
	}
	if !resp.HasUsage || resp.Usage.InputTokens != 1200 || resp.Usage.CachedInputTokens != 900 || resp.Usage.OutputTokens != 85 {
		t.Errorf("Usage = %+v (has=%v)", resp.Usage, resp.HasUsage)
	}
}

func TestStreamChatRetries429BeforeFirstEventOnly(t *testing.T) {
	t.Parallel()

	t.Run("retries 429 before any event is emitted", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) < 3 {
				http.Error(w, `{"error":"rate limit"}`, http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
		}))
		t.Cleanup(srv.Close)

		client := openai.NewClient(openai.Options{
			BaseURL:        srv.URL,
			HTTPClient:     httpclient.New(),
			RetryBaseDelay: time.Millisecond,
			RetryMaxDelay:  5 * time.Millisecond,
		})
		resp, err := client.StreamChat(context.Background(), llm.ChatRequest{
			Model:    "m",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat retry 429: %v", err)
		}
		if resp.Message.Content != "ok" || calls.Load() != 3 {
			t.Errorf("content=%q calls=%d, want ok / 3", resp.Message.Content, calls.Load())
		}
	})

	t.Run("does NOT retry when stream drops after first event was emitted", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if f, ok := w.(http.Flusher); ok {
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
				f.Flush()
			}
			// Return without sending data: [DONE] -> simulated connection drop mid-stream.
		}))
		t.Cleanup(srv.Close)

		client := openai.NewClient(openai.Options{
			BaseURL:        srv.URL,
			HTTPClient:     httpclient.New(),
			RetryBaseDelay: time.Millisecond,
			RetryMaxDelay:  5 * time.Millisecond,
		})

		var deltas int
		_, err := client.StreamChat(context.Background(), llm.ChatRequest{
			Model:    "m",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}, func(ev llm.StreamEvent) error {
			if ev.TextDelta != "" {
				deltas++
			}
			return nil
		})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF on cut stream, got %v", err)
		}
		if calls.Load() != 1 {
			t.Errorf("calls = %d, want 1 (must never retry after emitting text)", calls.Load())
		}
		if deltas != 1 {
			t.Errorf("deltas = %d, want 1", deltas)
		}
	})
}

func TestStreamChatProtocolAndSecurityGuards(t *testing.T) {
	t.Parallel()

	t.Run("stream ending before DONE returns error even with partial tool call", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"bash","arguments":"{\"cmd\":\"rm"}}]}}]`+"\n\n")
		}))
		t.Cleanup(srv.Close)

		client := openai.NewClient(openai.Options{BaseURL: srv.URL, HTTPClient: httpclient.New()})
		resp, err := client.StreamChat(context.Background(), llm.ChatRequest{
			Model:    "m",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}, nil)
		if err == nil {
			t.Fatalf("expected error when [DONE] missing, got resp=%+v", resp)
		}
		if len(resp.Message.ToolCalls) != 0 {
			t.Errorf("must not return partial tool calls on truncated stream: %+v", resp.Message.ToolCalls)
		}
	})

	t.Run("mid-stream error frame with HTTP 200 returns error", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"upstream context exceeded\",\"code\":400}}\n\ndata: [DONE]\n\n")
		}))
		t.Cleanup(srv.Close)

		client := openai.NewClient(openai.Options{BaseURL: srv.URL, HTTPClient: httpclient.New()})
		_, err := client.StreamChat(context.Background(), llm.ChatRequest{
			Model:    "m",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "upstream context exceeded") {
			t.Fatalf("expected mid-stream error message, got %v", err)
		}
	})

	t.Run("rejects non-event-stream Content-Type on HTTP 200", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<html>captive portal</html>")
		}))
		t.Cleanup(srv.Close)

		client := openai.NewClient(openai.Options{BaseURL: srv.URL, HTTPClient: httpclient.New()})
		_, err := client.StreamChat(context.Background(), llm.ChatRequest{
			Model:    "m",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}, nil)
		if !errors.Is(err, llm.ErrInvalidStreamContentType) {
			t.Fatalf("expected ErrInvalidStreamContentType, got %v", err)
		}
	})

	t.Run("rejects 307 redirect as StatusError without following", func(t *testing.T) {
		t.Parallel()
		redirectTargetHit := atomic.Bool{}
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			redirectTargetHit.Store(true)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(target.Close)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(srv.Close)

		client := openai.NewClient(openai.Options{
			BaseURL:    srv.URL,
			APIKey:     config.NewSecret("sk-do-not-leak"),
			HTTPClient: httpclient.New(),
		})
		_, err := client.StreamChat(context.Background(), llm.ChatRequest{
			Model:    "m",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}, nil)
		var statusErr *httpclient.StatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("expected 307 StatusError, got %v", err)
		}
		if redirectTargetHit.Load() {
			t.Errorf("redirect target must never be contacted")
		}
	})

	t.Run("cancels silent server exceeding idle_timeout", func(t *testing.T) {
		t.Parallel()
		unblock := make(chan struct{})
		defer close(unblock)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if f, ok := w.(http.Flusher); ok {
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
				f.Flush()
			}
			<-unblock
		}))
		t.Cleanup(srv.Close)

		client := openai.NewClient(openai.Options{
			BaseURL:     srv.URL,
			HTTPClient:  httpclient.New(),
			IdleTimeout: 50 * time.Millisecond,
		})
		_, err := client.StreamChat(context.Background(), llm.ChatRequest{
			Model:    "m",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}, nil)
		if !errors.Is(err, llm.ErrStreamIdleTimeout) {
			t.Fatalf("expected ErrStreamIdleTimeout, got %v", err)
		}
	})

	t.Run("honors caller context cancellation mid-stream", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		unblock := make(chan struct{})
		defer close(unblock)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if f, ok := w.(http.Flusher); ok {
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
				f.Flush()
			}
			<-unblock
		}))
		t.Cleanup(srv.Close)

		client := openai.NewClient(openai.Options{BaseURL: srv.URL, HTTPClient: httpclient.New()})
		_, err := client.StreamChat(ctx, llm.ChatRequest{
			Model:    "m",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}, func(ev llm.StreamEvent) error {
			if ev.TextDelta == "first" {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestEphemeralBlocksCacheModeCapsAtFourBreakpoints(t *testing.T) {
	t.Parallel()

	var rawBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	client := openai.NewClient(openai.Options{
		BaseURL:    srv.URL,
		CacheMode:  llm.CacheModeEphemeralBlocks,
		HTTPClient: httpclient.New(),
	})

	_, err := client.StreamChat(context.Background(), llm.ChatRequest{
		Model: "claude-sonnet",
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "sys-1"},
			{Role: llm.RoleSystem, Content: "sys-2"},
			{Role: llm.RoleUser, Content: "u1"},
			{Role: llm.RoleAssistant, Content: "a1"},
			{Role: llm.RoleUser, Content: "u2"},
		},
		Tools: []llm.ToolSpec{
			{Name: "t1", Description: "d1", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat ephemeral_blocks: %v", err)
	}

	count := strings.Count(string(rawBody), `"cache_control"`)
	if count == 0 || count > 4 {
		t.Errorf("cache_control count = %d, want between 1 and 4; body=%s", count, rawBody)
	}
}

// A step of many parallel calls adds more blocks than a provider looks back, so
// the place where the last request ended is marked next to the newest message.
func TestEphemeralBlocksMarkWhereTheLastRequestEnded(t *testing.T) {
	t.Parallel()
	srv, bodies := sseServer(t, `{"choices":[{"delta":{"content":"ok"}}]}`)
	calls := llm.Message{Role: llm.RoleAssistant, Content: "reading"}
	history := []llm.Message{{Role: llm.RoleSystem, Content: "sys"}, {Role: llm.RoleUser, Content: "question"}}
	var results []llm.Message
	for i := range 25 {
		id := fmt.Sprint("c", i)
		calls.ToolCalls = append(calls.ToolCalls, llm.ToolCall{ID: id, Name: "t1", Arguments: "{}"})
		results = append(results, llm.Message{Role: llm.RoleTool, ToolCallID: id, Content: fmt.Sprint("result ", i)})
	}
	history = append(append(history, calls), results...)
	_, err := openai.NewClient(openai.Options{BaseURL: srv.URL, CacheMode: llm.CacheModeEphemeralBlocks}).StreamChat(context.Background(),
		llm.ChatRequest{Model: "m", Messages: history, Tools: []llm.ToolSpec{{Name: "t1", Parameters: json.RawMessage(`{"type":"object"}`)}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := (*bodies)[0]
	for _, want := range []string{"sys", "question", "result 24"} {
		if !strings.Contains(body, `"text":"`+want+`","cache_control":{"type":"ephemeral"}`) {
			t.Errorf("%q is not marked: %s", want, body)
		}
	}
	if n := strings.Count(body, `"cache_control"`); n != 4 {
		t.Errorf("%d marks, want 4", n)
	}
}

// sseServer answers every chat request with frames and records each request body.
func sseServer(t *testing.T, frames ...string) (*httptest.Server, *[]string) {
	t.Helper()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = io.WriteString(w, "data: "+f+"\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, &bodies
}

func TestStreamChatKeepsToolNameRepeatedInEveryChunk(t *testing.T) {
	t.Parallel()

	// Some OpenAI-compatible proxies repeat the full name in each delta; OpenAI
	// itself never splits a name, so the first one wins.
	srv, _ := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":"th\":1}"}}]}}]}`,
	)
	resp, err := openai.NewClient(openai.Options{BaseURL: srv.URL}).StreamChat(context.Background(),
		llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if got := resp.Message.ToolCalls; len(got) != 1 || got[0].Name != "read_file" || got[0].Arguments != `{"path":1}` {
		t.Errorf("ToolCalls = %+v, want one read_file call with the joined arguments", got)
	}
}

func TestStreamChatReasoningReplayIsFixedPerProvider(t *testing.T) {
	t.Parallel()

	// A message must serialize to the same bytes on every later request, or
	// the provider's prompt cache misses from that message on.
	loopTurn := []llm.Message{
		{Role: llm.RoleUser, Content: "first"},
		{Role: llm.RoleAssistant, ReasoningContent: "loop-thought", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: "{}"}}},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: "file body"},
	}
	nextTurn := append(slices.Clone(loopTurn),
		llm.Message{Role: llm.RoleAssistant, Content: "answer"},
		llm.Message{Role: llm.RoleUser, Content: "second"},
	)
	for _, tc := range []struct {
		choice, model string
		send          bool
	}{
		{"never", "deepseek-v4.1-flash", false}, {"always", "m", true}, {"auto", "m", false}, {"", "m", false},
		{"auto", "deepseek-v4.1-flash", true}, {"auto", "Z-AI/GLM-5.3", true}, {"auto", "moonshotai/kimi-k3", true},
	} {
		send := tc.send
		srv, bodies := sseServer(t, `{"choices":[{"delta":{"content":"ok"}}]}`)
		client := openai.NewClient(openai.Options{BaseURL: srv.URL, SendReasoning: tc.choice})
		for _, msgs := range [][]llm.Message{loopTurn, nextTurn} {
			if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: tc.model, Messages: msgs}, nil); err != nil {
				t.Fatalf("StreamChat: %v", err)
			}
		}
		first, second := wireMessages(t, (*bodies)[0]), wireMessages(t, (*bodies)[1])
		if string(first[1]) != string(second[1]) {
			t.Errorf("%+v: assistant message bytes changed between turns:\n%s\n%s", tc, first[1], second[1])
		}
		if got := strings.Contains(string(first[1]), "loop-thought"); got != send {
			t.Errorf("%+v: reasoning sent = %v in %s", tc, got, first[1])
		}
	}
}

// wireMessages returns the raw JSON of each message in a chat request body.
func wireMessages(t *testing.T, body string) []json.RawMessage {
	t.Helper()
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return req.Messages
}

func TestStreamChatCapsTotalResponseSize(t *testing.T) {
	t.Parallel()

	// Each frame is under the 4 MiB frame cap, but a server that never stops
	// must not grow the assembled answer without bound.
	frame := `{"choices":[{"delta":{"content":"` + strings.Repeat("x", 3<<20) + `"}}]}`
	frames := make([]string, 12)
	for i := range frames {
		frames[i] = frame
	}
	srv, _ := sseServer(t, frames...)
	_, err := openai.NewClient(openai.Options{BaseURL: srv.URL}).StreamChat(context.Background(),
		llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("StreamChat error = %v, want a size limit error", err)
	}
}

func TestEmbedRejectsMissingOrDuplicateIndexes(t *testing.T) {
	t.Parallel()

	for name, payload := range map[string]string{
		"duplicate index":    `{"data":[{"index":0,"embedding":[1]},{"index":0,"embedding":[2]}]}`,
		"index out of range": `{"data":[{"index":0,"embedding":[1]},{"index":5,"embedding":[2]}]}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, payload)
		}))
		_, err := openai.NewClient(openai.Options{BaseURL: srv.URL}).Embed(context.Background(), "e", []string{"a", "b"})
		srv.Close()
		if err == nil {
			t.Errorf("%s: Embed succeeded, want an error instead of misaligned vectors", name)
		}
	}
}

// countingTransport fails every request and counts how many were attempted.
type countingTransport struct{ calls atomic.Int32 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return nil, errors.New("network must not be used")
}

func TestMissingAPIKeyFailsBeforeAnyRequestToARemoteProvider(t *testing.T) {
	t.Parallel()

	// Without a key the provider answers 401 anyway; sending the prompt (and the
	// code in it) first only leaks it and wastes a round trip.
	rt := &countingTransport{}
	client := openai.NewClient(openai.Options{
		BaseURL:    "https://api.example.com/v1",
		APIKeyEnv:  "KODE_API_KEY",
		HTTPClient: httpclient.New(httpclient.WithTransport(rt)),
	})
	req := llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "secret code"}}}
	if _, err := client.StreamChat(context.Background(), req, nil); err == nil || !strings.Contains(err.Error(), "KODE_API_KEY") {
		t.Errorf("StreamChat error = %v, want one naming the unset KODE_API_KEY", err)
	}
	if _, err := client.Embed(context.Background(), "e", []string{"x"}); err == nil || !strings.Contains(err.Error(), "KODE_API_KEY") {
		t.Errorf("Embed error = %v, want one naming the unset KODE_API_KEY", err)
	}
	if n := rt.calls.Load(); n != 0 {
		t.Errorf("%d requests sent without an API key", n)
	}
}

func TestMissingAPIKeyIsFineForALocalProvider(t *testing.T) {
	t.Parallel()

	// Local servers such as Ollama need no key.
	srv, _ := sseServer(t, `{"choices":[{"delta":{"content":"ok"}}]}`)
	client := openai.NewClient(openai.Options{BaseURL: srv.URL, APIKeyEnv: "KODE_API_KEY"})
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
	if err != nil || resp.Message.Content != "ok" {
		t.Fatalf("StreamChat to %s = %q, %v; want ok", srv.URL, resp.Message.Content, err)
	}
}

func TestStreamChatKeepsToolCallWithTruncatedArguments(t *testing.T) {
	t.Parallel()

	// A reply cut at max_tokens leaves the arguments unfinished; the call is kept
	// so the loop can answer it with an error instead of failing the turn.
	srv, _ := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"write_file","arguments":"{\"path\":\"a.go\",\"content\":\"pack"}}]},"finish_reason":"length"}]}`,
	)
	resp, err := openai.NewClient(openai.Options{BaseURL: srv.URL}).StreamChat(context.Background(),
		llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if got := resp.Message.ToolCalls; len(got) != 1 || got[0].Arguments != `{"path":"a.go","content":"pack` {
		t.Errorf("ToolCalls = %+v, want the call with its raw arguments", got)
	}
	if resp.FinishReason != "length" {
		t.Errorf("FinishReason = %q, want length", resp.FinishReason)
	}
}

func TestStreamChatReplaysInvalidToolArgumentsAsEmptyObject(t *testing.T) {
	t.Parallel()

	srv, bodies := sseServer(t, `{"choices":[{"delta":{"content":"ok"}}]}`)
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "write"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "write_file", Arguments: `{"path":"a.go","content":"pack`},
			{ID: "c2", Name: "read_file", Arguments: `[1]`},
		}},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: "invalid"},
		{Role: llm.RoleTool, ToolCallID: "c2", Content: "invalid"},
	}
	if _, err := openai.NewClient(openai.Options{BaseURL: srv.URL}).StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: msgs}, nil); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	var asst struct {
		ToolCalls []struct {
			Function struct {
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(wireMessages(t, (*bodies)[0])[1], &asst); err != nil {
		t.Fatal(err)
	}
	for i, tc := range asst.ToolCalls {
		if tc.Function.Arguments != "{}" {
			t.Errorf("tool_calls[%d].arguments = %q, want {}", i, tc.Function.Arguments)
		}
	}
}

func TestStreamChatToolCallIDsAreUniqueAcrossResponses(t *testing.T) {
	t.Parallel()

	srv, _ := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":"{}"}},{"index":1,"id":"dup","function":{"name":"glob","arguments":"{}"}},{"index":2,"id":"dup","function":{"name":"grep","arguments":"{}"}}]}}]}`,
	)
	client := openai.NewClient(openai.Options{BaseURL: srv.URL})
	seen := map[string]bool{}
	for range 2 {
		resp, err := client.StreamChat(context.Background(),
			llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
		if err != nil {
			t.Fatalf("StreamChat: %v", err)
		}
		for _, tc := range resp.Message.ToolCalls {
			if tc.ID == "" || (seen[tc.ID] && tc.ID != "dup") {
				t.Errorf("tool call id %q is empty or repeats across responses", tc.ID)
			}
			seen[tc.ID] = true
		}
		if ids := resp.Message.ToolCalls; ids[1].ID == ids[2].ID {
			t.Errorf("duplicate ids within one response were kept: %+v", ids)
		}
	}
}

func TestEphemeralRollingBreakpointsFollowTheToolResults(t *testing.T) {
	t.Parallel()

	srv, bodies := sseServer(t, `{"choices":[{"delta":{"content":"ok"}}]}`)
	client := openai.NewClient(openai.Options{BaseURL: srv.URL, CacheMode: llm.CacheModeEphemeralBlocks})
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "u1"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: "{}"}}},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: "file body"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c2", Name: "read_file", Arguments: "{}"}}},
		{Role: llm.RoleTool, ToolCallID: "c2", Content: "other body"},
	}
	if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: msgs}, nil); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for i, m := range wireMessages(t, (*bodies)[0]) {
		// The system prompt, the end of the last request and the newest result.
		if got, want := strings.Contains(string(m), `"cache_control"`), i == 0 || i == 3 || i == 5; got != want {
			t.Errorf("message %d has a breakpoint: %v, want %v: %s", i, got, want, m)
		}
	}
}

func TestEmbedWithUsageParsesUsage(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":7,"total_tokens":7}}`)
	}))
	defer srv.Close()

	vecs, usage, err := openai.NewClient(openai.Options{BaseURL: srv.URL}).EmbedWithUsage(context.Background(), "e", []string{"a"})
	if err != nil || len(vecs) != 1 {
		t.Fatalf("EmbedWithUsage = (%d vectors, %v)", len(vecs), err)
	}
	if usage.InputTokens != 7 {
		t.Errorf("InputTokens = %d, want 7", usage.InputTokens)
	}
}

func TestStreamChatSendsReasoningEffortOnlyWhenChosen(t *testing.T) {
	t.Parallel()

	srv, bodies := sseServer(t, `{"choices":[{"delta":{"content":"ok"}}]}`)
	client := openai.NewClient(openai.Options{BaseURL: srv.URL})
	msgs := []llm.Message{{Role: llm.RoleUser, Content: "hi"}}
	for _, effort := range []string{"high", ""} {
		if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: msgs, ReasoningEffort: effort}, nil); err != nil {
			t.Fatalf("StreamChat: %v", err)
		}
	}
	if !strings.Contains((*bodies)[0], `"reasoning_effort":"high"`) {
		t.Errorf("chosen level missing from the request: %s", (*bodies)[0])
	}
	if strings.Contains((*bodies)[1], "reasoning_effort") {
		t.Errorf("no level chosen, yet the field was sent: %s", (*bodies)[1])
	}
}

func TestStreamChatSendsImagesAsImageURLPartsAfterTheText(t *testing.T) {
	t.Parallel()

	png := []byte("\x89PNG\r\n\x1a\n")
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "plain"},
		{Role: llm.RoleUser, Content: "[Image #1] what is this?", Images: []llm.Image{
			{MediaType: "image/png", Data: png},
			{MediaType: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff}},
		}},
	}
	const withImages = `{"role":"user","content":[{"type":"text","text":"[Image #1] what is this?"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}},` +
		`{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,/9j/"}}]}`

	srv, bodies := sseServer(t, `{"choices":[{"delta":{"content":"ok"}}]}`)
	if _, err := openai.NewClient(openai.Options{BaseURL: srv.URL}).StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: msgs}, nil); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	wire := wireMessages(t, (*bodies)[0])
	if got := string(wire[0]); got != `{"role":"user","content":"plain"}` {
		t.Errorf("message without images = %s, want the plain string form", got)
	}
	if got := string(wire[1]); got != withImages {
		t.Errorf("message with images =\n%s\nwant\n%s", got, withImages)
	}

	// With cache hints the rolling breakpoint sits on the last part, so the
	// cached prefix covers the images too.
	srv2, bodies2 := sseServer(t, `{"choices":[{"delta":{"content":"ok"}}]}`)
	cached := openai.NewClient(openai.Options{BaseURL: srv2.URL, CacheMode: llm.CacheModeEphemeralBlocks})
	if _, err := cached.StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: msgs}, nil); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	last := string(wireMessages(t, (*bodies2)[0])[1])
	if !strings.HasSuffix(last, `"image_url":{"url":"data:image/jpeg;base64,/9j/"},"cache_control":{"type":"ephemeral"}}]}`) ||
		strings.Count(last, "cache_control") != 1 {
		t.Errorf("cached message with images = %s, want one breakpoint on the last image part", last)
	}
}

func TestNonSuccessStatusBecomesAPIErrorAndLogsTheFullBody(t *testing.T) {
	t.Parallel()
	body := `{"error":{"message":"Muse Spark 1.2 Contributor is retired and is no longer available. Use meta/muse-spark-1.2 instead.","type":"invalid_request_error","param":"model","code":"model_not_found"},"padding":"` + strings.Repeat("x", 600) + `"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	core, logs := observer.New(zap.WarnLevel)
	ctx := logging.WithLogger(context.Background(), zap.New(core))
	client := openai.NewClient(openai.Options{BaseURL: srv.URL, APIKey: config.NewSecret("sk-x"), HTTPClient: httpclient.New()})
	_, err := client.StreamChat(ctx, llm.ChatRequest{
		Model:    "muse-spark-1.2-contributor",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
	}, nil)
	apiErr, ok := errors.AsType[*llm.APIError](err)
	if !ok {
		t.Fatalf("want *llm.APIError, got %T %v", err, err)
	}
	if want := "API 410: Muse Spark 1.2 Contributor is retired and is no longer available. Use meta/muse-spark-1.2 instead."; err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if !apiErr.ModelUnavailable || apiErr.Model != "muse-spark-1.2-contributor" {
		t.Fatalf("want the model flagged unavailable, got %+v", apiErr)
	}
	entries := logs.All()
	if len(entries) != 1 || entries[0].ContextMap()["body"] != body {
		t.Fatalf("the log must keep the whole body, got %+v", entries)
	}
}

func TestStatusInTheStreamIsThatOfTheAnswer(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]int{"": 10, `data: {"choices":[{"delta":{"content":"Hel"}}]}` + "\n\n": 3} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, text+`data: {"error":{"message":"overloaded","code":503}}`+"\n\n")
		}))
		client := openai.NewClient(openai.Options{BaseURL: srv.URL, HTTPClient: httpclient.New(), RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond})
		_, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m"}, nil)
		srv.Close()
		api, isAPI := errors.AsType[*llm.APIError](err)
		if !isAPI || api.StatusCode != 503 || api.Message != "overloaded" || calls != want {
			t.Errorf("after %q: %d requests, %v", text, calls, err)
		}
	}
}
