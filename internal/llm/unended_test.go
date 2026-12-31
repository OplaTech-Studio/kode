package llm_test

import (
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

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/anthropic"
	"github.com/OplaTech-Studio/kode/internal/llm/gemini"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/responses"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// wireAnswers are the pieces of an answer in the words of each protocol: how one opens, a
// part of it with a text, and how it ends.
var wireAnswers = map[string]struct{ begun, more, ended string }{
	config.ProtocolOpenAI: {
		more:  `data: {"choices":[{"delta":{"content":TEXT}}]}`,
		ended: `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1}}` + "\n\ndata: [DONE]",
	},
	config.ProtocolAnthropic: {
		begun: `data: {"type":"message_start","message":{"usage":{"input_tokens":1000,"output_tokens":1}}}` + "\n\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n",
		more:  `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":TEXT}}`,
		ended: `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}` + "\n\n" + `data: {"type":"message_stop"}`,
	},
	config.ProtocolResponses: {
		more:  `data: {"type":"response.output_text.delta","output_index":0,"delta":TEXT}`,
		ended: `data: {"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":1}}}`,
	},
	config.ProtocolGemini: {
		more:  `data: {"candidates":[{"content":{"parts":[{"text":TEXT}]}}]}`,
		ended: `data: {"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1}}`,
	},
}

// unendedRouter has a model whose first answer is told by first, and any later one is whole.
func unendedRouter(t *testing.T, protocol string, first func(ctx context.Context, say func(text string) error)) (*llm.Router, *atomic.Int32) {
	t.Helper()
	wire, requests := wireAnswers[protocol], new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		say := func(text string) error {
			quoted, _ := json.Marshal(text)
			_, err := io.WriteString(w, strings.Replace(wire.more, "TEXT", string(quoted), 1)+"\n\n")
			_ = http.NewResponseController(w).Flush()
			return err
		}
		_, _ = io.WriteString(w, wire.begun)
		if requests.Add(1) == 1 {
			first(r.Context(), say)
			return
		}
		_ = say("whole")
		_, _ = io.WriteString(w, wire.ended+"\n\n")
	}))
	t.Cleanup(srv.Close)
	at := stream.Endpoint{Protocol: protocol, BaseURL: srv.URL, APIKey: config.NewSecret("a-made-up-key"), RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond}
	client := map[string]func() llm.Client{
		config.ProtocolOpenAI:    func() llm.Client { return openai.NewClient(openai.Options{Endpoint: at}) },
		config.ProtocolAnthropic: func() llm.Client { return anthropic.NewClient(at, llm.CacheModeNone) },
		config.ProtocolResponses: func() llm.Client { return responses.NewClient(responses.Options{Endpoint: at}) },
		config.ProtocolGemini:    func() llm.Client { return gemini.NewClient(gemini.Options{Endpoint: at}) },
	}[protocol]()
	r, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 1000, OutputPer1M: 1000}}})
	if err != nil {
		t.Fatal(err)
	}
	return r, requests
}

func askOnce(ctx context.Context, t *testing.T, r *llm.Router, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	t.Helper()
	c, spec, err := r.Main()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.StreamChat(ctx, llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: strings.Repeat("x", 4000)}}}, onEvent)
	if resp.HasUsage {
		r.RecordUsage(spec, resp.Usage)
	}
	return resp, err
}

func forEachProtocol(t *testing.T, test func(t *testing.T, protocol string)) {
	t.Helper()
	for protocol := range wireAnswers {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			test(t, protocol)
		})
	}
}

func setCap(t *testing.T, r *llm.Router, usd float64) {
	t.Helper()
	if err := r.SetSpendCap(usd); err != nil {
		t.Fatal(err)
	}
}

// A model that goes round in circles once does not end a session with a cap, and what that
// has cost is counted.
func TestACapOutlivesAnAnswerInCircles(t *testing.T) {
	t.Parallel()
	forEachProtocol(t, func(t *testing.T, protocol string) {
		r, _ := unendedRouter(t, protocol, func(ctx context.Context, say func(string) error) {
			for ctx.Err() == nil && say("I'll output the tool call. I'll output. Done. ") == nil {
				continue
			}
		})
		setCap(t, r, 100)
		if resp, err := askOnce(t.Context(), t, r, nil); err != nil || resp.FinishReason != llm.FinishRepeated {
			t.Fatalf("%q, %v", resp.FinishReason, err)
		}
		cost := r.Summary().TotalCostUSD
		if resp, err := askOnce(t.Context(), t, r, nil); err != nil || resp.Message.Content != "whole" || cost < 2 { // 1000 tokens each way are a dollar
			t.Errorf("after an answer that has cost $%v: %q, %v", cost, resp.Message.Content, err)
		}
		setCap(t, r, cost)
		if _, err := askOnce(t.Context(), t, r, nil); !errors.Is(err, llm.ErrSpendCap) {
			t.Errorf("over the cap: %v", err)
		}
	})
}

