package anthropic_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/anthropic"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

const (
	testKey = "sk-ant-unit-test-key"
	opus    = "claude-opus-5-6"
)

// clientFor returns a client of handler, with path behind the server's URL.
func clientFor(t *testing.T, path string, handler http.HandlerFunc) *anthropic.Client {
	t.Helper()
	return clientWith(t, llm.CacheModeEphemeralBlocks, path, handler)
}

func clientWith(t *testing.T, mode llm.CacheMode, path string, handler http.HandlerFunc) *anthropic.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return anthropic.NewClient(stream.Endpoint{
		Protocol: config.ProtocolAnthropic, BaseURL: srv.URL + path, APIKey: config.NewSecret(testKey),
		IdleTimeout: 5 * time.Second, RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond,
	}, mode)
}

// answering returns a client whose requests get answers in turn, the last one
// again and again, and the bodies that it sent.
func answering(t *testing.T, answers ...string) (*anthropic.Client, *[]string) {
	t.Helper()
	var sent []string
	return clientFor(t, "", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		answer := answers[min(len(sent), len(answers)-1)]
		sent = append(sent, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, answer)
	}), &sent
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name + ".sse")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// sse is a stream of events, which kode knows by the type in their data.
func sse(events ...string) string {
	return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
}

func started(usage string) string {
	return `{"type":"message_start","message":{"id":"msg_1","role":"assistant","content":[],"usage":` + usage + `}}`
}

func ended(reason, usage string) string {
	return `{"type":"message_delta","delta":{"stop_reason":"` + reason + `"},"usage":` + usage + "}\n\n" + `data: {"type":"message_stop"}`
}

