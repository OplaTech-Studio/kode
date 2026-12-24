package responses_test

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
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/responses"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

const (
	protocol = config.ProtocolResponses
	testKey  = "sk-unit-test-0123456789"
)

// newClient talks to handler at the path /gw/v1 of a server.
func newClient(t *testing.T, opts responses.Options, handler http.HandlerFunc) *responses.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	opts.Protocol, opts.BaseURL, opts.RetryBaseDelay = protocol, srv.URL+"/gw/v1/", time.Millisecond
	if opts.SubscriptionToken == nil {
		opts.APIKey = config.NewSecret(testKey)
	}
	return responses.NewClient(opts)
}

func writeStream(w http.ResponseWriter, answer string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	_, _ = io.WriteString(w, answer)
}

func userSays(text string) llm.ChatRequest {
	return llm.ChatRequest{Model: "gpt-6.2-sol", Messages: []llm.Message{{Role: llm.RoleUser, Content: text}}}
}

// recorder answers every request with OK and keeps the bodies.
type recorder struct {
	bodies []string
	refuse func(body string) string // the error body of a refusal, or ""
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	data, _ := io.ReadAll(req.Body)
	r.bodies = append(r.bodies, string(data))
	if r.refuse != nil {
		if refusal := r.refuse(string(data)); refusal != "" {
			http.Error(w, refusal, http.StatusBadRequest)
			return
		}
	}
	writeStream(w, sse(`{"type":"response.output_text.delta","delta":"ok"}`, completed))
}

func (r *recorder) last() string { return r.bodies[len(r.bodies)-1] }

// The items are in the form of the examples in api/docs/guides/reasoning,
// "phase" and api/docs/guides/function-calling.
const stateItems = `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"a \u003c b"}],"encrypted_content":"gAAAAABpM0Yj-..."},` +
	`{"id":"msg_1","type":"message","status":"completed","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"I look.","annotations":[],"logprobs":[]}]},` +
	`{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"a.go\"}"}`

func stateMessage() llm.Message {
	return llm.Message{
		Role: llm.RoleAssistant, Content: "I look.", ReasoningContent: "a < b",
		ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":"a.go"}`}},
		State:     &llm.ProviderState{Protocol: protocol, Model: "gpt-6.2-sol", Data: []byte("[" + stateItems + "]")},
	}
}

func history() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleSystem, Content: "You are kode."},
		{Role: llm.RoleUser, Content: "look [Image #1]", Images: []llm.Image{{MediaType: "image/png", Data: []byte("\x89PNG")}, {MediaType: "image/webp", Data: []byte("RIFF")}}},
		stateMessage(),
		{Role: llm.RoleTool, ToolCallID: "call_1", Content: "package a"},
		{
			Role: llm.RoleAssistant, Content: "Xin chào", ReasoningContent: "thought of another protocol",
			ToolCalls: []llm.ToolCall{{ID: "toolu_1", Name: "glob", Arguments: `{"pattern":"*"}`}, {ID: strings.Repeat("x", 65), Name: "shell", Arguments: `{"command":`}},
			State:     &llm.ProviderState{Protocol: config.ProtocolAnthropic, Model: "gpt-6.2-sol", Data: []byte(`[{"signature":"secret"}]`)},
		},
		{Role: llm.RoleTool, ToolCallID: "toolu_1", Content: "a.go"},
		{Role: llm.RoleTool, ToolCallID: strings.Repeat("x", 65), IsError: true},
		{Role: llm.RoleAssistant},
		{Role: llm.RoleUser, Content: "next"},
	}
}

const (
	wireHead = `{"type":"message","role":"user","content":[{"type":"input_text","text":"look [Image #1]"},` +
		`{"type":"input_image","image_url":"data:image/png;base64,iVBORw==","detail":"auto"},{"type":"input_image","image_url":"data:image/webp;base64,UklGRg==","detail":"auto"}]},`
	longID = "9537c5fdf120482f7d58d25e9ed583f52c02b4e304ea814db1633ad565aed7e9" // sha256 of 65 x
)

