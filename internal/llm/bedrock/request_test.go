package bedrock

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
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

const (
	testKey = "bedrock-api-key-0123456789"
	opus    = "us.anthropic.claude-opus-5-6"
	sonnet4 = "anthropic.claude-sonnet-4-5-20250929-v1:0"
	nova    = "us.amazon.nova-2-lite-v1:0"
)

// newTestClient returns a client of handler that signs with testCredentials,
// unless change says otherwise.
func newTestClient(t *testing.T, handler http.HandlerFunc, change func(*Options)) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	opts := Options{
		Endpoint: stream.Endpoint{Protocol: config.ProtocolBedrock, BaseURL: srv.URL, RetryBaseDelay: time.Millisecond},
		AWS:      testCredentials, Region: "us-east-1",
		Now: func() time.Time { return signingTime },
	}
	if change != nil {
		change(&opts)
	}
	return NewClient(opts)
}

func respond(w http.ResponseWriter, frames ...[]byte) {
	w.Header().Set("Content-Type", eventStreamType)
	for _, f := range frames {
		_, _ = w.Write(f)
	}
}

// ok is a whole answer.
var ok = [][]byte{event("messageStop", `{"stopReason":"end_turn"}`), event("metadata", `{"usage":{"inputTokens":1,"outputTokens":1}}`)}

// requestOf returns the body the client sends for req.
func requestOf(t *testing.T, req llm.ChatRequest, change func(*Options)) string {
	t.Helper()
	var body []byte
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		respond(w, ok...)
	}, change)
	if _, err := client.StreamChat(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func ephemeral(o *Options) { o.CacheMode = llm.CacheModeEphemeralBlocks }

func sameJSON(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%v in %s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%v in %s", err, want)
	}
	gotJSON, _ := json.Marshal(g)
	wantJSON, _ := json.Marshal(w)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("got  %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestHistoryBecomesAConversation(t *testing.T) {
	t.Parallel()
	req := llm.ChatRequest{
		Model: "amazon.titan-text", // a model without settings of its own
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "Be brief."},
			{Role: llm.RoleUser, Content: "Look at [Image #1]", Images: []llm.Image{{MediaType: "image/png", Data: []byte("png")}}},
			{Role: llm.RoleAssistant, Content: "Two files.", ReasoningContent: "never sent without a signature", ToolCalls: []llm.ToolCall{
				{ID: "a", Name: "read_file", Arguments: `{"path":"a.go"}`},
				{ID: "functions.read:1", Name: "functions.read file", Arguments: `{"path":"b.go`}, // cut off, from another protocol
			}},
			{Role: llm.RoleTool, ToolCallID: "a", Content: "package a"},
			{Role: llm.RoleTool, ToolCallID: "functions.read:1", Content: " ", IsError: true},
			{Role: llm.RoleUser, Content: "go on"},
			{Role: llm.RoleAssistant, Content: " \n"}, // no block with text, so no message
			{Role: llm.RoleUser, Content: "please"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: strings.Repeat("x", 65), Name: "stop", Arguments: "{}"}}},
			{Role: llm.RoleTool, ToolCallID: strings.Repeat("x", 65), Content: "done"},
		},
	}
	got := requestOf(t, req, nil)
	var parsed struct{ Messages []message }
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatal(err)
	}
	mapped, long := parsed.Messages[1].Content[2].ToolUse.ID, parsed.Messages[3].Content[0].ToolUse.ID
	for _, id := range []string{mapped, long} {
		if len(id) > 64 || strings.ContainsAny(id, ".:") || mapped == long {
			t.Errorf("tool use IDs %q and %q", mapped, long)
		}
	}
	sameJSON(t, got, `{
		"system": [{"text": "Be brief."}],
		"messages": [
			{"role": "user", "content": [{"text": "Look at [Image #1]"}, {"image": {"format": "png", "source": {"bytes": "cG5n"}}}]},
			{"role": "assistant", "content": [
				{"text": "Two files."},
				{"toolUse": {"toolUseId": "a", "name": "read_file", "input": {"path": "a.go"}}},
				{"toolUse": {"toolUseId": "`+mapped+`", "name": "functions_read_file", "input": {}}}
			]},
			{"role": "user", "content": [
				{"toolResult": {"toolUseId": "a", "content": [{"text": "package a"}]}},
				{"toolResult": {"toolUseId": "`+mapped+`", "content": [{"text": "(no output)"}]}},
				{"text": "go on"},
				{"text": "please"}
			]},
			{"role": "assistant", "content": [{"toolUse": {"toolUseId": "`+long+`", "name": "stop", "input": {}}}]},
			{"role": "user", "content": [{"toolResult": {"toolUseId": "`+long+`", "content": [{"text": "done"}]}}]}
		]
	}`)
}