const (
	textStart = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
	helloText = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`
	toolStart = `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"list_dir","input":{}}}`
)

func ask(t *testing.T, c *anthropic.Client, req llm.ChatRequest) llm.ChatResponse {
	t.Helper()
	resp, err := c.StreamChat(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func hi(model string) llm.ChatRequest {
	return llm.ChatRequest{Model: model, Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}
}

// The streams are those of
// https://platform.claude.com/docs/en/build-with-claude/streaming, where the
// one with the web search leaves some of its events out.
func TestAnswersOfTheDocumentation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		text, reasoning string
		calls           []llm.ToolCall
		finish          string
		usage           llm.TokenUsage
	}{
		{name: "text", text: "Hello!", finish: "stop", usage: llm.TokenUsage{InputTokens: 25, OutputTokens: 15}},
		{
			name: "tool_use", text: "Okay, let's check the weather for San Francisco, CA:", finish: "tool_calls",
			calls: []llm.ToolCall{{ID: "toolu_01T1x1fJ34qAmk2tNTrN7Up6", Name: "get_weather", Arguments: `{"location": "San Francisco, CA"}`}},
			usage: llm.TokenUsage{InputTokens: 472, OutputTokens: 89},
		},
		{
			name: "thinking", text: "# No-downtime move of a 2 TB orders table\n\nI'm assuming Postgres or MySQL...", finish: "stop",
			reasoning: "I need to plan a zero-downtime move of the 2TB orders table, but the database and target aren't specified. I'll state my assumptions and lay out a plan with branches for the likely cases.",
		},
		{
			name: "web_search", finish: "stop", usage: llm.TokenUsage{InputTokens: 10682, OutputTokens: 510},
			text: "I'll check the current weather in New York City for youHere's the current weather information for New York City:\n\n# Weather in New York City\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _ := answering(t, fixture(t, tc.name))
			var shown, thought strings.Builder
			resp, err := client.StreamChat(context.Background(), hi(opus), func(ev llm.StreamEvent) error {
				shown.WriteString(ev.TextDelta)
				thought.WriteString(ev.ReasoningDelta)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			m := resp.Message
			if want := strings.Replace(tc.text, "youHere", "you.Here", 1); m.Content != want || shown.String() != want {
				t.Errorf("text %q, shown %q, want %q", m.Content, shown.String(), want)
			}
			if m.ReasoningContent != tc.reasoning || thought.String() != tc.reasoning {
				t.Errorf("reasoning %q, shown %q", m.ReasoningContent, thought.String())
			}
			if len(m.ToolCalls) != len(tc.calls) || len(tc.calls) > 0 && m.ToolCalls[0] != tc.calls[0] {
				t.Errorf("calls %+v, want %+v", m.ToolCalls, tc.calls)
			}
			if resp.FinishReason != tc.finish || resp.Usage != tc.usage || resp.HasUsage != (tc.usage != llm.TokenUsage{}) {
				t.Errorf("finish %q, usage %+v (%v)", resp.FinishReason, resp.Usage, resp.HasUsage)
			}
		})
	}
}

func TestUsageAddsUpWhatTheCacheHolds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ start, end string }{
		"at the start": {`{"input_tokens":50,"cache_creation_input_tokens":2000,"cache_read_input_tokens":100000,"output_tokens":1}`, `{"output_tokens":300}`},
		"at the end":   {`{"input_tokens":0,"output_tokens":0}`, `{"input_tokens":50,"cache_creation_input_tokens":2000,"cache_read_input_tokens":100000,"output_tokens":300}`},
		"twice":        {`{"input_tokens":50,"cache_creation_input_tokens":2000,"cache_read_input_tokens":100000,"output_tokens":1}`, `{"input_tokens":0,"cache_creation_input_tokens":null,"output_tokens":300}`},
	} {
		client, _ := answering(t, sse(started(tc.start), textStart, helloText, ended("end_turn", tc.end)))
		resp := ask(t, client, hi(opus))
		if want := (llm.TokenUsage{InputTokens: 102_050, CachedInputTokens: 100_000, CacheWriteTokens: 2000, OutputTokens: 300}); resp.Usage != want {
			t.Errorf("%s: %+v, want %+v", name, resp.Usage, want)
		}
		router, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{Main: config.ModelSpec{Model: opus}})
		if err != nil {
			t.Fatal(err)
		}
		// The prices of Claude Opus 5.6 and of its cache for 5 minutes.
		router.RecordUsage(config.ModelSpec{Pricing: config.ModelPricing{InputPer1M: 4, CachedPer1M: 0.2, CacheWritePer1M: 5, OutputPer1M: 20}}, resp.Usage)
		if got, want := router.Summary().TotalCostUSD, 0.0002+0.02+0.01+0.006; got < want-1e-9 || got > want+1e-9 {
			t.Errorf("%s: cost $%v, want $%v", name, got, want)
		}
	}
}

func TestStopReasons(t *testing.T) {
	t.Parallel()
	call := []string{
		textStart, helloText, toolStart,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
	}
	for reason, want := range map[string]struct {
		finish string
		calls  int
	}{
		"end_turn":                      {"stop", 1},
		"stop_sequence":                 {"stop", 1},
		"tool_use":                      {"tool_calls", 1},
		"max_tokens":                    {"length", 1},
		"model_context_window_exceeded": {"length", 1},
		"server_timeout":                {"length", 1},
		"refusal":                       {"content_filter", 0},
		"pause_turn":                    {"length", 0},
		"a_reason_of_tomorrow":          {"length", 0},
	} {
		client, _ := answering(t, sse(append(append([]string{started(`{}`)}, call...), ended(reason, `{}`))...))
		resp := ask(t, client, hi(opus))
		if resp.FinishReason != want.finish || len(resp.Message.ToolCalls) != want.calls || resp.Message.Content != "Hello" {
			t.Errorf("%s: finish %q, calls %+v, text %q", reason, resp.FinishReason, resp.Message.ToolCalls, resp.Message.Content)
		}
	}
}

func TestSchemaEnforcementFailedRetriesAndCountsUsage(t *testing.T) {
	t.Parallel()
	failed := sse(started(`{"input_tokens":10}`), textStart, helloText, ended("schema_enforcement_failed", `{"output_tokens":3}`))
	succeeded := sse(started(`{"input_tokens":10}`), textStart, helloText, ended("end_turn", `{"output_tokens":4}`))

	t.Run("recovers on retry", func(t *testing.T) {
		t.Parallel()
		tries := 0
		client := clientFor(t, "", func(w http.ResponseWriter, _ *http.Request) {
			tries++
			w.Header().Set("Content-Type", "text/event-stream")
			if tries == 1 {
				_, _ = io.WriteString(w, failed)
				return
			}
			_, _ = io.WriteString(w, succeeded)
		})
		router, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{Main: config.ModelSpec{Model: opus}})
		if err != nil {
			t.Fatal(err)
		}
		main, spec, err := router.Main()
		if err != nil {
			t.Fatal(err)
		}
		resp, err := main.StreamChat(context.Background(), hi(spec.Model), nil)
		if err != nil || tries != 2 || resp.FinishReason != "stop" || resp.Message.Content != "Hello" {
			t.Fatalf("tries=%d resp=%+v err=%v", tries, resp, err)
		}
		router.RecordUsage(spec, resp.Usage)
		if got := router.Summary(); got.InputTokens != 20 || got.OutputTokens != 7 {
			t.Errorf("summary = %+v, want 20 in / 7 out", got)
		}
	})

	t.Run("stops after retries and counts failed usage", func(t *testing.T) {
		t.Parallel()
		tries := 0
		client := clientFor(t, "", func(w http.ResponseWriter, _ *http.Request) {
			tries++
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, failed)
		})
		router, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{Main: config.ModelSpec{Model: opus}})
		if err != nil {
			t.Fatal(err)
		}
		main, spec, err := router.Main()
		if err != nil {
			t.Fatal(err)
		}
		_, err = main.StreamChat(context.Background(), hi(spec.Model), nil)
		if err == nil || !strings.Contains(err.Error(), "schema_enforcement_failed") || tries != 3 {
			t.Fatalf("tries=%d err=%v, want 3 tries with schema_enforcement_failed", tries, err)
		}
		if got := router.Summary(); got.InputTokens != 30 || got.OutputTokens != 9 {
			t.Errorf("summary = %+v, want 30 in / 9 out", got)
		}
	})
}

func TestToolInput(t *testing.T) {
	t.Parallel()
	part := func(s string) string {
		raw, _ := json.Marshal(s)
		return `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":` + string(raw) + `}}`
	}
	whole := strings.Replace(toolStart, `"input":{}`, `"input":{"path":"a"}`, 1)
	for _, tc := range []struct {
		name, reason, want string
		events             []string
	}{
		{"none", "tool_use", "{}", []string{toolStart}},
		{"an empty part", "tool_use", "{}", []string{toolStart, part("")}},
		{"in parts", "tool_use", `{"path":"é"}`, []string{toolStart, part(""), part(`{"pa`), part(`th":"é`), part(`"}`)}},
		{"at the start", "tool_use", `{"path":"a"}`, []string{whole}},
		{"cut short", "max_tokens", `{"path":"a`, []string{toolStart, part(`{"path":"a`)}},
		// It must not run as a call without arguments.
		{"cut before the first part", "max_tokens", "{", []string{toolStart}},
	} {
		client, _ := answering(t, sse(append(append([]string{started(`{}`)}, tc.events...), ended(tc.reason, `{}`))...))
		calls := ask(t, client, hi(opus)).Message.ToolCalls
		if len(calls) != 1 || calls[0] != (llm.ToolCall{ID: "toolu_1", Name: "list_dir", Arguments: tc.want}) {
			t.Errorf("%s: %+v, want %s", tc.name, calls, tc.want)
		}
	}

	// A long one takes minutes, and what has come is told meanwhile.
	client, _ := answering(t, sse(started(`{}`), toolStart, part(`{"pa`), part(`th":"a"}`), ended("tool_use", `{}`)))
	var written []int
	_, err := client.StreamChat(t.Context(), hi(opus), func(ev llm.StreamEvent) error {
		if ev.ToolName == "list_dir" {
			written = append(written, ev.ToolBytes)
		}
		return nil
	})
	if err != nil || !slices.Equal(written, []int{4, 12, 12}) {
		t.Errorf("told at %v bytes, %v", written, err)
	}
}

