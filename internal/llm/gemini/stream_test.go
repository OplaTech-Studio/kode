package gemini_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

// The answers of Google's documentation, each chunk on one line as alt=sse
// sends it.
const (
	// aistudio.google.com/docs/text-generation (generateContent), "Streaming
	// responses", then the example response of
	// aistudio.google.com/api-reference/generate-content/stream-generate-content.
	docText = `data: {"candidates": [{"content": {"parts": [{"text": "The image displays"}],"role": "model"},"index": 0}],"usageMetadata": {"promptTokenCount": 8},"modelVersion": "gemini-helium","responseId": "mAitaLmkHPPlz7IPvtfUqQ4"}

data: {"candidates": [{"content": {"parts": [{"text": " the following materials:\n\n*   **Wood:** The accordion and the violin are primarily"}],"role": "model"},"index": 0}],"usageMetadata": {"promptTokenCount": 8},"modelVersion": "gemini-helium","responseId": "mAitaLmkHPPlz7IPvtfUqQ4"}

data: {"candidates": [{"content": {"parts": [{"text": " At the bottom was a note in her own handwriting: \"Don't forget to bring it back.\""}],"role": "model"},"finishReason": "STOP","index": 0}],"modelVersion": "gemini-3.8-flash","responseId": "7xH5aO2bKoGqz7IPv9fx-AQ","usageMetadata": {"candidatesTokenCount": 62,"promptTokenCount": 8,"promptTokensDetails": [{"modality": "TEXT","tokenCount": 8}],"thoughtsTokenCount": 398,"totalTokenCount": 468}}

`
	// aistudio.google.com/docs/thought-signatures (generateContent), "Parallel
	// function calling example".
	docCalls = `data: {"candidates": [{"content": {"parts": [{"functionCall": {"name": "get_current_temperature","args": {"location": "Paris"}},"thoughtSignature": "<Signature_A>"},{"functionCall": {"name": "get_current_temperature","args": {"location": "London"}}}],"role": "model"},"finishReason": "STOP","index": 0}]}

`
	// aistudio.google.com/docs/tool-combination (generateContent): a call with
	// an id.
	docCallWithID = `data: {"candidates": [{"content": {"parts": [{"functionCall": {"name": "getWeather","args": {"city": "Utqiaġvik, Alaska"},"id": "m4q8z1v6"},"thoughtSignature": "..."}],"role": "model"},"finishReason": "STOP"}]}

`
)

// chunk is one event with parts and the rest of its candidate.
func chunk(parts, rest string) string {
	return `data: {"candidates":[{"content":{"role":"model","parts":[` + parts + `]}` + rest + `}]}` + "\n\n"
}

const stop = `,"finishReason":"STOP"`

// chat answers with body and returns what kode makes of it.
func chat(t *testing.T, body string) (resp llm.ChatResponse, events []llm.StreamEvent, requests int, err error) {
	t.Helper()
	client := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, _ *http.Request) {
		requests++
		answer(w, body)
	})
	resp, err = client.StreamChat(context.Background(), llm.ChatRequest{Model: model}, func(ev llm.StreamEvent) error {
		events = append(events, ev)
		return nil
	})
	return resp, events, requests, err
}

func TestDocumentedText(t *testing.T) {
	t.Parallel()
	resp, events, _, err := chat(t, docText)
	if err != nil {
		t.Fatal(err)
	}
	const want = "The image displays the following materials:\n\n*   **Wood:** The accordion and the violin are primarily" +
		` At the bottom was a note in her own handwriting: "Don't forget to bring it back."`
	if resp.Message.Content != want || resp.FinishReason != "stop" || len(events) != 3 {
		t.Errorf("answer = %+v with %d events", resp, len(events))
	}
	if usage := (llm.TokenUsage{InputTokens: 8, OutputTokens: 460}); !resp.HasUsage || resp.Usage != usage {
		t.Errorf("usage = %+v, want %+v", resp.Usage, usage)
	}
}

