package openai_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// strictDeepSeek refuses what the documentation of DeepSeek says it refuses:
// https://api-docs.deepseek.com/guides/thinking_mode
type strictDeepSeek struct {
	mu     sync.Mutex
	bodies []map[string]any
	// answers are the streams it gives, the last one again and again.
	answers []string
}

func (d *strictDeepSeek) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	refuse := func(why string) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"type":"invalid_request_error"}}`, why)
	}
	if r.URL.Path == "/models" {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"deepseek-flash","object":"model"},{"id":"deepseek-v4-pro","object":"model"},{"id":"deepseek-next","object":"model"}]}`)
		return
	}
	if r.URL.Path != "/chat/completions" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		refuse(err.Error())
		return
	}
	d.mu.Lock()
	d.bodies = append(d.bodies, body)
	answer := d.answers[min(len(d.bodies), len(d.answers))-1]
	d.mu.Unlock()
	if body["tools"] != nil {
		for i, m := range body["messages"].([]any) {
			m := m.(map[string]any)
			if _, has := m["reasoning_content"]; m["role"] == "assistant" && !has {
				refuse(fmt.Sprintf("Missing `reasoning_content` field in the assistant message at message index %d", i))
				return
			}
		}
	}
	if f, ok := body["response_format"].(map[string]any); ok && f["type"] == "json_schema" {
		refuse("This response_format type is unavailable now")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, answer)
}

func (d *strictDeepSeek) last() map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.bodies[len(d.bodies)-1]
}

const deepSeekAnswer = `: keep-alive

data: {"choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":"I should look."}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"go.mod\"}"}}]}}]}

data: {"choices":[{"index":0,"delta":{"content":"","reasoning_content":null},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050,"prompt_cache_hit_tokens":900,"prompt_cache_miss_tokens":100,"completion_tokens_details":{"reasoning_tokens":30}}}

data: [DONE]

`

func deepSeek(t *testing.T, protocol, sendReasoning string, answers ...string) (*strictDeepSeek, *openai.Client) {
	t.Helper()
	d := &strictDeepSeek{answers: answers}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	return d, openai.NewClient(openai.Options{
		Endpoint:  stream.Endpoint{Protocol: protocol, BaseURL: srv.URL, APIKey: config.NewSecret("sk-unit-test"), HTTPClient: httpclient.New(), IdleTimeout: 5 * time.Second},
		CacheMode: llm.CacheModeNone, SendReasoning: sendReasoning,
	})
}

