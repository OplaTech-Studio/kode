package bedrock

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

func event(kind, payload string) []byte {
	return frame(payload, ":event-type", kind, ":content-type", "application/json", ":message-type", "event")
}

func exception(kind, payload string) []byte {
	return frame(payload, ":exception-type", kind, ":content-type", "application/json", ":message-type", "exception")
}

// recorded returns the frames of an answer in testdata, one event a line.
//
//   - text.jsonl is the example of
//     https://docs.aws.amazon.com/bedrock/latest/userguide/conversation-inference.html,
//     without the part that it leaves out.
//   - reasoning.jsonl and tool-calls.jsonl are recordings of ConverseStream from
//     https://github.com/vercel/ai/tree/main/packages/amazon-bedrock/src/__fixtures__.
func recorded(t *testing.T, name string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	lines := bufio.NewScanner(bytes.NewReader(data))
	for lines.Scan() {
		var ev map[string]json.RawMessage
		if err := json.Unmarshal(lines.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		for kind, payload := range ev {
			out = append(out, event(kind, string(payload)))
		}
	}
	return out
}

// ask returns the client's reading of an answer.
func ask(t *testing.T, frames ...[]byte) (llm.ChatResponse, string, error) {
	t.Helper()
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { respond(w, frames...) }, nil)
	var shown strings.Builder
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: opus}, func(ev llm.StreamEvent) error {
		shown.WriteString(ev.ReasoningDelta + ev.TextDelta)
		return nil
	})
	return resp, shown.String(), err
}

func TestRecordedAnswers(t *testing.T) {
	t.Parallel()
	const thought = "Let me count the r's in \"strawberry\":\n\ns-t-r-a-w-b-e-r-r-y\n\nr appears at positions 3, 8, and 9.\n\nSo there are 3 r's."
	for _, tc := range []struct {
		file   string
		want   llm.Message
		finish string
		usage  llm.TokenUsage
	}{
		{"text.jsonl", llm.Message{Content: " Title: The"}, "length", llm.TokenUsage{InputTokens: 47, OutputTokens: 20}},
		{
			"reasoning.jsonl",
			llm.Message{ReasoningContent: thought, Content: "There are **3** r's in \"strawberry\":\n\n1. st**r**awbe**r****r**y"},
			"stop", llm.TokenUsage{InputTokens: 51, OutputTokens: 94},
		},
		{
			"tool-calls.jsonl",
			llm.Message{Content: "2 + 2 equals 4. Now let me check the weather for you.", ToolCalls: []llm.ToolCall{
				{ID: "weather-tool-1", Name: "weather", Arguments: `{"location":"San Francisco"}`},
				{ID: "weather-tool-2", Name: "weather", Arguments: `{"location":"London"}`},
			}},
			"tool_calls", llm.TokenUsage{InputTokens: 500, OutputTokens: 100},
		},
	} {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			resp, shown, err := ask(t, recorded(t, tc.file)...)
			if err != nil {
				t.Fatal(err)
			}
			got := resp.Message
			if got.Content != tc.want.Content || got.ReasoningContent != tc.want.ReasoningContent || !slices.Equal(got.ToolCalls, tc.want.ToolCalls) {
				t.Errorf("message = %+v", got)
			}
			if shown != tc.want.ReasoningContent+tc.want.Content {
				t.Errorf("shown = %q", shown)
			}
			if resp.FinishReason != tc.finish || resp.Usage != tc.usage || !resp.HasUsage {
				t.Errorf("finish = %q, usage = %+v", resp.FinishReason, resp.Usage)
			}
			if (got.State != nil) != (tc.want.ReasoningContent != "") {
				t.Errorf("state = %+v", got.State)
			}
		})
	}
}