func TestDocumentedCalls(t *testing.T) {
	t.Parallel()
	resp, _, _, err := chat(t, docCalls)
	if err != nil {
		t.Fatal(err)
	}
	calls := resp.Message.ToolCalls
	if len(calls) != 2 || calls[0].Arguments != `{"location": "Paris"}` || calls[1].Arguments != `{"location": "London"}` ||
		calls[0].ID == "" || calls[0].ID == calls[1].ID || resp.FinishReason != "tool_calls" {
		t.Errorf("answer = %+v", resp)
	}
	const parts = `[{"functionCall":{"name":"get_current_temperature","args":{"location":"Paris"}},"thoughtSignature":"<Signature_A>"},` +
		`{"functionCall":{"name":"get_current_temperature","args":{"location":"London"}}}]`
	if s := resp.Message.State; s == nil || s.Protocol != config.ProtocolGemini || s.Model != model || !sameJSON(t, string(s.Data), parts) {
		t.Errorf("state = %+v", s)
	}

	resp, _, _, err = chat(t, docCallWithID)
	want := []llm.ToolCall{{ID: "m4q8z1v6", Name: "getWeather", Arguments: `{"city": "Utqiaġvik, Alaska"}`}}
	if err != nil || !reflect.DeepEqual(resp.Message.ToolCalls, want) {
		t.Errorf("calls = %+v, err = %v", resp.Message.ToolCalls, err)
	}
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := errors.Join(json.Unmarshal([]byte(a), &x), json.Unmarshal([]byte(b), &y)); err != nil {
		t.Error(err)
	}
	return reflect.DeepEqual(x, y)
}

// What the model wrote goes back as it came, whatever kode shows of it.
func TestAnswerGoesBackUnchanged(t *testing.T) {
	t.Parallel()
	var bodies []string
	client := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		answer(w, chunk(`{"text":"let me <see>","thought":true}`, "")+
			chunk(`{"text":""}`, "")+
			chunk(`{"text":"I look","thoughtSignature":"c2ln+/=","partMetadata":{"new":1.50}}`, "")+
			chunk(`{"functionCall":{"name":"glob","args":{"b":1e2,"a":"é"}},"thoughtSignature":"QUJD"},{"functionCall":{"name":"glob"}}`, "")+
			chunk(`{"text":"","thoughtSignature":"ZW5k"}`, stop))
	})
	user := llm.Message{Role: llm.RoleUser, Content: "hi"}
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model, Messages: []llm.Message{user}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := resp.Message
	if m.ReasoningContent != "let me <see>" || m.Content != "I look" || len(m.ToolCalls) != 2 || m.ToolCalls[1].Arguments != "{}" {
		t.Errorf("message = %+v", m)
	}
	// As a saved session has it.
	saved, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var loaded llm.Message
	if err := json.Unmarshal(saved, &loaded); err != nil {
		t.Fatal(err)
	}
	if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model, Messages: []llm.Message{
		user, loaded,
		{Role: llm.RoleTool, ToolCallID: m.ToolCalls[0].ID, Content: "x"},
		{Role: llm.RoleTool, ToolCallID: m.ToolCalls[1].ID, Content: "y"},
	}}, nil); err != nil {
		t.Fatal(err)
	}
	const want = `{"role":"model","parts":[{"text":"let me \u003csee\u003e","thought":true},` +
		`{"text":"I look","thoughtSignature":"c2ln+/=","partMetadata":{"new":1.50}},` +
		`{"functionCall":{"name":"glob","args":{"b":1e2,"a":"é"}},"thoughtSignature":"QUJD"},{"functionCall":{"name":"glob"}},` +
		`{"text":"","thoughtSignature":"ZW5k"}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"glob","response":{"output":"x"}}},{"functionResponse":{"name":"glob","response":{"output":"y"}}}]}]`
	if !strings.Contains(bodies[1], want) {
		t.Errorf("sent %s\nwant %s", bodies[1], want)
	}
}

// Thoughts alone say nothing worth a turn of the history.
func TestThoughtsAloneAreNoState(t *testing.T) {
	t.Parallel()
	resp, _, _, err := chat(t, chunk(`{"text":"hm","thought":true}`, `,"finishReason":"MAX_TOKENS"`))
	if err != nil || resp.Message.ReasoningContent != "hm" || resp.Message.State != nil {
		t.Errorf("answer = %+v, err = %v", resp, err)
	}
}