func wireHistory(namespace string) string {
	return wireHead + stateItems + `,` +
		`{"type":"function_call_output","call_id":"call_1","output":"package a"},` +
		`{"type":"message","role":"assistant","content":"Xin chào"},` +
		`{"type":"function_call","call_id":"toolu_1",` + namespace + `"name":"glob","arguments":"{\"pattern\":\"*\"}"},` +
		`{"type":"function_call","call_id":"` + longID + `",` + namespace + `"name":"shell","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"toolu_1","output":"a.go"},` +
		`{"type":"function_call_output","call_id":"` + longID + `","output":"failed"},` +
		`{"type":"message","role":"user","content":"next"}]}`
}

func fullRequest() llm.ChatRequest {
	return llm.ChatRequest{
		Model: "gpt-6.2-sol", Messages: history(),
		Tools: []llm.ToolSpec{
			{Name: "glob", Description: "Find files"},
			{Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
		},
		Temperature: new(0.2), MaxTokens: 5, ReasoningEffort: "high", ResponseSchema: json.RawMessage(`{"type":"object"}`),
	}
}

const wireFunctions = `{"type":"function","name":"glob","description":"Find files","parameters":{"type":"object","properties":{}},"strict":false},` +
	`{"type":"function","name":"read_file","description":"Read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]},"strict":false}`

func TestRequestBytes(t *testing.T) {
	t.Parallel()
	const options = `{"model":"gpt-6.2-sol","stream":true,"store":false,"include":["reasoning.encrypted_content"],"reasoning":{"effort":"high","summary":"auto"},` +
		`"text":{"format":{"type":"json_schema","name":"answer","schema":{"type":"object"}}},`
	for _, tc := range []struct {
		name string
		opts responses.Options
		want string
	}{
		{"plain", responses.Options{}, options + `"temperature":0.2,"max_output_tokens":25016,"tools":[` + wireFunctions + `],"input":[` +
			`{"type":"message","role":"developer","content":"You are kode."},` + wireHistory("")},
		{"cache breakpoint", responses.Options{CacheMode: llm.CacheModeEphemeralBlocks}, options + `"temperature":0.2,"max_output_tokens":25016,"tools":[` + wireFunctions + `],"input":[` +
			`{"type":"message","role":"developer","content":[{"type":"input_text","text":"You are kode.","prompt_cache_breakpoint":{"mode":"explicit"}}]},` + wireHistory("")},
		{"subscription", responses.Options{SubscriptionToken: fixedToken}, options +
			`"tools":[{"type":"namespace","name":"kode","description":"The tools of kode, a coding agent.","tools":[` + wireFunctions + `]}],"input":[` +
			`{"type":"message","role":"developer","content":"You are kode."},` + wireHistory(`"namespace":"kode",`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := &recorder{}
			client := newClient(t, tc.opts, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.String() != "/gw/v1/responses" || r.Header.Get("Authorization") != "Bearer "+testKey {
					t.Errorf("%s %s with %v", r.Method, r.URL, r.Header)
				}
				rec.ServeHTTP(w, r)
			})
			if _, err := client.StreamChat(context.Background(), fullRequest(), nil); err != nil {
				t.Fatal(err)
			}
			if rec.last() != tc.want {
				t.Errorf("request:\n%s\nwant:\n%s", rec.last(), tc.want)
			}
		})
	}
}

// The cache of a provider goes by the prefix, so what was sent once must stay.
func TestAStepOnlyAppends(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]responses.Options{
		"plain": {}, "breakpoint": {CacheMode: llm.CacheModeEphemeralBlocks}, "subscription": {SubscriptionToken: fixedToken},
	} {
		rec := &recorder{}
		client := newClient(t, opts, rec.ServeHTTP)
		req := fullRequest()
		all := req.Messages
		var before string
		for n := range all {
			req.Messages = all[:n+1]
			if _, err := client.StreamChat(context.Background(), req, nil); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(rec.last(), strings.TrimSuffix(before, "]}")) {
				t.Errorf("%s: step %d changed what step %d sent:\n%s\n%s", name, n+1, n, rec.last(), before)
			}
			before = rec.last()
		}
	}
}

