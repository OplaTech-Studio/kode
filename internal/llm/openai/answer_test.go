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
