package responses_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/responses"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// The files in testdata are copied from the documentation of OpenAI
// (developers.openai.com, December 2026):
//
//	text.sse             api/reference/resources/responses/methods/create, "Streaming"
//	function_call.jsonl  api/docs/guides/function-calling, "Streaming"
//	events.jsonl         the examples in api/reference/resources/responses/streaming-events
func readFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// documented returns the documented example of an event.
func documented(t *testing.T, eventType string) string {
	t.Helper()
	for line := range strings.Lines(readFixture(t, "events.jsonl")) {
		if strings.HasPrefix(line, `{"type":"`+eventType+`"`) {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("no example of %s", eventType)
	return ""
}

// sse frames events as a stream.
func sse(events ...string) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("data: " + ev + "\n\n")
	}
	return b.String()
}

const completed = `{"type":"response.completed","response":{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":60,"cache_write_tokens":30},"output_tokens":50,"output_tokens_details":{"reasoning_tokens":40}}}}`

// ask sends one request to a client whose provider answers with stream.
func ask(t *testing.T, answer string, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	t.Helper()
	client := newClient(t, responses.Options{}, func(w http.ResponseWriter, _ *http.Request) { writeStream(w, answer) })
	return client.StreamChat(context.Background(), userSays("hi"), onEvent)
}