// The end of the stream is that of
// https://platform.claude.com/docs/en/test-and-evaluate/strengthen-guardrails/handle-streaming-refusals,
// which says to discard the text and to leave the refused answer out of the
// history, where it would get further requests refused.
func TestRefusalSaysWhyAndStaysOutOfTheHistory(t *testing.T) {
	t.Parallel()
	client, sent := answering(t, sse(started(`{"input_tokens":412}`), textStart, helloText)+fixture(t, "refusal"), fixture(t, "text"))
	req := hi(opus)
	resp := ask(t, client, req)
	if want := "Hello\n\nThis request was declined because it could enable cyber harm."; resp.FinishReason != "content_filter" || resp.Message.Content != want {
		t.Fatalf("finish %q, text %q", resp.FinishReason, resp.Message.Content)
	}
	if resp.Usage.InputTokens != 412 || resp.Usage.OutputTokens != 18 {
		t.Errorf("usage %+v", resp.Usage)
	}
	req.Messages = append(req.Messages, resp.Message, llm.Message{Role: llm.RoleUser, Content: "something else"})
	ask(t, client, req)
	if last := (*sent)[1]; strings.Contains(last, "Hello") || strings.Contains(last, "declined") || !strings.Contains(last, "something else") {
		t.Errorf("sent %s", last)
	}
}