// Reasoning goes back as it came and where it stood, whatever came between.
func TestReasoningGoesBackUnchangedAndInPlace(t *testing.T) {
	t.Parallel()
	const signature = "Ep0C+/=="
	resp, _, err := ask(t,
		event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":""}},"p":"abcd"}`), // sent while a model thinks unseen
		event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"Ep0C"}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"+/=="}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"Ca"}}`),
		event("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"fé."}}`),
		event("contentBlockDelta", `{"contentBlockIndex":2,"delta":{"text":"More."}}`),
		event("contentBlockStart", `{"contentBlockIndex":3,"start":{"toolUse":{"toolUseId":"t1","name":"x"}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":3,"delta":{"toolUse":{"input":"{}"}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":4,"delta":{"reasoningContent":{"redactedContent":"AAEC"}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":4,"delta":{"reasoningContent":{"redactedContent":"AwQ="}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":5,"delta":{"reasoningContent":{"text":"no signature"}}}`),
		event("contentBlockStart", `{"contentBlockIndex":6,"start":{"toolUse":{"toolUseId":"t2","name":"y"}}}`),
		event("contentBlockStop", `{"contentBlockIndex":6}`),
		ok[0], ok[1],
	)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "Café.More." || resp.Message.ReasoningContent != "no signature" {
		t.Errorf("message = %+v", resp.Message)
	}
	// Saving a session and loading it again changes nothing.
	saved, err := json.Marshal(resp.Message)
	if err != nil {
		t.Fatal(err)
	}
	var loaded llm.Message
	if err := json.Unmarshal(saved, &loaded); err != nil {
		t.Fatal(err)
	}
	want := `{"messages":[{"role":"assistant","content":[
		{"reasoningContent":{"reasoningText":{"text":"","signature":"` + signature + `"}}},
		{"text":"Café."},{"text":"More."},
		{"toolUse":{"toolUseId":"t1","name":"x","input":{}}},
		{"reasoningContent":{"redactedContent":"AAECAwQ="}},
		{"toolUse":{"toolUseId":"t2","name":"y","input":{}}}
	]}],"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{"thinking":{"type":"adaptive","display":"summarized"}}}`
	sameJSON(t, requestOf(t, llm.ChatRequest{Model: opus, Messages: []llm.Message{loaded}}, nil), want)

	plain := func(name string, m llm.Message) {
		body := requestOf(t, llm.ChatRequest{Model: opus, Messages: []llm.Message{m}}, nil)
		if strings.Contains(body, "reasoningContent") || !strings.Contains(body, `"text":"`+m.Content+`"`) {
			t.Errorf("%s: %s", name, body)
		}
	}
	other := loaded
	other.Content = "rewritten"
	plain("a message changed since", other)
	other = loaded
	other.ToolCalls = other.ToolCalls[:1]
	plain("a call taken out", other)
	for _, data := range []string{`{`, `{"parts":[{"text":-3},{"text":14}]}`, `{"parts":[{"text":99}]}`} {
		state := *loaded.State
		state.Data = []byte(data)
		plain(data, llm.Message{Role: llm.RoleAssistant, Content: "Café.More.", State: &state})
	}
}

func TestFinishReasons(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]string{
		"end_turn": "stop", "stop_sequence": "stop", "tool_use": "tool_calls",
		"max_tokens": "length", "model_context_window_exceeded": "length",
		"guardrail_intervened": "content_filter", "content_filtered": "content_filter",
		"a_new_one": "a_new_one",
	} {
		resp, _, err := ask(t, event("messageStop", `{"stopReason":"`+reason+`"}`), ok[1])
		if err != nil || resp.FinishReason != want {
			t.Errorf("%s: finish = %q, err = %v, want %q", reason, resp.FinishReason, err, want)
		}
	}
	for _, reason := range []string{"malformed_model_output", "malformed_tool_use"} {
		text := event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"x"}}`)
		if _, _, err := ask(t, text, event("messageStop", `{"stopReason":"`+reason+`"}`), ok[1]); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: err = %v", reason, err)
		}
	}
}

// The usage comes after the reason of the end, and counts for a failed answer.
func TestAMalformedAnswerIsReadToItsUsage(t *testing.T) {
	t.Parallel()
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		respond(w, event("messageStop", `{"stopReason":"malformed_tool_use"}`), event("metadata", `{"usage":{"inputTokens":10,"outputTokens":3}}`))
	}, nil)
	router, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{Main: config.ModelSpec{Model: opus}})
	if err != nil {
		t.Fatal(err)
	}
	main, _, err := router.Main()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := main.StreamChat(context.Background(), llm.ChatRequest{Model: opus}, nil); err == nil || !strings.Contains(err.Error(), "malformed_tool_use") {
		t.Errorf("err = %v", err)
	}
	if got := router.Summary(); got.InputTokens != 30 || got.OutputTokens != 9 {
		t.Errorf("counted %+v for three tries", got)
	}
}

func TestUsageAddsWhatTheCacheHeld(t *testing.T) {
	t.Parallel()
	resp, _, err := ask(t, ok[0], event("metadata", `{"usage":{"inputTokens":10,"outputTokens":3,"totalTokens":1113,"cacheReadInputTokens":1000,"cacheWriteInputTokens":100}}`))
	if want := (llm.TokenUsage{InputTokens: 1110, CachedInputTokens: 1000, CacheWriteTokens: 100, OutputTokens: 3}); err != nil || resp.Usage != want {
		t.Errorf("usage = %+v, err = %v, want %+v", resp.Usage, err, want)
	}
}

func TestTheEndOfTheStream(t *testing.T) {
	t.Parallel()
	text := event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"x"}}`)
	for name, tc := range map[string]struct {
		frames   [][]byte
		wantErr  error
		hasUsage bool
	}{
		"in order":                      {[][]byte{text, ok[0], ok[1]}, nil, true},
		"usage first":                   {[][]byte{text, ok[1], ok[0]}, nil, true},
		"without usage":                 {[][]byte{text, ok[0]}, nil, true},
		"metadata without usage":        {[][]byte{text, ok[0], event("metadata", `{}`)}, nil, false},
		"unknown events":                {[][]byte{event("somethingNew", `not json`), text, ok[0], event("ping", ``), ok[1]}, nil, true},
		"nothing after the end is read": {[][]byte{text, ok[0], ok[1], []byte("junk")}, nil, true},
		"no messageStop":                {[][]byte{text}, io.ErrUnexpectedEOF, false},
		"usage without messageStop":     {[][]byte{text, ok[1]}, io.ErrUnexpectedEOF, false},
		"cut in a frame after the stop": {[][]byte{text, ok[0], ok[1][:20]}, io.ErrUnexpectedEOF, false},
	} {
		resp, _, err := ask(t, tc.frames...)
		if !errors.Is(err, tc.wantErr) || resp.HasUsage != tc.hasUsage {
			t.Errorf("%s: err = %v, usage = %v", name, err, resp.HasUsage)
		}
		if err == nil && resp.Message.Content != "x" {
			t.Errorf("%s: message = %+v", name, resp.Message)
		}
	}
}