// A made-up tool name cannot go back in the raw provider state: Google would
// refuse every later turn of the session with the same model.
func TestMadeUpToolNameDropsState(t *testing.T) {
	t.Parallel()
	for made, want := range map[string]string{
		"list dir":                "list_dir",
		"đọc tệp":                 "__c_t_p",
		"multi_tool_use.parallel": "multi_tool_use_parallel",
	} {
		t.Run(made, func(t *testing.T) {
			t.Parallel()
			var bodies []string
			client := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(body))
				if len(bodies) == 1 {
					answer(w, chunk(`{"functionCall":{"name":`+strconv.Quote(made)+`,"args":{}},"thoughtSignature":"QUJD"}`, stop))
					return
				}
				answer(w, okBody)
			})
			user := llm.Message{Role: llm.RoleUser, Content: "hi"}
			resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model, Messages: []llm.Message{user}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Message.State != nil {
				t.Errorf("state = %s, want nil for made-up tool name %q", resp.Message.State.Data, made)
			}
			if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Name != made {
				t.Fatalf("calls = %+v", resp.Message.ToolCalls)
			}
			if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model, Messages: []llm.Message{
				user, resp.Message,
				{Role: llm.RoleTool, ToolCallID: resp.Message.ToolCalls[0].ID, Content: "no such tool", IsError: true},
			}}, nil); err != nil {
				t.Fatal(err)
			}
			sent := bodies[1]
			if strings.Contains(sent, made) || !strings.Contains(sent, `"functionCall":{"id":`) ||
				!strings.Contains(sent, `"name":"`+want+`"`) || !strings.Contains(sent, `"functionResponse":{"id":`) ||
				!strings.Contains(sent, `"thoughtSignature":"skip_thought_signature_validator"`) {
				t.Errorf("second request sent %s, want sanitized %q without %q", sent, want, made)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	usage := func(fields string) string { return `data: {"usageMetadata":{` + fields + `}}` + "\n\n" }
	for _, tc := range []struct {
		name, stream string
		want         llm.TokenUsage
		has          bool
	}{
		{"none", chunk(`{"text":"x"}`, stop), llm.TokenUsage{}, false},
		{"the last one counts, a cached prefix is part of the prompt",
			usage(`"promptTokenCount":9000,"candidatesTokenCount":1`) + chunk(`{"text":"x"}`, stop) +
				usage(`"promptTokenCount":9000,"cachedContentTokenCount":8192,"candidatesTokenCount":5,"thoughtsTokenCount":20,"totalTokenCount":9025`),
			llm.TokenUsage{InputTokens: 9000, CachedInputTokens: 8192, OutputTokens: 25}, true},
		{"nonsense", chunk(`{"text":"x"}`, stop) + usage(`"promptTokenCount":-3,"cachedContentTokenCount":7,"candidatesTokenCount":-1`), llm.TokenUsage{}, true},
	} {
		if resp, _, _, err := chat(t, tc.stream); err != nil || resp.Usage != tc.want || resp.HasUsage != tc.has {
			t.Errorf("%s: usage = %+v (%v), err = %v", tc.name, resp.Usage, resp.HasUsage, err)
		}
	}
}

func TestFinishReasons(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]string{
		"STOP": "stop", "MAX_TOKENS": "length", "CONTINUATION": "length",
		"SAFETY": "content_filter", "RECITATION": "content_filter", "LANGUAGE": "content_filter", "BLOCKLIST": "content_filter",
		"PROHIBITED_CONTENT": "content_filter", "SPII": "content_filter", "MODEL_ARMOR": "content_filter", "ESCALATION": "content_filter",
	} {
		resp, _, requests, err := chat(t, chunk(`{"text":"so far"}`, `,"finishReason":"`+reason+`"`))
		if err != nil || resp.FinishReason != want || resp.Message.Content != "so far" || requests != 1 {
			t.Errorf("%s: answer = %+v, err = %v", reason, resp, err)
		}
	}
	// A refused answer may have no content at all.
	if resp, _, _, err := chat(t, `data: {"candidates":[{"finishReason":"SAFETY","index":0}]}`+"\n\n"); err != nil || resp.FinishReason != "content_filter" {
		t.Errorf("SAFETY without content: answer = %+v, err = %v", resp, err)
	}
	if resp, _, _, err := chat(t, `data: {"candidates":[{"content":{},"finishReason":"MAX_TOKENS"}]}`+"\n\n"); err != nil || resp.FinishReason != "length" {
		t.Errorf("MAX_TOKENS without content: answer = %+v, err = %v", resp, err)
	}
}