// The message is the one that OpenAI answers with (docs.litellm.ai/blog/
// responses-api-encrypted-content-incident), the code is in
// api/docs/guides/error-codes.
const foreignState = `{"error":{"message":"The encrypted content for item rs_1 could not be verified. Reason: Encrypted content organization_id did not match the target organization.","type":"invalid_request_error","param":null,"code":"invalid_encrypted_content"}}`

func TestRefusedStateIsLeftOutFromThenOn(t *testing.T) {
	t.Parallel()
	rec := &recorder{refuse: func(body string) string {
		if strings.Contains(body, "gAAAAABpM0Yj") {
			return foreignState
		}
		return ""
	}}
	client := newClient(t, responses.Options{}, rec.ServeHTTP)
	req := fullRequest()
	req.ResponseSchema = nil
	if resp, err := client.StreamChat(context.Background(), req, nil); err != nil || resp.Message.Content != "ok" {
		t.Fatalf("content = %q, err = %v", resp.Message.Content, err)
	}
	without := strings.Replace(wireHistory(""), stateItems, `{"type":"message","role":"assistant","content":"I look."},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"a.go\"}"}`, 1)
	if len(rec.bodies) != 2 || !strings.HasSuffix(rec.last(), without) {
		t.Fatalf("%d requests, the last:\n%s", len(rec.bodies), rec.last())
	}

	fresh := stateMessage()
	fresh.State.Data = []byte(strings.Replace(string(fresh.State.Data), "gAAAAABpM0Yj", "gAAAAAfresh", 1))
	req.Messages = append(req.Messages, fresh)
	if _, err := client.StreamChat(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if len(rec.bodies) != 3 || !strings.Contains(rec.last(), "gAAAAAfresh") {
		t.Errorf("%d requests, the last:\n%s", len(rec.bodies), rec.last())
	}
}

func TestOtherRefusalsKeepTheState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		requests   int
	}{
		{"not about the state", `{"error":{"message":"Invalid schema for function 'x'","param":"tools[0].parameters","code":"invalid_function_parameters"}}`, 2},
		{"too long", `{"error":{"message":"Your input exceeds the context window of this model.","param":"input","code":"context_length_exceeded"}}`, 1},
		{"policy", `{"error":{"message":"Invalid prompt: your prompt was flagged","param":null,"code":"invalid_prompt"}}`, 1},
		{"too long, in words like a refused extra", `{"error":{"message":"Your messages include too many tokens","param":null,"code":"context_length_exceeded"}}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			refusal := tc.body
			rec := &recorder{refuse: func(string) string { return refusal }}
			client := newClient(t, responses.Options{}, rec.ServeHTTP)
			req := llm.ChatRequest{Model: "gpt-6.2-sol", Messages: []llm.Message{stateMessage()}}
			if _, err := client.StreamChat(context.Background(), req, nil); err == nil || len(rec.bodies) != tc.requests {
				t.Fatalf("%d requests, err = %v", len(rec.bodies), err)
			}
			refusal = ""
			if _, err := client.StreamChat(context.Background(), req, nil); err != nil || !strings.Contains(rec.last(), stateItems) {
				t.Errorf("err = %v, request:\n%s", err, rec.last())
			}
		})
	}
}

// Nothing would change in a second request.
func TestRefusalWithoutAStateIsNotRepeated(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]llm.ProviderState{
		"another protocol": {Protocol: config.ProtocolAnthropic, Model: "gpt-6.2-sol"},
		"another model":    {Protocol: protocol, Model: "gpt-6-luna"},
	} {
		rec := &recorder{refuse: func(string) string { return `{"error":{"message":"no","param":"input","code":"invalid_value"}}` }}
		m := stateMessage()
		state.Data = m.State.Data
		m.State = &state
		if _, err := newClient(t, responses.Options{}, rec.ServeHTTP).StreamChat(context.Background(), llm.ChatRequest{Model: "gpt-6.2-sol", Messages: []llm.Message{m}}, nil); err == nil || len(rec.bodies) != 1 {
			t.Errorf("%s: %d requests, err = %v", name, len(rec.bodies), err)
		}
	}
}

// The refusal can also come as the first event of a stream.
func TestStateRefusedInTheStream(t *testing.T) {
	t.Parallel()
	calls := 0
	client := newClient(t, responses.Options{}, func(w http.ResponseWriter, _ *http.Request) {
		if calls++; calls == 1 {
			writeStream(w, sse(`{"type":"error","code":"invalid_encrypted_content","message":"The encrypted content could not be verified.","param":null,"sequence_number":1}`))
			return
		}
		writeStream(w, sse(completed))
	})
	if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "gpt-6.2-sol", Messages: []llm.Message{stateMessage()}}, nil); err != nil || calls != 2 {
		t.Errorf("%d requests, err = %v", calls, err)
	}
}

func TestExtrasAreAskedForUntilRefused(t *testing.T) {
	t.Parallel()
	for name, refusal := range map[string]string{
		"no reasoning":     `{"error":{"message":"Unsupported parameter: 'reasoning.summary' is not supported with this model.","type":"invalid_request_error","param":"reasoning.summary","code":"unsupported_parameter"}}`,
		"not verified":     `{"error":{"message":"Your organization must be verified to generate reasoning summaries.","type":"invalid_request_error","param":"reasoning.summary","code":"unsupported_value"}}`,
		"not encrypted":    `{"error":{"message":"Encrypted content is not supported with this model.","type":"invalid_request_error","param":"include","code":null}}`,
		"only the message": `{"detail":"unknown field include"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := &recorder{refuse: func(body string) string {
				if strings.Contains(body, `"summary":"auto"`) || strings.Contains(body, `"include"`) {
					return refusal
				}
				return ""
			}}
			client := newClient(t, responses.Options{}, rec.ServeHTTP)
			for range 2 {
				if _, err := client.StreamChat(context.Background(), userSays("hi"), nil); err != nil {
					t.Fatal(err)
				}
			}
			if len(rec.bodies) != 3 || rec.last() != `{"model":"gpt-6.2-sol","stream":true,"store":false,"input":[{"type":"message","role":"user","content":"hi"}]}` {
				t.Errorf("%d requests, the last %s", len(rec.bodies), rec.last())
			}
		})
	}
}

