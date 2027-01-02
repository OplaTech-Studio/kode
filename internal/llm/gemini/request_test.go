package gemini_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/gemini"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

const (
	apiKey = "AIza-unit-test-0123456789"
	model  = "gemini-3.8-flash"
	okBody = `data: {"candidates":[{"content":{"parts":[{"text":"ok"}],"role":"model"},"finishReason":"STOP"}]}` + "\n\n"
)

// newClient talks to handler at base, a path on it: on the Gemini API with
// apiKey, and on Vertex AI without credentials, which this machine needs none of.
func newClient(t *testing.T, protocol, base string, handler http.HandlerFunc) *gemini.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	opts := gemini.Options{
		Endpoint: stream.Endpoint{Protocol: protocol, BaseURL: srv.URL + base, RetryBaseDelay: time.Millisecond},
		Project:  "my-project",
		Location: "europe-west1",
	}
	if protocol == config.ProtocolGemini {
		opts.APIKey = config.NewSecret(apiKey)
	}
	return gemini.NewClient(opts)
}

func answer(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, body)
}

// sent returns the body that req makes.
func sent(t *testing.T, protocol string, req llm.ChatRequest) string {
	t.Helper()
	var body []byte
	client := newClient(t, protocol, "", func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		answer(w, okBody)
	})
	if _, err := client.StreamChat(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func state(protocol, parts string) *llm.ProviderState {
	return &llm.ProviderState{Protocol: protocol, Model: model, Data: []byte(parts)}
}

func TestWhereRequestsGo(t *testing.T) {
	t.Parallel()
	const vertexModels = "/v1/projects/my-project/locations/europe-west1/publishers/google/models/"
	for _, tc := range []struct{ name, protocol, base, want string }{
		{"gemini", config.ProtocolGemini, "", "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse"},
		{"slash", config.ProtocolGemini, "/", "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse"},
		{"gateway", config.ProtocolGemini, "/google/", "/google/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse"},
		{"the URL of the docs", config.ProtocolGemini, "/v1beta/", "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse"},
		{"vertex", config.ProtocolVertex, "", vertexModels + "gemini-3.8-flash:streamGenerateContent?alt=sse"},
		{"vertex gateway", config.ProtocolVertex, "/gw/v1/", "/gw" + vertexModels + "gemini-3.8-flash:streamGenerateContent?alt=sse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got string
			client := newClient(t, tc.protocol, tc.base, func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.String()
				wantKey := ""
				if tc.protocol == config.ProtocolGemini {
					wantKey = apiKey
				}
				if r.Method != http.MethodPost || r.Header.Get("X-Goog-Api-Key") != wantKey || r.Header.Get("Authorization") != "" {
					t.Errorf("%s with headers %v", r.Method, r.Header)
				}
				answer(w, okBody)
			})
			if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model}, nil); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("URL = %s\nwant  %s", got, tc.want)
			}
		})
	}
}

// history is a tool loop as another protocol left it, then two answers of this
// model, whose parts must go back as they came.
func history(protocol string) []llm.Message {
	return []llm.Message{
		{Role: llm.RoleSystem, Content: "You are kode."},
		{Role: llm.RoleUser, Content: "look [Image #1]", Images: []llm.Image{{MediaType: "image/png", Data: []byte("\x89PNG")}}},
		{
			Role: llm.RoleAssistant, Content: "Xin chào", ReasoningContent: "the thoughts of another model",
			ToolCalls: []llm.ToolCall{
				{ID: "c1", Name: "read_file", Arguments: `{"path":"a.go"}`},
				{ID: "c2", Name: "glob", Arguments: `{"pattern":`},
			},
			State: &llm.ProviderState{Protocol: config.ProtocolAnthropic, Model: model, Data: []byte(`{"secret":1}`)},
		},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: "package a"},
		{Role: llm.RoleTool, ToolCallID: "c2", Content: "bad arguments", IsError: true},
		{Role: llm.RoleUser, Content: "go on"},
		{Role: llm.RoleAssistant},
		{
			Role: llm.RoleAssistant, ReasoningContent: "hm",
			ToolCalls: []llm.ToolCall{
				{ID: "m4q8z1v6", Name: "glob", Arguments: `{"pattern":"*"}`},
				{ID: "call_made_by_kode", Name: "glob", Arguments: `{}`},
			},
			State: state(protocol, `[{"text":"hm","thought":true},`+
				`{"functionCall":{"name":"glob","args":{"pattern":"*"},"id":"m4q8z1v6"},"thoughtSignature":"c2ln+/="},`+
				`{"functionCall":{"name":"glob","args":{}}}]`),
		},
		{Role: llm.RoleTool, ToolCallID: "m4q8z1v6", Content: "a.go"},
		{Role: llm.RoleTool, ToolCallID: "call_made_by_kode", Content: ""},
		{Role: llm.RoleAssistant, Content: "done", State: state(protocol, `[{"text":"do"},{"text":"ne"},{"text":"","thoughtSignature":"ZW5k"}]`)},
		{Role: llm.RoleUser, Content: "thanks"},
	}
}