func TestTheErrorFlagGoesToTheModelsThatTakeIt(t *testing.T) {
	t.Parallel()
	for model, want := range map[string]int{opus: 1, nova: 1, "zai.glm-5.4": 0} {
		body := requestOf(t, llm.ChatRequest{Model: model, Messages: []llm.Message{
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "a", Name: "x"}, {ID: "b", Name: "x"}}},
			{Role: llm.RoleTool, ToolCallID: "a", Content: "failed", IsError: true},
			{Role: llm.RoleTool, ToolCallID: "b", Content: "fine"},
		}}, nil)
		if got := strings.Count(body, `"status":"error"`); got != want || strings.Contains(body, "success") {
			t.Errorf("%s: %d error flags, want %d: %s", model, got, want, body)
		}
	}
}

func TestTools(t *testing.T) {
	t.Parallel()
	schema := `{"type":"object","properties":{"p":{"type":"string","description":"a < b"}},"required":["p"],"additionalProperties":false,"$schema":"x"}`
	tools := []llm.ToolSpec{{Name: "read_file", Description: "Reads.", Parameters: json.RawMessage(schema)}, {Name: "bare"}}
	for model, want := range map[string]string{
		opus: schema,
		// https://docs.aws.amazon.com/nova/latest/userguide/tool-use-definition.html:
		// only these three are supported at the top level.
		nova: `{"type":"object","properties":{"p":{"type":"string","description":"a < b"}},"required":["p"]}`,
	} {
		var got struct{ ToolConfig json.RawMessage }
		if err := json.Unmarshal([]byte(requestOf(t, llm.ChatRequest{Model: model, Tools: tools}, nil)), &got); err != nil {
			t.Fatal(err)
		}
		sameJSON(t, string(got.ToolConfig), `{"tools": [
			{"toolSpec": {"name": "read_file", "description": "Reads.", "inputSchema": {"json": `+want+`}}},
			{"toolSpec": {"name": "bare", "inputSchema": {"json": {"type": "object"}}}}
		]}`)
	}
}