func TestErrors(t *testing.T) {
	t.Parallel()
	const refused = `{"type":"error","error":{"type":"%","message":"no luck with ` + testKey + `"},"request_id":"req_011CSHoEeqs5C35K2UUqR7Fy"}`
	failure := func(kind string) string { return strings.Replace(refused, "%", kind, 1) }
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		requests int
		want     string
	}{
		{"invalid request", 400, failure("invalid_request_error"), 1, "API 400: no luck with [REDACTED]"},
		{"wrong key", 401, failure("authentication_error"), 1, "API 401: no luck with [REDACTED]"},
		{"no such model", 404, failure("not_found_error"), 1, "API 404: no luck with [REDACTED]"},
		{"rate limit", 429, failure("rate_limit_error"), 10, "API 429: no luck with [REDACTED]"},
		{"overloaded", 529, failure("overloaded_error"), 10, "API 529: no luck with [REDACTED]"},
		{"overloaded in the stream", 200, fixture(t, "error"), 10, "API 529: Overloaded"},
		{"overloaded after the start", 200, sse(started(`{}`), textStart) + fixture(t, "error"), 3, "API 529: Overloaded"},
		{"overloaded after some text", 200, sse(started(`{}`), textStart, helloText) + fixture(t, "error"), 3, "API 529: Overloaded"},
		{"refused in the stream", 200, sse(failure("invalid_request_error")), 1, "API 400: no luck with [REDACTED]"},
		{"an unknown error in the stream", 200, sse(failure("new_error")), 1, "upstream stream error: no luck with [REDACTED]"},
		{"an error without a type", 200, sse(`{"error":{"message":"gateway"}}`), 1, "upstream stream error: gateway"},
		{"an error that says nothing", 200, sse(`{"type":"error"}`), 1, "upstream stream error"},
		{"no end", 200, sse(started(`{}`), textStart), 3, "unexpected EOF"},
		{"no end after some text", 200, sse(started(`{}`), textStart, helloText), 3, "unexpected EOF"},
		{"a part of no block", 200, sse(started(`{}`), helloText, ended("end_turn", `{}`)), 1, "no block 0"},
		{"not JSON", 200, sse(`{"type":`), 1, "decode sse json event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requests := 0
			client := clientFor(t, "", func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			core, logs := observer.New(zap.DebugLevel)
			ctx := logging.WithLogger(context.Background(), zap.New(core))
			_, err := client.StreamChat(ctx, hi(opus), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), testKey) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if requests != tc.requests {
				t.Errorf("%d requests, want %d", requests, tc.requests)
			}
			for _, entry := range logs.All() {
				if text, _ := json.Marshal(entry.ContextMap()); bytes.Contains(text, []byte(testKey)) {
					t.Errorf("the key is in the log: %s", text)
				}
			}
			if api, ok := errors.AsType[*llm.APIError](err); tc.status == 404 && (!ok || !api.ModelUnavailable) {
				t.Errorf("%v does not say that the model is not there", err)
			}
		})
	}
}

func TestRetryAfterAnOverload(t *testing.T) {
	t.Parallel()
	var notices []time.Duration
	requests := 0
	client := clientFor(t, "", func(w http.ResponseWriter, _ *http.Request) {
		if requests++; requests == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(529)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fixture(t, "text"))
	})
	ctx := llm.WithRetryNotice(context.Background(), func(next llm.Retry) { notices = append(notices, next.Delay) })
	resp, err := client.StreamChat(ctx, hi(opus), nil)
	if err != nil || resp.Message.Content != "Hello!" || len(notices) != 1 || notices[0] < time.Second {
		t.Fatalf("%q after waits of %v: %v", resp.Message.Content, notices, err)
	}
}

