package openai_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// answersOf has a provider give these streams, one for each request and the last one again and
// again, and returns what kode makes of them and how often it asked.
func answersOf(t *testing.T, streams ...string) (llm.ChatResponse, int32, error) {
	t.Helper()
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, streams[min(int(asked.Add(1)), len(streams))-1])
	}))
	t.Cleanup(srv.Close)
	client := openai.NewClient(openai.Options{Endpoint: stream.Endpoint{Protocol: config.ProtocolOpenAI, BaseURL: srv.URL, RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond}})
	resp, err := client.StreamChat(t.Context(), llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
	return resp, asked.Load(), err
}

// chunks frames the events of a stream.
func chunks(events ...string) string {
	return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
}

const saysHalf = `{"choices":[{"delta":{"content":"half"}}]}`

func TestWordsThatComeAnotherWay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, answer, text, reasoning, finish string }{
		{"a refusal has a field of its own", chunks(
			`{"choices":[{"index":0,"delta":{"role":"assistant","content":null,"refusal":"I cannot "}}]}`,
			`{"choices":[{"index":0,"delta":{"refusal":"help with that."}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]"), "I cannot help with that.", "", "stop"},
		// https://docs.mistral.ai/capabilities/reasoning
		{"Mistral thinks in a list of chunks", chunks(
			`{"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			`{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"Two and "}]}]},"finish_reason":null}]}`,
			`{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"two."}]},{"type":"text","text":"It is "}]},"finish_reason":null}]}`,
			`{"choices":[{"index":0,"delta":{"content":"four."},"finish_reason":"stop"}]}`, "[DONE]"), "It is four.", "Two and two.", "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp, asked, err := answersOf(t, tc.answer)
			if err != nil || asked != 1 {
				t.Fatalf("after %d requests: %v", asked, err)
			}
			if m := resp.Message; m.Content != tc.text || m.ReasoningContent != tc.reasoning || resp.FinishReason != tc.finish {
				t.Errorf("text %q, reasoning %q, finish %q", m.Content, m.ReasoningContent, resp.FinishReason)
			}
		})
	}
}

// Z.ai and Mistral have words of their own for why an answer ended:
// https://docs.z.ai/api-reference/llm/chat-completion, https://docs.mistral.ai/api/endpoint/chat.
func TestWhyAnAnswerEndedInOtherWords(t *testing.T) {
	t.Parallel()
	ends := func(reason string) string {
		return chunks(saysHalf, `{"choices":[{"delta":{},"finish_reason":"`+reason+`"}]}`, "[DONE]")
	}
	for reason, want := range map[string]string{
		"sensitive":                     "content_filter",
		"content_filter: RECITATION":    "content_filter",
		"model_context_window_exceeded": "length",
		"model_length":                  "length",
		"tool_calls":                    "tool_calls",
		"something_new":                 "something_new",
	} {
		if resp, _, err := answersOf(t, ends(reason)); err != nil || resp.FinishReason != want || resp.Message.Content != "half" {
			t.Errorf("%s: finish %q with %q, %v; want %q", reason, resp.FinishReason, resp.Message.Content, err, want)
		}
	}
	whole := chunks(`{"choices":[{"delta":{"content":"whole"},"finish_reason":"stop"}]}`, "[DONE]")
	for _, reason := range []string{"error", "network_error", "function_call_filter: MALFORMED_FUNCTION_CALL"} {
		if resp, asked, err := answersOf(t, ends(reason), whole); err != nil || asked != 2 || resp.Message.Content != "whole" {
			t.Errorf("%s: %q after %d requests, %v", reason, resp.Message.Content, asked, err)
		}
		for name, each := range map[string]string{"each time": ends(reason), "without a word": strings.Replace(ends(reason), "half", "", 1)} {
			if _, asked, err := answersOf(t, each); err == nil || asked != 3 || !strings.Contains(err.Error(), reason) {
				t.Errorf("%s %s: %d requests, %v", reason, name, asked, err)
			}
		}
	}
}

// With the reason of the end the answer is whole. To ask again for a [DONE] that a provider
// does not send would pay for the answer three times, and then lose it.
func TestAnAnswerIsWholeWithoutDone(t *testing.T) {
	t.Parallel()
	call := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`
	ended := `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`
	usage := `{"choices":[],"usage":{"prompt_tokens":70,"completion_tokens":8}}`
	for name, tc := range map[string]struct {
		answer    string
		estimated bool
	}{
		"with its usage":       {chunks(call, ended, usage), false},
		"cut before its usage": {chunks(call, ended) + "data: {\"choi", true},
	} {
		resp, asked, err := answersOf(t, tc.answer)
		if err != nil || asked != 1 || len(resp.Message.ToolCalls) != 1 || resp.FinishReason != "tool_calls" {
			t.Errorf("%s: %+v after %d requests, %v", name, resp, asked, err)
		}
		if !resp.HasUsage || resp.Usage.Estimated != tc.estimated || resp.Usage.OutputTokens == 0 {
			t.Errorf("%s: usage = %+v", name, resp.Usage)
		}
	}
	if _, asked, err := answersOf(t, chunks(call)); err == nil || asked != 3 {
		t.Errorf("a call without an end: %d requests, %v", asked, err)
	}
}