func TestSettingsOfEachFamily(t *testing.T) {
	t.Parallel()
	half := 0.5
	const thinking = `"thinking":{"type":"adaptive","display":"summarized"}`
	for _, tc := range []struct {
		name, model, effort string
		maxTokens           int
		temperature         *float64
		want                string
	}{
		{"Claude thinks unless told", opus, "", 0, nil, `"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{` + thinking + `}`},
		{"Claude 5 takes no temperature", "global.anthropic.claude-sonnet-5", "minimal", 4096, &half, `"inferenceConfig":{"maxTokens":20096},"additionalModelRequestFields":{` + thinking + `,"output_config":{"effort":"low"}}`},
		{"in the ARN of a profile", "arn:aws:bedrock:us-east-1:111122223333:inference-profile/us.anthropic.claude-haiku-5-5", "high", 0, nil, `"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{` + thinking + `,"output_config":{"effort":"high"}}`},
		{"Claude 4.6 without an effort", "anthropic.claude-opus-4-6-v1", "", 0, &half, `"inferenceConfig":{"maxTokens":32000,"temperature":0.5}`},
		{"Claude 4.6 with one", "anthropic.claude-opus-4-6-v1", "medium", 0, &half, `"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{` + thinking + `,"output_config":{"effort":"medium"}}`},
		{"Claude 4.6 caps xhigh at high", "us.anthropic.claude-sonnet-4-6-v1:0", "xhigh", 0, nil, `"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{` + thinking + `,"output_config":{"effort":"high"}}`},
		{"Claude 4.6 takes max", "anthropic.claude-opus-4-6-v1", "max", 0, nil, `"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{` + thinking + `,"output_config":{"effort":"max"}}`},
		{"Claude 4.7 takes xhigh", "anthropic.claude-opus-4-7", "xhigh", 0, nil, `"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{` + thinking + `,"output_config":{"effort":"xhigh"}}`},
		{"Claude 4.7 takes no temperature", "anthropic.claude-opus-4-7", "", 0, &half, `"inferenceConfig":{"maxTokens":32000}`},
		{"a date is no version", "anthropic.claude-sonnet-4-20250514-v1:0", "high", 0, nil, `"inferenceConfig":{"maxTokens":32000}`},
		{"Claude 4.5 has no effort", sonnet4, "high", 100, &half, `"inferenceConfig":{"maxTokens":100,"temperature":0.5}`},
		{"Claude 3", "anthropic.claude-3-haiku-20240307-v1:0", "high", 0, nil, ``},
		{"Nova 2", nova, "minimal", 100, &half, `"inferenceConfig":{"maxTokens":16100,"temperature":0.5},"additionalModelRequestFields":{"reasoningConfig":{"type":"enabled","maxReasoningEffort":"low"}}`},
		{"Nova 2 at high refuses limits", nova, "high", 100, &half, `"additionalModelRequestFields":{"reasoningConfig":{"type":"enabled","maxReasoningEffort":"high"}}`},
		{"Nova 2 without", nova, "", 0, nil, ``},
		{"Nova 1", "amazon.nova-pro-v1:0", "high", 0, nil, ``},
		{"gpt-oss", "openai.gpt-oss-120b-1:0", "medium", 0, &half, `"inferenceConfig":{"temperature":0.5},"additionalModelRequestFields":{"reasoning_effort":"medium"}`},
		{"GLM", "zai.glm-5.4", "high", 0, nil, `"additionalModelRequestFields":{"reasoning_effort":"high"}`},
		{"GLM knows nothing above high", "zai.glm-5.4", "max", 0, nil, `"additionalModelRequestFields":{"reasoning_effort":"high"}`},
		{"Claude at its most", "anthropic.claude-opus-4-7", "max", 0, nil, `"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{` + thinking + `,"output_config":{"effort":"max"}}`},
		{"a hidden family", "arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/abc", "high", 0, nil, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := requestOf(t, llm.ChatRequest{Model: tc.model, ReasoningEffort: tc.effort, MaxTokens: tc.maxTokens, Temperature: tc.temperature, Messages: []llm.Message{{Role: llm.RoleUser, Content: "q"}}}, nil)
			want := `{"messages":[{"role":"user","content":[{"text":"q"}]}]`
			if tc.want != "" {
				want += "," + tc.want
			}
			sameJSON(t, got, want+"}")
		})
	}
}

// One picture too large would fail every request of the session.
func TestAPictureAboveTheLimitIsLeftOut(t *testing.T) {
	t.Parallel()
	picture := func(size int) llm.Image { return llm.Image{MediaType: "image/png", Data: make([]byte, size)} }
	got := requestOf(t, llm.ChatRequest{Model: "m", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: "Look", Images: []llm.Image{picture(maxImageBytes), picture(maxImageBytes + 1)}},
	}}, nil)
	var parsed struct{ Messages []message }
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatal(err)
	}
	blocks := parsed.Messages[0].Content
	if len(blocks) != 3 || blocks[1].Image == nil || blocks[2].Image != nil || !strings.Contains(blocks[2].Text, "left out") {
		t.Errorf("%d blocks, the last one %q", len(blocks), blocks[len(blocks)-1].Text)
	}
}

func TestResponseSchema(t *testing.T) {
	t.Parallel()
	schema := `{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}`
	open := strings.Replace(schema, `,"additionalProperties":false`, "", 1) // Bedrock refuses it
	got := requestOf(t, llm.ChatRequest{Model: "m", ResponseSchema: json.RawMessage(open)}, nil)
	quoted, _ := json.Marshal(schema)
	sameJSON(t, got, `{"messages":[],"outputConfig":{"textFormat":{"type":"json_schema","structure":{"jsonSchema":{"name":"answer","schema":`+string(quoted)+`}}}}}`)
}