func TestBlockedPrompt(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"SAFETY", "OTHER", "PROHIBITED_CONTENT", "JAILBREAK"} {
		resp, _, requests, err := chat(t, `data: {"promptFeedback":{"blockReason":"`+reason+`"},"usageMetadata":{"promptTokenCount":4}}`+"\n\n")
		if err != nil || resp.FinishReason != "content_filter" || resp.Usage.InputTokens != 4 || requests != 1 {
			t.Errorf("%s: answer = %+v, err = %v, %d requests", reason, resp, err, requests)
		}
	}
	if resp, _, _, err := chat(t, `data: {"promptFeedback":{"safetyRatings":[]}}`+"\n\n"+chunk(`{"text":"x"}`, stop)); err != nil || resp.FinishReason != "stop" {
		t.Errorf("feedback that blocks nothing: answer = %+v, err = %v", resp, err)
	}
}

// An answer that went wrong on the way may come right when asked again, but its
// text must not have gone where another cannot follow it.
func TestBrokenAnswers(t *testing.T) {
	t.Parallel()
	for reason, again := range map[string]bool{
		"MALFORMED_FUNCTION_CALL": true, "MALFORMED_RESPONSE": true, "UNEXPECTED_TOOL_CALL": true, "OTHER": true,
		"TOO_MANY_TOOL_CALLS": false, "MISSING_THOUGHT_SIGNATURE": false, "PUP_LIMITED_DISABLED": false, "SOMETHING_NEW": false,
	} {
		finish := `,"finishReason":"` + reason + `","finishMessage":"call:glob{pattern"`
		wantRequests := 1
		if again {
			wantRequests = 3
		}
		if _, _, requests, err := chat(t, chunk("", finish)); err == nil || !strings.Contains(err.Error(), reason+": call:glob{pattern") || requests != wantRequests {
			t.Errorf("%s: %d requests, err = %v", reason, requests, err)
		}
		if _, _, requests, err := chat(t, chunk(`{"text":"seen"}`, "")+chunk("", finish)); err == nil || !strings.Contains(err.Error(), reason+": call:glob{pattern") || requests != 1 {
			t.Errorf("%s after text: %d requests, err = %v", reason, requests, err)
		}
	}
}

func TestCutStream(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stream   string
		requests int
	}{
		"nothing":           {"", 3},
		"no finish reason":  {chunk(`{"text":"half"}`, ""), 1},
		"half an event":     {chunk(`{"text":"half"}`, "") + `data: {"candidates":[{"finishReason":"ST`, 1},
		"a call, no reason": {chunk(`{"functionCall":{"name":"rm","args":{}}}`, ""), 3},
		"done, no reason":   {chunk(`{"text":"half"}`, "") + "data: [DONE]\n\n", 1},
	} {
		if resp, _, requests, err := chat(t, tc.stream); !errors.Is(err, io.ErrUnexpectedEOF) || requests != tc.requests {
			t.Errorf("%s: answer = %+v after %d requests, err = %v", name, resp, requests, err)
		}
	}
}