func TestEOFBetweenMessageStopAndMetadataKeepsSpendCapWorking(t *testing.T) {
	t.Parallel()
	text := event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"hello world"}}`)
	var turn atomic.Int32
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if turn.Add(1) == 1 {
			respond(w, text, ok[0]) // EOF before metadata
			return
		}
		respond(w, text, ok[0], ok[1])
	}, nil)
	spec := config.ModelSpec{
		Provider: "bedrock",
		Model:    opus,
		Pricing:  config.ModelPricing{InputPer1M: 3, OutputPer1M: 15},
	}
	router, err := llm.NewRouter(map[string]llm.Client{"bedrock": client}, config.ModelsConfig{Main: spec})
	if err != nil {
		t.Fatal(err)
	}
	if err := router.SetSpendCap(5); err != nil {
		t.Fatal(err)
	}
	c, active, err := router.Main()
	if err != nil {
		t.Fatal(err)
	}
	req := llm.ChatRequest{Model: active.Model, Messages: []llm.Message{{Role: llm.RoleUser, Content: "say hello"}}}
	resp, err := c.StreamChat(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("first turn: %v", err)
	}
	if !resp.HasUsage || !resp.Usage.Estimated || resp.Usage.InputTokens <= 0 || resp.Usage.OutputTokens <= 0 {
		t.Fatalf("first turn usage = %+v (has=%v), want estimated input/output tokens", resp.Usage, resp.HasUsage)
	}
	if _, err := c.StreamChat(context.Background(), req, nil); err != nil {
		t.Fatalf("second turn blocked after EOF before metadata: %v", err)
	}
}

func TestErrorsInTheStream(t *testing.T) {
	t.Parallel()
	const message = `{"message":"the provider's words"}`
	text := event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"x"}}`)
	unmodeled := frame("", ":message-type", "error", ":error-code", "InternalError", ":error-message", "the provider's words")
	for _, tc := range []struct {
		name      string
		frame     []byte
		wantTries int32
	}{
		{"throttled", exception("throttlingException", message), 10},
		{"unavailable", exception("serviceUnavailableException", message), 10},
		{"internal", exception("internalServerException", message), 10},
		{"model", exception("modelStreamErrorException", message), 10},
		{"unmodeled", unmodeled, 10},
		{"invalid", exception("validationException", message), 1},
		{"a new one", exception("somethingNewException", message), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var tries atomic.Int32
			var begun atomic.Bool
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				tries.Add(1)
				if begun.Load() {
					respond(w, text, tc.frame)
					return
				}
				respond(w, tc.frame)
			}, nil)
			_, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: opus}, nil)
			if err == nil || !strings.Contains(err.Error(), "the provider's words") || strings.Contains(err.Error(), "{") {
				t.Errorf("err = %v", err)
			}
			if got := tries.Load(); got != tc.wantTries {
				t.Errorf("%d tries, want %d", got, tc.wantTries)
			}
			begun.Store(true)
			tries.Store(0)
			if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: opus}, nil); err == nil || tries.Load() != min(3, tc.wantTries) {
				t.Errorf("after a part of the answer: %d tries, err = %v", tries.Load(), err)
			}
		})
	}
}