// The places are those of the table in
// https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html.
func TestCachePoints(t *testing.T) {
	t.Parallel()
	const point = `{"cachePoint":{"type":"default"}}`
	req := llm.ChatRequest{
		Tools: []llm.ToolSpec{{Name: "t"}},
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "S"},
			{Role: llm.RoleUser, Content: "1"}, {Role: llm.RoleAssistant, Content: "2"},
			{Role: llm.RoleUser, Content: "3"}, {Role: llm.RoleAssistant, Content: "4"},
			{Role: llm.RoleUser, Content: "5"},
		},
	}
	for model, want := range map[string]struct{ tools, system, messages bool }{
		opus:                 {true, true, true},
		nova:                 {false, true, true},
		"amazon.ergo-1.0":    {true, true, false},
		"openai.gpt-6-sol":   {},
		"moonshotai.kimi-k3": {},
		"arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/abc": {true, true, true},
	} {
		req.Model = model
		got := requestOf(t, req, ephemeral)
		places := map[string]bool{
			`}}},` + point + `]}`:             want.tools,
			`"system":[{"text":"S"},` + point: want.system,
			`{"text":"3"},` + point:           want.messages,
			`{"text":"5"},` + point:           want.messages,
		}
		for place, wanted := range places {
			if strings.Contains(got, place) != wanted {
				t.Errorf("%s: %s is there: %v, want %v\n%s", model, place, !wanted, wanted, got)
			}
		}
		if n := strings.Count(got, point); n > 4 {
			t.Errorf("%s: %d cache points, more than Bedrock allows", model, n)
		}
		if strings.Contains(requestOf(t, req, nil), "cachePoint") {
			t.Errorf("%s: a cache point that nobody asked for", model)
		}
	}
}

// The prompt cache matches bytes, so what one step sent must open the request
// of the next one. A cache point is a mark between the blocks, not a part of
// them.
func TestTheNextStepRepeatsTheRequestBeforeIt(t *testing.T) {
	t.Parallel()
	state := func(data string) *llm.ProviderState {
		return &llm.ProviderState{Protocol: config.ProtocolBedrock, Model: opus, Data: []byte(data)}
	}
	history := []llm.Message{
		{Role: llm.RoleSystem, Content: "S"},
		{Role: llm.RoleUser, Content: "do it"},
		{Role: llm.RoleAssistant, Content: "ok", ToolCalls: []llm.ToolCall{{ID: "a", Name: "t", Arguments: `{"b":1,"a":2}`}},
			State: state(`{"parts":[{"reasoning":{"reasoningText":{"text":"hm","signature":"s1"}}},{"text":2},{"tool":true}]}`)},
		{Role: llm.RoleTool, ToolCallID: "a", Content: "r1"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "b", Name: "t", Arguments: `{}`}, {ID: "c", Name: "t", Arguments: `{}`}},
			State: state(`{"parts":[{"reasoning":{"redactedContent":"AAEC"}},{"tool":true},{"tool":true}]}`)},
		{Role: llm.RoleTool, ToolCallID: "b", Content: "r2"},
		{Role: llm.RoleTool, ToolCallID: "c", Content: "r3"},
	}
	for _, change := range []func(*Options){nil, ephemeral} {
		body := func(n int) (head, messages string) {
			got := strings.ReplaceAll(requestOf(t, llm.ChatRequest{Model: opus, Tools: []llm.ToolSpec{{Name: "t"}}, Messages: history[:n]}, change), `,{"cachePoint":{"type":"default"}}`, "")
			start := strings.Index(got, `"messages":[`)
			end := strings.LastIndex(got, `],"toolConfig"`)
			if start < 0 || end < 0 {
				t.Fatalf("request: %s", got)
			}
			return got[:start] + got[end:], got[start:end]
		}
		firstHead, first := body(4)
		nextHead, next := body(7)
		if firstHead != nextHead || !strings.HasPrefix(next, first) {
			t.Errorf("first %s %s\nnext  %s %s", firstHead, first, nextHead, next)
		}
	}
}