func TestStreamsThatAreHardToRead(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("ü", 1<<20)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"unknown events, deltas and blocks", sse(
			started(`{}`),
			`{"type":"tomorrow","index":"x","delta":[1],"content_block":7}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tomorrow","text":[1],"content":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"tomorrow_delta","text":{}}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"cited_text":"x"}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"a"}}`,
			ended("end_turn", `{"output_tokens":1,"tomorrow":{"x":[]}}`),
		), "a"},
		{"an error that is null", sse(started(`{}`), textStart, strings.Replace(helloText, `{`, `{"error":null,`, 1), ended("end_turn", `{}`)), "Hello"},
		{"text at the start of the block", sse(started(`{}`), strings.Replace(textStart, `"text":""`, `"text":"a"`, 1), helloText, ended("end_turn", `{}`)), "aHello"},
		{"every block has the index 0", sse(started(`{}`), textStart, helloText, textStart, helloText, ended("end_turn", `{}`)), "HelloHello"},
		{"blocks out of order", sse(
			started(`{}`),
			`{"type":"content_block_start","index":5,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":5,"delta":{"type":"text_delta","text":"a"}}`,
			textStart, helloText, ended("end_turn", `{}`),
		), "aHello"},
		{"two events of the end", sse(started(`{}`), textStart, helloText, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_delta","delta":{},"usage":{"output_tokens":3}}`, `{"type":"message_stop"}`), "Hello"},
		{"no message_stop", strings.TrimSuffix(sse(started(`{}`), textStart, helloText, ended("end_turn", `{"output_tokens":3}`)), sse(`{"type":"message_stop"}`)), "Hello"},
		{"a long event", sse(started(`{}`), textStart, strings.Replace(helloText, "Hello", long, 1), ended("end_turn", `{}`)), long},
		{"no space after the colon, CRLF, comments", strings.ReplaceAll(strings.ReplaceAll(": hi\n\n"+sse(started(`{}`), textStart, helloText, ended("end_turn", `{}`)), "data: ", "data:"), "\n", "\r\n"), "Hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := clientFor(t, "", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				// Pieces of a prime length cut lines and characters anywhere.
				step := 7
				if len(tc.body) > 1<<16 {
					step = 4099
				}
				for rest := []byte(tc.body); len(rest) > 0; {
					n := min(step, len(rest))
					_, _ = w.Write(rest[:n])
					w.(http.Flusher).Flush()
					rest = rest[n:]
				}
			})
			resp := ask(t, client, hi(opus))
			if resp.Message.Content != tc.want || resp.FinishReason != "stop" {
				t.Errorf("text of %d bytes, want %d; finish %q", len(resp.Message.Content), len(tc.want), resp.FinishReason)
			}
		})
	}
}

// Ten MiB of each: only both together are more than an answer may have.
func TestAnswerIsBounded(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("a", 1<<20)
	client := clientFor(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse(started(`{}`), textStart, helloText, toolStart))
		for range 10 {
			_, _ = io.WriteString(w, sse(
				`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"`+big+`"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"`+big+`"}}`,
			))
		}
	})
	if _, err := client.StreamChat(context.Background(), hi(opus), nil); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("an answer of 20 MiB: %v", err)
	}
}

func TestURLAndHeaders(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"":                "/v1/messages",
		"/":               "/v1/messages",
		"/v1":             "/v1/messages",
		"/v1/":            "/v1/messages",
		"/gateway/claude": "/gateway/claude/v1/messages",
	} {
		client := clientFor(t, path, func(w http.ResponseWriter, r *http.Request) {
			h := r.Header
			if r.Method != http.MethodPost || r.URL.String() != want {
				t.Errorf("base URL with %q: %s %s", path, r.Method, r.URL)
			}
			if h.Get("X-Api-Key") != testKey || h.Get("Anthropic-Version") != "2026-10-21" || h.Get("Authorization") != "" || h.Get("Anthropic-Beta") != "" {
				t.Errorf("headers %v", h)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, fixture(t, "text"))
		})
		ask(t, client, hi(opus))
	}
}

func TestEmbedSaysWhatToDo(t *testing.T) {
	t.Parallel()
	client, sent := answering(t, "")
	if _, err := client.Embed(context.Background(), "m", []string{"a"}); err == nil || !strings.Contains(err.Error(), "models.embedding") || len(*sent) != 0 {
		t.Errorf("err = %v after %d requests", err, len(*sent))
	}
}