var deepSeekRequest = llm.ChatRequest{
	Model: "deepseek-flash",
	Messages: []llm.Message{
		{Role: llm.RoleSystem, Content: "You are kode."},
		{Role: llm.RoleUser, Content: "Which module is this?"},
		{Role: llm.RoleAssistant, ReasoningContent: "I look first.", ToolCalls: []llm.ToolCall{{ID: "c0", Name: "glob", Arguments: `{}`}}},
		{Role: llm.RoleTool, ToolCallID: "c0", Content: "go.mod"},
		{Role: llm.RoleAssistant, Content: "an answer of another model, without its thoughts"},
		{Role: llm.RoleUser, Content: "Go on."},
	},
	Tools: []llm.ToolSpec{{Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object"}`)}},
}

func quiet(llm.StreamEvent) error { return nil }

func TestDeepSeekGetsWhatItWants(t *testing.T) {
	t.Parallel()
	_, plain := deepSeek(t, config.ProtocolOpenAI, "never", deepSeekAnswer)
	if _, err := plain.StreamChat(t.Context(), deepSeekRequest, quiet); err == nil || !strings.Contains(err.Error(), "reasoning_content") {
		t.Fatalf("control: chat completions as for others gave %v", err)
	}

	_, gateway := deepSeek(t, config.ProtocolOpenAI, "auto", deepSeekAnswer)
	if _, err := gateway.StreamChat(t.Context(), deepSeekRequest, quiet); err != nil {
		t.Fatalf("behind a gateway: %v", err)
	}

	d, c := deepSeek(t, config.ProtocolDeepSeek, "always", deepSeekAnswer)
	req := deepSeekRequest
	req.ResponseSchema = json.RawMessage(`{"type":"object"}`)
	resp, err := c.StreamChat(t.Context(), req, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.bodies) != 1 {
		t.Errorf("%d requests, want one: a format it refuses costs another", len(d.bodies))
	}
	if m := resp.Message; m.ReasoningContent != "I should look." || len(m.ToolCalls) != 1 || m.ToolCalls[0].Arguments != `{"path":"go.mod"}` {
		t.Errorf("message %+v", m)
	}
	if u := resp.Usage; u.InputTokens != 1000 || u.CachedInputTokens != 900 || u.OutputTokens != 50 {
		t.Errorf("usage %+v", u)
	}
	var sent []any
	for _, m := range d.last()["messages"].([]any) {
		sent = append(sent, m.(map[string]any)["reasoning_content"])
	}
	if want := []any{nil, nil, "I look first.", nil, "", nil}; !slices.Equal(sent, want) {
		t.Errorf("reasoning sent back: %q, want %q", sent, want)
	}
	for _, field := range []string{"thinking", "reasoning_effort", "response_format"} {
		if v, has := d.last()[field]; has {
			t.Errorf("%s = %v, which nobody chose", field, v)
		}
	}
}

func TestDeepSeekThinksAsMuchAsChosen(t *testing.T) {
	t.Parallel()
	for effort, want := range map[string]string{"none": `map[type:disabled] <nil>`, "low": `<nil> low`, "max": `<nil> max`} {
		d, c := deepSeek(t, config.ProtocolDeepSeek, "always", deepSeekAnswer)
		req := deepSeekRequest
		req.ReasoningEffort = effort
		if _, err := c.StreamChat(t.Context(), req, quiet); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(d.last()["thinking"], " ", d.last()["reasoning_effort"]); got != want {
			t.Errorf("%s is sent as %q, want %q", effort, got, want)
		}
	}
	// Any other provider gets the level as it is.
	d, c := deepSeek(t, config.ProtocolOpenAI, "always", deepSeekAnswer)
	req := deepSeekRequest
	req.Messages, req.ReasoningEffort = req.Messages[:2], "none"
	if _, err := c.StreamChat(t.Context(), req, quiet); err != nil || d.last()["reasoning_effort"] != "none" || d.last()["thinking"] != nil {
		t.Errorf("elsewhere none is sent as %v, %v, %v", d.last()["reasoning_effort"], d.last()["thinking"], err)
	}
}

func TestDeepSeekIsAskedAgainWhenItGivesUp(t *testing.T) {
	t.Parallel()
	gaveUp := `data: {"choices":[{"index":0,"delta":{"content":""},"finish_reason":"insufficient_system_resource"}]}` + "\n\ndata: [DONE]\n\n"
	d, c := deepSeek(t, config.ProtocolDeepSeek, "always", gaveUp, deepSeekAnswer)
	resp, err := c.StreamChat(t.Context(), deepSeekRequest, quiet)
	if err != nil || len(resp.Message.ToolCalls) != 1 || len(d.bodies) != 2 {
		t.Errorf("%d requests gave %+v, %v; want the answer of the second", len(d.bodies), resp.Message, err)
	}
}

func TestDeepSeekModelsAreKnown(t *testing.T) {
	t.Parallel()
	_, c := deepSeek(t, config.ProtocolDeepSeek, "always", deepSeekAnswer)
	models, err := c.ListModels(t.Context())
	if err != nil || len(models) != 3 {
		t.Fatalf("%+v, %v", models, err)
	}
	flash, next, pro := models[0], models[1], models[2]
	if flash.ContextWindow != 1_000_000 || !flash.Vision || !flash.HasPricing || flash.Pricing.InputPer1M != 0.15 || !slices.Contains(flash.Efforts, "none") {
		t.Errorf("flash: %+v", flash)
	}
	if pro.Vision || !pro.VisionKnown || pro.Pricing.OutputPer1M != 1.98 {
		t.Errorf("pro: %+v", pro)
	}
	if next.ContextWindow != 0 || next.HasPricing {
		t.Errorf("a model that kode does not know yet: %+v", next)
	}
}