// A refusal that only sounds like one of an extra must not turn it off.
func TestExtrasStayWhenTheyWereNotTheReason(t *testing.T) {
	t.Parallel()
	refusal := `{"error":{"message":"The request must include a user message","param":null,"code":"invalid_value"}}`
	rec := &recorder{refuse: func(string) string { return refusal }}
	client := newClient(t, responses.Options{}, rec.ServeHTTP)
	if _, err := client.StreamChat(context.Background(), userSays("hi"), nil); err == nil || len(rec.bodies) != 2 {
		t.Fatalf("%d requests, err = %v", len(rec.bodies), err)
	}
	refusal = ""
	if _, err := client.StreamChat(context.Background(), userSays("hi"), nil); err != nil || !strings.Contains(rec.last(), `"summary":"auto"`) {
		t.Errorf("err = %v, request: %s", err, rec.last())
	}
}

func TestOverloadIsRetriedAndRefusalsAreShown(t *testing.T) {
	t.Parallel()
	calls := 0
	client := newClient(t, responses.Options{}, func(w http.ResponseWriter, r *http.Request) {
		switch calls++; calls {
		case 1:
			http.Error(w, `{"error":{"message":"The model is overloaded","type":"service_unavailable_error","param":null,"code":"server_is_overloaded"}}`, http.StatusServiceUnavailable)
		case 2:
			writeStream(w, sse(`{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"slow"}}}`))
		case 3:
			writeStream(w, sse(completed))
		default:
			http.Error(w, `{"error":{"message":"No model for `+r.Header.Get("Authorization")+`","type":"invalid_request_error","param":"model","code":"model_not_found"}}`, http.StatusNotFound)
		}
	})
	core, logs := observer.New(zap.DebugLevel)
	ctx := logging.WithLogger(context.Background(), zap.New(core))
	if _, err := client.StreamChat(ctx, userSays("hi"), nil); err != nil || calls != 3 {
		t.Fatalf("%d requests, err = %v", calls, err)
	}
	_, err := client.StreamChat(ctx, userSays("hi"), nil)
	api, ok := errors.AsType[*llm.APIError](err)
	if !ok || err.Error() != "API 404: No model for Bearer [REDACTED]" || !api.ModelUnavailable || calls != 4 {
		t.Errorf("%d requests, err = %v", calls, err)
	}
	if entries := logs.All(); len(entries) != 1 || strings.Contains(fmt.Sprint(entries[0].ContextMap()), testKey) {
		t.Errorf("log = %v", entries)
	}
}