func TestOddStreams(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("ộ", 1<<20)
	for _, tc := range []struct{ name, stream, want string }{
		{"CRLF, comments, unknown fields and events", ": hi\r\nevent: x\r\ndata: {\"new\":{\"a\":[1]}}\r\n\r\n" +
			strings.ReplaceAll(chunk(`{"text":"a","new":true},{"newPart":{"x":1}}`, stop+`,"new":[]`), "\n", "\r\n"), "a"},
		{"empty deltas", "data:\n\n" + "data: {}\n\n" + chunk("", "") + chunk(`{"text":""},{}`, "") + `data: {"candidates":[]}` + "\n\n" + chunk(`{"text":"a"}`, stop), "a"},
		{"null fields", `data: {"error":null,"candidates":[{"content":null,"finishReason":null}],"promptFeedback":null,"usageMetadata":null}` + "\n\n" + chunk(`{"text":"a"}`, stop), "a"},
		{"a gateway's end marker", chunk(`{"text":"a"}`, stop) + "data: [DONE]\n\n", "a"},
		{"a big event", chunk(`{"text":"`+big+`"}`, stop), big},
		{"text after the reason", chunk(`{"text":"a"}`, stop) + chunk(`{"text":"b"}`, ""), "ab"},
	} {
		if resp, _, _, err := chat(t, tc.stream); err != nil || resp.Message.Content != tc.want {
			t.Errorf("%s: answer = %.200q, err = %v", tc.name, resp.Message.Content, err)
		}
	}

	// The text arrives in pieces that split characters.
	client := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, b := range []byte(chunk(`{"text":"Xin chào 你好"}`, stop)) {
			_, _ = w.Write([]byte{b})
			w.(http.Flusher).Flush()
		}
	})
	if resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model}, nil); err != nil || resp.Message.Content != "Xin chào 你好" {
		t.Errorf("byte by byte: answer = %+v, err = %v", resp, err)
	}
}

func TestBadStreams(t *testing.T) {
	t.Parallel()
	many := strings.TrimSuffix(strings.Repeat(`{"functionCall":{"name":"glob"}},`, 129), ",")
	for name, tc := range map[string]struct{ stream, want string }{
		"no JSON":        {"data: {nope\n\n", "decode"},
		"a text part":    {chunk(`"x"`, stop), "decode"},
		"no name":        {chunk(`{"functionCall":{"args":{}}}`, stop), "missing function name"},
		"too many calls": {chunk(many, stop), "tool call index 128"},
		"too big":        {strings.Repeat(chunk(`{"thoughtSignature":"`+strings.Repeat("A", 3<<20)+`"}`, ""), 6), "exceeds 16777216 bytes"},
	} {
		if resp, _, _, err := chat(t, tc.stream); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: answer = %+v, err = %v", name, resp.FinishReason, err)
		}
	}
}

// The error is the one of aistudio.google.com/docs/api-errors.
func TestRefusals(t *testing.T) {
	t.Parallel()
	const refusal = `{
  "error": {
    "code": %d,
    "message": "API key not valid. Please pass a valid API key. (` + apiKey + `)",
    "status": "INVALID_ARGUMENT",
    "details": [{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "API_KEY_INVALID", "domain": "googleapis.com"}]
  }
}`
	for status, wantRequests := range map[int]int{400: 1, 402: 1, 403: 1, 404: 1, 429: 10, 500: 10, 503: 10} {
		core, logs := observer.New(zap.DebugLevel)
		requests := 0
		client := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, _ *http.Request) {
			requests++
			w.Header().Set("Retry-After", "0")
			http.Error(w, fmt.Sprintf(refusal, status), status)
		})
		_, err := client.StreamChat(logging.WithLogger(context.Background(), zap.New(core)), llm.ChatRequest{Model: model}, nil)
		want := "API " + strconv.Itoa(status) + ": API key not valid. Please pass a valid API key. (" + config.NewSecret("").String() + ")"
		if err == nil || err.Error() != want || requests != wantRequests {
			t.Errorf("%d: %d requests, err = %v", status, requests, err)
		}
		if logged := fmt.Sprint(logs.All()); strings.Contains(logged, apiKey) || logs.Len() != 1 {
			t.Errorf("%d: logged %s", status, logged)
		}
	}
}

func TestErrorInTheStream(t *testing.T) {
	t.Parallel()
	const overload = `data: {"error":{"code":503,"message":"The model is overloaded.","status":"UNAVAILABLE"}}` + "\n\n"
	if _, _, requests, err := chat(t, overload); err == nil || err.Error() != "API 503: The model is overloaded." || requests != 10 {
		t.Errorf("at once: %d requests, err = %v", requests, err)
	}
	if _, _, requests, err := chat(t, chunk(`{"text":"half"}`, "")+overload); err == nil || err.Error() != "upstream stream error: The model is overloaded." || requests != 1 {
		t.Errorf("after text: %d requests, err = %v", requests, err)
	}
}