func TestHostileAnswers(t *testing.T) {
	t.Parallel()
	endless := func(payload string) func() []byte {
		f := event("contentBlockDelta", payload)
		return func() []byte { return f }
	}
	index := 0
	for name, next := range map[string]func() []byte{
		"empty reasoning blocks without end": func() []byte {
			index++
			return event("contentBlockDelta", `{"contentBlockIndex":`+strconv.Itoa(index)+`,"delta":{"reasoningContent":{"text":""}}}`)
		},
		"a signature without end": endless(`{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"` + strings.Repeat("s", 1<<20) + `"}}}`),
		"redacted without end":    endless(`{"contentBlockIndex":0,"delta":{"reasoningContent":{"redactedContent":"` + strings.Repeat("AAAA", 1<<18) + `"}}}`),
	} {
		reply := &stream.Reply{}
		read := 0
		err := readAnswer(readerFunc(func() []byte { read++; return next() }), reply, false)
		if err == nil || errors.Is(err, io.EOF) || read > 1<<20 {
			t.Errorf("%s: err = %v after %d frames", name, err, read)
		}
	}
	for name, f := range map[string][]byte{
		"not JSON":                    event("contentBlockDelta", `{`),
		"redacted that is not base64": event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"redactedContent":"*"}}}`),
		"input for no tool":           event("contentBlockDelta", `{"contentBlockIndex":7,"delta":{"toolUse":{"input":"{}"}}}`),
		"a tool without a name":       event("contentBlockStart", `{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"a"}}}`),
	} {
		if resp, _, err := ask(t, f, ok[0], ok[1]); err == nil {
			t.Errorf("%s: %+v", name, resp.Message)
		}
	}
}

// Blocks that are sent side by side are kept apart by their index.
func TestInterleavedBlocks(t *testing.T) {
	t.Parallel()
	frames := [][]byte{
		event("contentBlockStart", `{"contentBlockIndex":5,"start":{"toolUse":{"toolUseId":"a","name":"x"}}}`),
		event("contentBlockStart", `{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"b","name":"y"}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"q\":"}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":5,"delta":{"toolUse":{"input":"{\"p\":\"é"}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"1}"}}}`),
		event("contentBlockDelta", `{"contentBlockIndex":5,"delta":{"toolUse":{"input":"\"}"}}}`),
		// A server that numbers all of its blocks alike.
		event("contentBlockStart", `{"contentBlockIndex":5,"start":{"toolUse":{"toolUseId":"c","name":"x"}}}`),
		event("contentBlockStart", `{"contentBlockIndex":6,"start":{"toolUse":{"toolUseId":"d","name":"y"}}}`),
		ok[0], ok[1],
	}
	want := []llm.ToolCall{
		{ID: "a", Name: "x", Arguments: `{"p":"é"}`}, {ID: "b", Name: "y", Arguments: `{"q":1}`},
		{ID: "c", Name: "x", Arguments: "{}"}, {ID: "d", Name: "y", Arguments: "{}"},
	}
	resp, _, err := ask(t, frames...)
	if err != nil || !slices.Equal(resp.Message.ToolCalls, want) {
		t.Errorf("calls = %+v, err = %v", resp.Message.ToolCalls, err)
	}
	// Byte by byte, as a network may deliver it.
	if err := readAnswer(iotest.OneByteReader(bytes.NewReader(bytes.Join(frames, nil))), &stream.Reply{}, false); err != nil {
		t.Error(err)
	}
}

// readerFunc reads what each call returns, one after the other.
func readerFunc(next func() []byte) io.Reader {
	var rest []byte
	return reader(func(p []byte) (int, error) {
		if len(rest) == 0 {
			rest = next()
		}
		n := copy(p, rest)
		rest = rest[n:]
		return n, nil
	})
}

type reader func([]byte) (int, error)

func (r reader) Read(p []byte) (int, error) { return r(p) }