func fixedToken(context.Context, string) (config.Secret, error) {
	return config.NewSecret(testKey), nil
}

// planServer refuses what a ChatGPT plan refuses according to
// siwc/token-sharing-open-source/preview-limitations.
func planServer(t *testing.T, answer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		for _, field := range []string{
			"background", "conversation", "max_output_tokens", "max_tool_calls", "metadata", "moderation", "multi_agent", "prompt", "prompt_cache_retention",
			"safety_identifier", "temperature", "top_logprobs", "top_p", "truncation", "user", "previous_response_id",
		} {
			if body[field] != nil {
				http.Error(w, `{"error":{"code":"subscription_sharing_unsupported_capability","param":"`+field+`","message":"unsupported"}}`, http.StatusBadRequest)
				return
			}
		}
		var tools []struct{ Type string }
		var input []struct{ Role string }
		if json.Unmarshal(body["tools"], &tools) != nil || json.Unmarshal(body["input"], &input) != nil ||
			slices.Contains(tools, struct{ Type string }{"function"}) || slices.Contains(input, struct{ Role string }{"system"}) ||
			string(body["store"]) != "false" || string(body["stream"]) != "true" {
			http.Error(w, `{"detail":"refused"}`, http.StatusBadRequest)
			return
		}
		writeStream(w, answer)
	}
}

func TestSubscription(t *testing.T) {
	t.Parallel()
	// The call is the one in api/docs/guides/tools-tool-search.
	const documentedCall = `{"type":"function_call","name":"list_open_orders","namespace":"crm","call_id":"call_abc123","arguments":"{\"customer_id\":\"CUST-12345\"}"}`
	plan := planServer(t, sse(`{"type":"response.output_item.done","output_index":0,"item":`+documentedCall+`}`, completed))
	var tokens []string
	asked := 0
	client := newClient(t, responses.Options{SubscriptionToken: func(context.Context, string) (config.Secret, error) {
		asked++
		return config.NewSecret(fmt.Sprintf("access-token-%d", asked)), nil
	}}, func(w http.ResponseWriter, r *http.Request) {
		tokens = append(tokens, r.Header.Get("Authorization"))
		if len(tokens) == 1 {
			http.Error(w, `{"detail":"try again"}`, http.StatusServiceUnavailable)
			return
		}
		plan(w, r)
	})
	req := fullRequest()
	resp, err := client.StreamChat(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.Message.ToolCalls, []llm.ToolCall{{ID: "call_abc123", Name: "list_open_orders", Arguments: `{"customer_id":"CUST-12345"}`}}) ||
		string(resp.Message.State.Data) != "["+documentedCall+"]" {
		t.Errorf("message = %+v", resp.Message)
	}
	if len(tokens) != 2 || tokens[0] == tokens[1] || !strings.HasPrefix(tokens[1], "Bearer access-token-") {
		t.Errorf("tokens = %q", tokens)
	}
}