func TestABrokenAnswerCountsForTheCap(t *testing.T) {
	t.Parallel()
	forEachProtocol(t, func(t *testing.T, protocol string) {
		r, requests := unendedRouter(t, protocol, func(_ context.Context, say func(string) error) { _ = say("half an ans") })
		setCap(t, r, 0.5)
		if _, err := askOnce(t.Context(), t, r, nil); !errors.Is(err, llm.ErrSpendCap) || requests.Load() != 1 {
			t.Errorf("%d requests, though the first has cost more than there is: %v", requests.Load(), err)
		}
	})
}

func TestAnAnswerThatTheUserStopsIsCounted(t *testing.T) {
	t.Parallel()
	forEachProtocol(t, func(t *testing.T, protocol string) {
		r, _ := unendedRouter(t, protocol, func(ctx context.Context, say func(string) error) { _ = say("half an ans"); <-ctx.Done() })
		ctx, stop := context.WithCancel(t.Context())
		_, err := askOnce(ctx, t, r, func(llm.StreamEvent) error { stop(); return nil })
		if got := r.Summary(); err == nil || got.InputTokens < 1000 || got.InputTokens > 1100 || got.OutputTokens == 0 {
			t.Errorf("counted %d in and %d out: %v", got.InputTokens, got.OutputTokens, err)
		}
	})
}

// Nobody has seen any of an answer that is only wanted whole, as for /compact, so it is asked
// for again when it broke off.
func TestAnAnswerThatNobodyListensToIsAskedForAgain(t *testing.T) {
	t.Parallel()
	forEachProtocol(t, func(t *testing.T, protocol string) {
		r, requests := unendedRouter(t, protocol, func(_ context.Context, say func(string) error) { _ = say("half an ans") })
		if resp, err := askOnce(t.Context(), t, r, nil); err != nil || resp.Message.Content != "whole" || requests.Load() != 2 {
			t.Errorf("%q after %d requests: %v", resp.Message.Content, requests.Load(), err)
		}
	})
}

// Who has begun to answer has read the input, and bills it, whatever comes after.
func TestAnAnswerWithoutAWordCostsItsInput(t *testing.T) {
	t.Parallel()
	forEachProtocol(t, func(t *testing.T, protocol string) {
		r, requests := unendedRouter(t, protocol, func(context.Context, func(string) error) { /* and gone */ })
		if resp, err := askOnce(t.Context(), t, r, nil); err != nil || resp.Message.Content != "whole" || requests.Load() != 2 {
			t.Fatalf("%q after %d requests: %v", resp.Message.Content, requests.Load(), err)
		}
		want := 1010 // about 1000 of the first, which is an estimate, and 10 of the second
		if protocol == config.ProtocolAnthropic {
			want = 2000 // it says so itself, at the beginning of each
		}
		if got := r.Summary().InputTokens; got < want || got > want+100 {
			t.Errorf("counted %d in", got)
		}
	})
}

// A word counts once, however often it comes in the frames of a protocol.
func TestABrokenAnswerIsNotCountedTwice(t *testing.T) {
	t.Parallel()
	forEachProtocol(t, func(t *testing.T, protocol string) {
		text := strings.Repeat("each of these words is one of many; ", 100) // 900 tokens
		r, _ := unendedRouter(t, protocol, func(ctx context.Context, say func(string) error) {
			for i := range 10 {
				_ = say(fmt.Sprint(i, text[i*360:(i+1)*360]))
			}
			<-ctx.Done()
		})
		ctx, stop := context.WithCancel(t.Context())
		heard := 0
		_, _ = askOnce(ctx, t, r, func(ev llm.StreamEvent) error {
			if heard += len(ev.TextDelta); heard >= len(text) {
				stop()
			}
			return nil
		})
		if got := r.Summary().OutputTokens; got < 850 || got > 950 {
			t.Errorf("counted %d out", got)
		}
	})
}