func TestDocumentedTextStream(t *testing.T) {
	t.Parallel()
	resp, err := ask(t, readFixture(t, "text.sse"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "Hi" || resp.FinishReason != "stop" || !resp.HasUsage || resp.Usage != (llm.TokenUsage{InputTokens: 37, OutputTokens: 11}) {
		t.Errorf("response = %+v", resp)
	}
	const item = `[{"id":"msg_67c9fdcf37fc8190ba82116e33fb28c507b8b0ad4e5eb654","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hi there! How can I assist you today?","annotations":[],"logprobs":[]}]}]`
	if s := resp.Message.State; s == nil || string(s.Data) != item || s.Protocol != protocol || s.Model != "gpt-6.2-sol" {
		t.Errorf("state = %+v", s)
	}
}

func TestDocumentedFunctionCallStream(t *testing.T) {
	t.Parallel()
	events := strings.Split(strings.TrimSpace(readFixture(t, "function_call.jsonl")), "\n")
	resp, err := ask(t, sse(append(events, completed)...), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []llm.ToolCall{{ID: "call_1234xyz", Name: "get_weather", Arguments: `{"location":"Paris, France"}`}}
	if !slices.Equal(resp.Message.ToolCalls, want) || resp.FinishReason != "tool_calls" {
		t.Errorf("response = %+v", resp)
	}
	if resp.Usage != (llm.TokenUsage{InputTokens: 100, CachedInputTokens: 60, CacheWriteTokens: 30, OutputTokens: 50}) {
		t.Errorf("usage = %+v", resp.Usage)
	}
}

func TestDocumentedEndings(t *testing.T) {
	t.Parallel()
	refusal, summary := documented(t, "response.refusal.delta"), documented(t, "response.reasoning_summary_text.delta")
	incomplete := documented(t, "response.incomplete")
	for _, tc := range []struct {
		name, answer    string
		text, reasoning string
		finish, err     string
	}{
		{"completed", sse(refusal, documented(t, "response.completed")), "refusal text so far", "", "stop", ""},
		{"summary", sse(summary, completed), "", "**Responding to a greeting**", "stop", ""},
		{"open reasoning", sse(documented(t, "response.reasoning_text.delta"), completed), "", "The", "stop", ""},
		{"token limit", sse(refusal, incomplete), "refusal text so far", "", "length", ""},
		{"content filter", sse(refusal, strings.Replace(incomplete, "max_output_tokens", "content_filter", 1)), "refusal text so far", "", "content_filter", ""},
		{"another limit", sse(refusal, strings.Replace(incomplete, `{"reason":"max_output_tokens"}`, "null", 1)), "refusal text so far", "", "length", ""},
		{"failed", sse(refusal, documented(t, "response.failed")), "", "", "", "API 500: The model failed to generate a response."},
		{"failed at once", sse(documented(t, "response.failed")), "", "", "", "API 500: The model failed to generate a response."},
		{"failed without a reason", sse(`{"type":"response.failed","response":{"error":null}}`), "", "", "", "upstream stream error: the provider gave no reason"},
		{"error", sse(documented(t, "error")), "", "", "", "upstream stream error: Something went wrong"},
		{"nested error", sse(`{"type":"error","error":{"code":"slow_down","message":"wait"}}`), "", "", "", "API 429: wait"},
		{"numeric code", sse(`{"type":"error","code":502,"message":"bad gateway"}`), "", "", "", "API 502: bad gateway"},
		{"plan limit", sse(`{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"limit"}}}`), "", "", "", "API 429: limit"},
		{"cut", sse(refusal), "", "", "", io.ErrUnexpectedEOF.Error()},
		{"only DONE", sse(refusal, "[DONE]"), "", "", "", io.ErrUnexpectedEOF.Error()},
		{"cut inside the last event", strings.TrimSuffix(sse(refusal, completed), "\n"), "", "", "", io.ErrUnexpectedEOF.Error()},
		{"no JSON", sse("{"), "", "", "", "decode sse event: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp, err := ask(t, tc.answer, nil)
			if tc.err != "" {
				if err == nil || !strings.HasPrefix(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %s", err, tc.err)
				}
				return
			}
			if err != nil || resp.Message.Content != tc.text || !strings.HasPrefix(resp.Message.ReasoningContent, tc.reasoning) || resp.FinishReason != tc.finish {
				t.Errorf("response = %+v, err = %v", resp, err)
			}
			if tc.finish != "stop" && resp.Message.State != nil {
				t.Errorf("a cut answer has a state: %s", resp.Message.State.Data)
			}
		})
	}
}

func TestMessagesAndSummaryPartsAreParagraphs(t *testing.T) {
	t.Parallel()
	resp, err := ask(t, sse(
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"**A**"}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":1,"delta":"**B"}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":1,"delta":"**"}`,
		`{"type":"response.output_text.delta","output_index":1,"delta":"I look."}`,
		`{"type":"response.output_text.delta","output_index":2,"delta":""}`,
		`{"type":"response.output_text.delta","output_index":2,"delta":"Do"}`,
		`{"type":"response.output_text.delta","output_index":2,"content_index":1,"delta":"ne."}`,
		completed,
	), nil)
	if err != nil || resp.Message.ReasoningContent != "**A**\n\n**B**" || resp.Message.Content != "I look.\n\nDone." {
		t.Errorf("message = %+v, err = %v", resp.Message, err)
	}
}

func call(index, id, name, arguments string) string {
	args, _ := json.Marshal(arguments)
	return `{"type":"response.output_item.done","output_index":` + index + `,"item":{"type":"function_call","id":"fc_` + index +
		`","call_id":"` + id + `","name":"` + name + `","arguments":` + string(args) + `}}`
}

func TestParallelCallsComeInOutputOrder(t *testing.T) {
	t.Parallel()
	var written []int // of read_file, while it comes
	resp, err := ask(t, sse(
		`{"type":"response.output_item.added","output_index":300,"item":{"type":"function_call","id":"fc_300","call_id":"c300","name":"glob","arguments":""}}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_2","call_id":"c2","name":"read_file","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"path\""}`,
		`{"type":"response.function_call_arguments.delta","output_index":300,"delta":"{\"pattern\":"}`,
		`{"type":"response.function_call_arguments.delta","output_index":300,"delta":""}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":":1"}`,
		`{"type":"response.function_call_arguments.done","output_index":300,"arguments":"{\"pattern\":2}"}`,
		call("300", "c300", "glob", `{"pattern":2}`),
		call("2", "c2", "read_file", `{"path":1}`),
		call("1", "c1", "ls", "{}"),
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_0","summary":[],"encrypted_content":"gAAA"}}`,
		completed,
	), func(ev llm.StreamEvent) error {
		if ev.ToolName == "read_file" {
			written = append(written, ev.ToolBytes)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(written, []int{7, 9, 10}) {
		t.Errorf("told at %v bytes", written)
	}
	want := []llm.ToolCall{
		{ID: "c1", Name: "ls", Arguments: "{}"},
		{ID: "c2", Name: "read_file", Arguments: `{"path":1}`},
		{ID: "c300", Name: "glob", Arguments: `{"pattern":2}`},
	}
	if !slices.Equal(resp.Message.ToolCalls, want) {
		t.Errorf("calls = %+v", resp.Message.ToolCalls)
	}
	var items []struct{ ID string }
	if err := json.Unmarshal(resp.Message.State.Data, &items); err != nil || !slices.Equal(items, []struct{ ID string }{{"rs_0"}, {"fc_1"}, {"fc_2"}, {"fc_300"}}) {
		t.Errorf("state = %s", resp.Message.State.Data)
	}
}

// xAI counts the reasoning beside the output: https://docs.x.ai/docs/guides/reasoning.
func TestReasoningBesideTheOutputIsCounted(t *testing.T) {
	t.Parallel()
	resp, err := ask(t, sse(`{"type":"response.completed","response":{"usage":{"input_tokens":32,"input_tokens_details":{"cached_tokens":8},"output_tokens":9,"output_tokens_details":{"reasoning_tokens":110},"total_tokens":151}}}`), nil)
	if want := (llm.TokenUsage{InputTokens: 32, CachedInputTokens: 8, OutputTokens: 119}); err != nil || resp.Usage != want {
		t.Errorf("usage = %+v, %v", resp.Usage, err)
	}
}

// A call that was cut keeps what came of its arguments: the agent answers it
// with an error.
func TestCutCall(t *testing.T) {
	t.Parallel()
	resp, err := ask(t, sse(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"c0","name":"write_file","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"path\":\"a"}`,
		documented(t, "response.incomplete"),
	), nil)
	if err != nil || resp.FinishReason != "length" || !slices.Equal(resp.Message.ToolCalls, []llm.ToolCall{{ID: "c0", Name: "write_file", Arguments: `{"path":"a`}}) {
		t.Errorf("response = %+v, err = %v", resp, err)
	}

	// Without any of them it is no call without arguments, which would run.
	resp, err = ask(t, sse(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"c0","name":"list_dir","arguments":""}}`,
		documented(t, "response.incomplete"),
	), nil)
	if err != nil || !slices.Equal(resp.Message.ToolCalls, []llm.ToolCall{{ID: "c0", Name: "list_dir", Arguments: "{"}}) {
		t.Errorf("cut before the arguments: %+v, err = %v", resp, err)
	}
}

// Such items would be refused, or their results would not match them.
func TestAnswersWithoutAUsableState(t *testing.T) {
	t.Parallel()
	added := `{"type":"response.output_item.added","output_index":7,"item":{"type":"function_call","call_id":"c7","name":"ls","arguments":"{}"}}`
	for name, events := range map[string][]string{
		"reasoning not encrypted": {`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_0","summary":[],"encrypted_content":null}}`, call("1", "c1", "ls", "{}")},
		"broken arguments":        {call("0", "c0", "ls", `{"path":`)},
		"no call_id":              {call("0", "", "ls", "{}")},
		"a call_id twice":         {call("0", "c0", "ls", "{}"), call("1", "c0", "ls", "{}")},
		"a tool it made up":       {call("0", "c0", "multi_tool_use.parallel", "{}")},
		"an unfinished item":      {call("0", "c0", "ls", "{}"), added},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resp, err := ask(t, sse(append(events, completed)...), nil)
			if err != nil || resp.Message.State != nil || len(resp.Message.ToolCalls) == 0 {
				t.Errorf("message = %+v, err = %v", resp.Message, err)
			}
		})
	}
}

func TestOddStreams(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 1<<20)
	answer := ": keepalive\n\nevent: response.output_text.delta\r\ndata: {\"type\":\"response.output_text.delta\",\r\ndata: \"output_index\":0,\"delta\":\"Xin ch\u00e0o \U00020000\"}\r\n\r\ndata:\n\n" + sse(
		`{"delta":{"a":1},"type":"response.new_thing.delta"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"tool_search_call","arguments":{"paths":["crm"]},"content":"x"}}`,
		`{"type":"keepalive","sequence_number":9}`,
		`null`, `7`,
		`{"type":"response.output_text.delta","output_index":0,"delta":"`+long+`"}`,
		completed,
		`{"type":"response.failed"}`,
	)
	client := newClient(t, responses.Options{}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		head := iotest.OneByteReader(strings.NewReader(answer[:600])) // cuts characters and frames
		flush := http.NewResponseController(w).Flush
		for buf := make([]byte, 1); ; {
			n, err := head.Read(buf)
			_, _ = w.Write(buf[:n])
			if errors.Join(err, flush()) != nil {
				break
			}
		}
		_, _ = io.WriteString(w, answer[600:])
	})
	resp, err := client.StreamChat(context.Background(), userSays("hi"), nil)
	if err != nil || resp.Message.Content != "Xin ch\u00e0o \U00020000"+long {
		t.Errorf("content of %d bytes, err = %v", len(resp.Message.Content), err)
	}

	for name, events := range map[string][]string{
		"a known event with a wrong type": {`{"type":"response.output_text.delta","delta":{"a":1}}`, completed},
		"two items at one index":          {call("0", "c0", "ls", "{}"), call("0", "c1", "ls", "{}"), completed},
		"a call without a name":           {call("0", "c0", "", "{}"), completed},
		"an item that is missing":         {`{"type":"response.output_item.done","output_index":0}`, completed},
	} {
		if resp, err := ask(t, sse(events...), nil); err == nil {
			t.Errorf("%s: %+v", name, resp)
		}
	}
}

func TestAnAnswerThatNeverEndsIsCut(t *testing.T) {
	t.Parallel()
	delta := `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"` + strings.Repeat("a", 3<<20) + `"}`
	if _, err := ask(t, sse(delta, delta, delta, delta, delta, delta), nil); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("err = %v", err)
	}
}

// What was written of a call is paid for, so it is asked for only twice more.
func TestAFailureInsideACallIsRetriedTwice(t *testing.T) {
	t.Parallel()
	calls := 0
	client := newClient(t, responses.Options{}, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeStream(w, sse(
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"c0","name":"ls","arguments":""}}`,
			documented(t, "response.failed"),
		))
	})
	if _, err := client.StreamChat(context.Background(), userSays("hi"), nil); err == nil || calls != 3 {
		t.Errorf("%d requests, err = %v", calls, err)
	}
}

func TestAnErrorOfTheReaderEndsTheStream(t *testing.T) {
	t.Parallel()
	stop := errors.New("stop")
	_, err := ask(t, readFixture(t, "text.sse"), func(llm.StreamEvent) error { return stop })
	if !errors.Is(err, stop) {
		t.Errorf("err = %v", err)
	}
}

func TestNoCreditSSEDoesNotRetryAndIsRefused(t *testing.T) {
	t.Parallel()
	for _, code := range []string{
		"credit_balance_exhausted",
		"organization_spend_limit_exceeded",
		"project_spend_limit_exceeded",
		"api_key_spend_limit_exceeded",
		"organization_usage_limit_exceeded",
		"billing_hard_limit_reached",
		"insufficient_quota",
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			client := newClient(t, responses.Options{
				Endpoint: stream.Endpoint{QuotaPause: time.Millisecond},
			}, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writeStream(w, sse(`{"type":"response.failed","response":{"error":{"code":"`+code+`","message":"Out of credit"}}}`))
			})
			ctx, cancel := context.WithTimeout(llm.WithQuotaWait(t.Context(), func() bool { return true }), 200*time.Millisecond)
			defer cancel()
			req := userSays("hi")
			req.Patient = true
			_, err := client.StreamChat(ctx, req, nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("calls = %d, want 1", got)
			}
			if !llm.Refused(err) {
				t.Errorf("llm.Refused(%v) = false, want true", err)
			}
			if !llm.NoCredit(err) {
				t.Errorf("llm.NoCredit(%v) = false, want true", err)
			}
		})
	}
}