func TestSubscriptionTokenThatIsRefusedIsRenewedOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		good string // the token that the server takes
		want []string
	}{
		"the new one is good": {"Bearer renewed", []string{"Bearer saved", "Bearer renewed"}},
		"neither is":          {"", []string{"Bearer saved", "Bearer renewed"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan := planServer(t, sse(completed))
			saved, sent := "saved", []string(nil)
			client := newClient(t, responses.Options{SubscriptionToken: func(_ context.Context, refused string) (config.Secret, error) {
				if refused == saved {
					saved = "renewed"
				}
				return config.NewSecret(saved), nil
			}}, func(w http.ResponseWriter, r *http.Request) {
				sent = append(sent, r.Header.Get("Authorization"))
				if sent[len(sent)-1] != tc.good {
					http.Error(w, `{"error":{"code":"token_expired","message":"expired"}}`, http.StatusUnauthorized)
					return
				}
				plan(w, r)
			})
			_, err := client.StreamChat(context.Background(), fullRequest(), nil)
			if (err == nil) != (tc.good != "") || !slices.Equal(sent, tc.want) {
				t.Errorf("err = %v, sent %q", err, sent)
			}
		})
	}
}

func TestSubscriptionTokenIsInNoError(t *testing.T) {
	t.Parallel()
	asked := 0
	client := newClient(t, responses.Options{SubscriptionToken: func(context.Context, string) (config.Secret, error) {
		asked++
		return config.NewSecret(fmt.Sprintf("access-token-%d", asked)), nil
	}}, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"detail":"bad token `+r.Header.Get("Authorization")+`"}`, http.StatusUnauthorized)
	})
	if _, err := client.StreamChat(context.Background(), userSays("hi"), nil); err == nil || err.Error() != "API 401: bad token Bearer [REDACTED]" {
		t.Errorf("err = %v", err)
	}

	signedOut := errors.New("sign in again")
	client = newClient(t, responses.Options{SubscriptionToken: func(context.Context, string) (config.Secret, error) { return config.Secret{}, signedOut }},
		func(_ http.ResponseWriter, r *http.Request) { t.Errorf("sent %s", r.URL) })
	if _, err := client.StreamChat(context.Background(), userSays("hi"), nil); !errors.Is(err, signedOut) {
		t.Errorf("chat: %v", err)
	}
	if _, err := client.ListModels(context.Background()); !errors.Is(err, signedOut) {
		t.Errorf("models: %v", err)
	}
}

func TestModelsAndEmbeddings(t *testing.T) {
	t.Parallel()
	serve := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Errorf("headers = %v", r.Header)
		}
		switch r.URL.Path {
		case "/gw/v1/models": // the lists of api/reference/resources/models/methods/list and siwc/token-sharing-open-source/models-and-inference
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-6.3-astra","object":"model"}],
				"models":[{"slug":"gpt-6.2-sol","visibility":"list","display_name":"GPT-6.2 Sol"},{"slug":"hidden","visibility":"hide"},{"slug":"a model","visibility":"list"},{"slug":"gpt-6-luna","visibility":"list"}]}`)
		case "/gw/v1/embeddings":
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":3}}`)
		default:
			http.NotFound(w, r)
		}
	}
	for _, tc := range []struct {
		opts responses.Options
		want []string
	}{
		{responses.Options{}, []string{"gpt-6.3-astra"}},
		{responses.Options{SubscriptionToken: fixedToken}, []string{"gpt-6.2-sol", "gpt-6-luna"}},
	} {
		models, err := newClient(t, tc.opts, serve).ListModels(context.Background())
		var ids []string
		for _, m := range models {
			ids = append(ids, m.ID)
		}
		if err != nil || !slices.Equal(ids, tc.want) {
			t.Errorf("models = %q, err = %v, want %q", ids, err, tc.want)
		}
	}
	vecs, usage, err := newClient(t, responses.Options{}, serve).EmbedWithUsage(context.Background(), "text-embedding-3-small", []string{"a"})
	if err != nil || len(vecs) != 1 || usage.InputTokens != 3 {
		t.Errorf("vectors = %v, usage = %+v, err = %v", vecs, usage, err)
	}
}