func TestHistory(t *testing.T) {
	t.Parallel()
	const (
		system = `{"systemInstruction":{"parts":[{"text":"You are kode."}]},"contents":[` +
			`{"role":"user","parts":[{"text":"look [Image #1]"},{"inlineData":{"mimeType":"image/png","data":"iVBORw=="}}]},`
		own = `{"text":"go on"}]},` +
			`{"role":"model","parts":[{"text":"hm","thought":true},` +
			`{"functionCall":{"name":"glob","args":{"pattern":"*"},"id":"m4q8z1v6"},"thoughtSignature":"c2ln+/="},` +
			`{"functionCall":{"name":"glob","args":{}}}]},` +
			`{"role":"user","parts":[{"functionResponse":{"id":"m4q8z1v6","name":"glob","response":{"output":"a.go"}}},` +
			`{"functionResponse":{"name":"glob","response":{"output":""}}}]},` +
			`{"role":"model","parts":[{"text":"do"},{"text":"ne"},{"text":"","thoughtSignature":"ZW5k"}]},` +
			`{"role":"user","parts":[{"text":"thanks"}]}],` +
			`"generationConfig":{"thinkingConfig":{"includeThoughts":true}}}`
	)
	for protocol, foreign := range map[string]string{
		config.ProtocolGemini: `{"role":"model","parts":[{"text":"Xin chào"},` +
			`{"functionCall":{"id":"c1","name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"skip_thought_signature_validator"},` +
			`{"functionCall":{"id":"c2","name":"glob","args":{}}}]},` +
			`{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"read_file","response":{"output":"package a"}}},` +
			`{"functionResponse":{"id":"c2","name":"glob","response":{"error":"bad arguments"}}},`,
		// v1 of Vertex AI has no ids: they are not in its reference, which
		// matches by name and order.
		config.ProtocolVertex: `{"role":"model","parts":[{"text":"Xin chào"},` +
			`{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"skip_thought_signature_validator"},` +
			`{"functionCall":{"name":"glob","args":{}}}]},` +
			`{"role":"user","parts":[{"functionResponse":{"name":"read_file","response":{"output":"package a"}}},` +
			`{"functionResponse":{"name":"glob","response":{"error":"bad arguments"}}},`,
	} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			if got, want := sent(t, protocol, llm.ChatRequest{Model: model, Messages: history(protocol)}), system+foreign+own; got != want {
				t.Errorf("sent\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// A saved session may be damaged; it must still go on.
func TestBrokenStateIsReplacedByTheMessage(t *testing.T) {
	t.Parallel()
	for _, data := range []string{`{"not":"parts"}`, `[{"text":`, `[]`, `["x"]`, `null`, `[{"functionCall":{"name":"a_call_the_message_lacks"}}]`} {
		body := sent(t, config.ProtocolGemini, llm.ChatRequest{Model: model, Messages: []llm.Message{
			{Role: llm.RoleUser, Content: "hi"},
			{Role: llm.RoleAssistant, Content: "hello", State: state(config.ProtocolGemini, data)},
			{Role: llm.RoleUser, Content: "again"},
		}})
		if !strings.Contains(body, `{"role":"model","parts":[{"text":"hello"}]}`) {
			t.Errorf("state %s: sent %s", data, body)
		}
	}
	// A state kept by an older version with a made-up tool name must be rebuilt too.
	for _, protocol := range []string{config.ProtocolGemini, config.ProtocolVertex} {
		body := sent(t, protocol, llm.ChatRequest{Model: model, Messages: []llm.Message{
			{Role: llm.RoleUser, Content: "hi"},
			{
				Role:      llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{ID: "c1", Name: "list dir", Arguments: "{}"}},
				State:     state(protocol, `[{"functionCall":{"name":"list dir","args":{}},"thoughtSignature":"QUJD"}]`),
			},
			{Role: llm.RoleTool, ToolCallID: "c1", Content: "no such tool", IsError: true},
		}})
		if strings.Contains(body, "list dir") || !strings.Contains(body, `"name":"list_dir"`) || !strings.Contains(body, "skip_thought_signature_validator") {
			t.Errorf("%s: saved state with made-up name sent %s", protocol, body)
		}
	}
}

// Vertex AI refuses GIF images, and would refuse every later request of the
// session too.
func TestVertexGetsNoGIF(t *testing.T) {
	t.Parallel()
	req := llm.ChatRequest{Model: model, Messages: []llm.Message{{
		Role: llm.RoleUser, Images: []llm.Image{{MediaType: "image/gif", Data: []byte("GIF89a")}, {MediaType: "image/webp", Data: []byte("RIFF")}},
	}}}
	if body := sent(t, config.ProtocolVertex, req); strings.Contains(body, "image/gif") || !strings.Contains(body, "GIF image was left out") || !strings.Contains(body, `"image/webp"`) {
		t.Errorf("Vertex AI got %s", body)
	}
	if body := sent(t, config.ProtocolGemini, req); !strings.Contains(body, `"image/gif"`) || strings.Contains(body, "left out") {
		t.Errorf("the Gemini API got %s", body)
	}
}

func TestOptions(t *testing.T) {
	t.Parallel()
	temperature := 0.0
	const schema = `{"type":"object","properties":{"n":{"type":["integer","null"]}},"additionalProperties":false,"$defs":{}}`
	for _, tc := range []struct {
		name string
		req  llm.ChatRequest
		want string
	}{
		{"nothing set", llm.ChatRequest{Model: model}, `"generationConfig":{"thinkingConfig":{"includeThoughts":true}}}`},
		{"all set", llm.ChatRequest{Model: model, Temperature: &temperature, MaxTokens: 64, ReasoningEffort: "high", ResponseSchema: json.RawMessage(schema)},
			`"generationConfig":{"temperature":0,"maxOutputTokens":32768,"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"HIGH"},` +
				`"responseMimeType":"application/json","responseJsonSchema":` + schema + `}}`},
		{"room to think and answer", llm.ChatRequest{Model: model, MaxTokens: 10_000}, `"generationConfig":{"maxOutputTokens":34576,"thinkingConfig":{"includeThoughts":true}}}`},
		{"minimal", llm.ChatRequest{Model: "gemini-3.6-flash", ReasoningEffort: "minimal"}, `"thinkingLevel":"MINIMAL"}}}`},
		{"4 knows no minimal", llm.ChatRequest{Model: "gemini-4-carbon", ReasoningEffort: "minimal"}, `"thinkingLevel":"LOW"}}}`},
		{"3.8 knows no minimal", llm.ChatRequest{Model: "gemini-3.8-flash", ReasoningEffort: "minimal"}, `"thinkingLevel":"LOW"}}}`},
		{"pro knows no minimal", llm.ChatRequest{Model: "gemini-3.1-pro-preview", ReasoningEffort: "minimal"}, `"thinkingLevel":"LOW"}}}`},
		{"the first 3 knows no medium", llm.ChatRequest{Model: "gemini-3-pro-preview", ReasoningEffort: "medium"}, `"thinkingLevel":"HIGH"}}}`},
		{"medium", llm.ChatRequest{Model: "gemini-3.1-pro-preview", ReasoningEffort: "medium"}, `"thinkingLevel":"MEDIUM"}}}`},
		{"the most", llm.ChatRequest{Model: "gemini-4-neon", ReasoningEffort: "max"}, `"thinkingLevel":"XHIGH"}}}`},
		{"3.8 ends at high", llm.ChatRequest{Model: "gemini-3.8-flash", ReasoningEffort: "xhigh"}, `"thinkingLevel":"HIGH"}}}`},
		{"2.5 ends at high", llm.ChatRequest{Model: "gemini-2.5-pro", ReasoningEffort: "max"}, `"thinkingConfig":{"includeThoughts":true,"thinkingBudget":24576}}}`},
		{"2.5 has budgets", llm.ChatRequest{Model: "gemini-2.5-pro", ReasoningEffort: "medium"}, `"thinkingConfig":{"includeThoughts":true,"thinkingBudget":8192}}}`},
		{"2.5 as it likes", llm.ChatRequest{Model: "gemini-2.5-pro"}, `"thinkingConfig":{"includeThoughts":true}}}`},
		{"may not think", llm.ChatRequest{Model: "gemma-4-31b-it", MaxTokens: 64}, `"generationConfig":{"maxOutputTokens":64}}`},
		{"asked to think", llm.ChatRequest{Model: "gemma-4-31b-it", ReasoningEffort: "low"}, `"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"LOW"}}}`},
		{"tools", llm.ChatRequest{Model: "m", Tools: []llm.ToolSpec{
			{Name: "glob", Description: "Find files"},
			{Name: "mcp__x__read", Description: "Read", Parameters: json.RawMessage(schema)},
		}}, `"tools":[{"functionDeclarations":[{"name":"glob","description":"Find files"},` +
			`{"name":"mcp__x__read","description":"Read","parametersJsonSchema":` + schema + `}]}],"generationConfig":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.req.Messages = []llm.Message{{Role: llm.RoleUser, Content: "hi"}}
			if got := sent(t, config.ProtocolGemini, tc.req); !strings.HasSuffix(got, tc.want) {
				t.Errorf("sent %s\nwant the end %s", got, tc.want)
			}
		})
	}
}

// The signature is optional on Gemini 2.5, so a made-up one can only do harm.
func TestNoPlaceholderSignatureForGemini25(t *testing.T) {
	t.Parallel()
	body := sent(t, config.ProtocolGemini, llm.ChatRequest{Model: "gemini-2.5-flash", Messages: history(config.ProtocolGemini)})
	if strings.Contains(body, "skip_thought_signature_validator") {
		t.Errorf("sent %s", body)
	}
}

// Google caches the prompt by its beginning: what was sent once must be sent
// the same with every later step.
func TestPromptPrefixIsStable(t *testing.T) {
	t.Parallel()
	all := history(config.ProtocolGemini)
	tools := []llm.ToolSpec{{Name: "glob", Parameters: json.RawMessage(`{"type":"object"}`)}}
	const end = `]}],"tools":[{"functionDeclarations":[{"name":"glob","parametersJsonSchema":{"type":"object"}}]}],` +
		`"generationConfig":{"thinkingConfig":{"includeThoughts":true}}}`
	last := ""
	for n := 2; n <= len(all); n++ {
		body := sent(t, config.ProtocolGemini, llm.ChatRequest{Model: model, Messages: all[:n], Tools: tools})
		prefix, ok := strings.CutSuffix(body, end)
		if !ok || !strings.HasPrefix(prefix, last) {
			t.Fatalf("with %d messages kode sent\n%s\nafter\n%s", n, body, last)
		}
		last = prefix
	}
}

func TestResponseSchemaIsDroppedWhenRefused(t *testing.T) {
	t.Parallel()
	var bodies []string
	client := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if len(bodies) == 1 {
			http.Error(w, `{"error":{"code":400,"message":"no schema with tools","status":"INVALID_ARGUMENT"}}`, http.StatusBadRequest)
			return
		}
		answer(w, okBody)
	})
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model, ResponseSchema: json.RawMessage(`{"type":"object"}`)}, nil)
	if err != nil || resp.Message.Content != "ok" || len(bodies) != 2 || strings.Contains(bodies[1], "responseMimeType") {
		t.Errorf("answer %+v, err %v, requests %q", resp, err, bodies)
	}
}

func TestNeedsAKey(t *testing.T) {
	t.Parallel()
	refuse := httpclient.New(httpclient.WithTransport(roundTrip(func(r *http.Request) (*http.Response, error) {
		t.Errorf("called %s without a key", r.URL)
		return nil, io.ErrClosedPipe
	})))
	for protocol, want := range map[string]string{
		config.ProtocolGemini: "K",
		config.ProtocolVertex: "GOOGLE_APPLICATION_CREDENTIALS",
	} {
		client := gemini.NewClient(gemini.Options{Endpoint: stream.Endpoint{Protocol: protocol, BaseURL: "https://x.example", APIKeyEnv: "K", HTTPClient: refuse}})
		if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model}, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", protocol, err)
		}
		if _, err := client.Embed(context.Background(), "gemini-embedding-2", []string{"x"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s embed: err = %v", protocol, err)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
