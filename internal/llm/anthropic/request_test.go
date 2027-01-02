package anthropic_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// wireBody is a request as the API reads it.
type wireBody struct {
	Model        string          `json:"model"`
	MaxTokens    int             `json:"max_tokens"`
	Stream       bool            `json:"stream"`
	Temperature  *float64        `json:"temperature"`
	Thinking     json.RawMessage `json:"thinking"`
	OutputConfig json.RawMessage `json:"output_config"`
	System       []wirePart      `json:"system"`
	Tools        []wirePart      `json:"tools"`
	Messages     []struct {
		Role    string     `json:"role"`
		Content []wirePart `json:"content"`
	} `json:"messages"`
}

type wirePart = map[string]any

func decode(t *testing.T, body string) wireBody {
	t.Helper()
	var out wireBody
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return out
}

func sameJSON(t *testing.T, name string, got any, want string) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var wantValue, gotValue any
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	_ = json.Unmarshal(raw, &gotValue)
	a, _ := json.Marshal(gotValue)
	b, _ := json.Marshal(wantValue)
	if !bytes.Equal(a, b) {
		t.Errorf("%s:\n got %s\nwant %s", name, a, b)
	}
}

func TestHistoryOnTheWire(t *testing.T) {
	t.Parallel()
	client, sent := answering(t, fixture(t, "text"))
	ask(t, client, llm.ChatRequest{
		Model: opus,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "You are <kode>."},
			{Role: llm.RoleUser, Content: "look [Image #1]", Images: []llm.Image{{MediaType: "image/png", Data: []byte("\x89PNG")}, {MediaType: "image/webp", Data: []byte("RIFF")}}},
			// By another protocol: an ID that the API refuses, a call that was cut
			// short, reasoning and state that are not Claude's.
			{
				Role: llm.RoleAssistant, ReasoningContent: "let me see",
				ToolCalls: []llm.ToolCall{
					{ID: "functions.read:0", Name: "read_file", Arguments: ` {"path":"a.go"} `},
					{ID: "functions.read:1", Name: "read_file", Arguments: `{"path":`},
				},
				State: &llm.ProviderState{Protocol: config.ProtocolResponses, Model: opus, Data: []byte(`{"secret":"state"}`)},
			},
			{Role: llm.RoleTool, ToolCallID: "functions.read:0", Content: "package a"},
			{Role: llm.RoleTool, ToolCallID: "functions.read:1", IsError: true},
			{Role: llm.RoleUser, Content: "wait"},
			// The same ID again, as some providers count from 0 in each answer.
			{Role: llm.RoleAssistant, Content: "Xin chào", ToolCalls: []llm.ToolCall{{ID: "functions.read:0", Name: "read file", Arguments: `{}`}}},
			{Role: llm.RoleTool, ToolCallID: "functions.read:0", Content: " \n"},
			{Role: llm.RoleAssistant},
			{Role: llm.RoleUser, Content: "next"},
			{Role: llm.RoleAssistant, Content: "ok"},
			{Role: llm.RoleUser, Content: "and"},
		},
	})
	got := decode(t, withoutCacheControl(t, (*sent)[0]))
	sameJSON(t, "system", got.System, `[{"type":"text","text":"You are <kode>."}]`)
	sameJSON(t, "messages", got.Messages, `[
		{"role":"user","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw=="}},
			{"type":"image","source":{"type":"base64","media_type":"image/webp","data":"UklGRg=="}},
			{"type":"text","text":"look [Image #1]"}]},
		{"role":"assistant","content":[
			{"type":"tool_use","id":"functions_read_0","name":"read_file","input":{"path":"a.go"}},
			{"type":"tool_use","id":"functions_read_1","name":"read_file","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"functions_read_0","content":"package a"},
			{"type":"tool_result","tool_use_id":"functions_read_1","content":"the tool failed without a message","is_error":true},
			{"type":"text","text":"wait"}]},
		{"role":"assistant","content":[
			{"type":"text","text":"Xin chào"},
			{"type":"tool_use","id":"functions_read_0_2","name":"read_file","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"functions_read_0_2"}]},
		{"role":"user","content":[{"type":"text","text":"next"}]},
		{"role":"assistant","content":[{"type":"text","text":"ok"}]},
		{"role":"user","content":[{"type":"text","text":"and"}]}]`)
	if strings.Contains((*sent)[0], "let me see") || strings.Contains((*sent)[0], "secret") {
		t.Errorf("the reasoning of another provider was sent: %s", (*sent)[0])
	}
}

func TestToolsOnTheWire(t *testing.T) {
	t.Parallel()
	client, sent := answering(t, fixture(t, "text"))
	req := hi(opus)
	req.Tools = []llm.ToolSpec{
		{Name: "glob", Description: "Find files"},
		{Name: "mcp__x__y", Description: "Does it.", Parameters: json.RawMessage(`{"type":"object","properties":{"b":{"oneOf":[{"type":"string"}]},"a":{}},"oneOf":[{"required":["a"]},{"required":["b"]}]}`)},
		{Name: "read_file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`)},
	}
	ask(t, client, req)
	sameJSON(t, "tools", decode(t, withoutCacheControl(t, (*sent)[0])).Tools, `[
		{"name":"glob","description":"Find files","input_schema":{"type":"object"}},
		{"name":"mcp__x__y","description":"Does it.\nIts input must match this JSON Schema too: {\"oneOf\":[{\"required\":[\"a\"]},{\"required\":[\"b\"]}]}",
			"input_schema":{"type":"object","properties":{"b":{"oneOf":[{"type":"string"}]},"a":{}}}},
		{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}}]`)
}

func TestSettingsOfEachModel(t *testing.T) {
	t.Parallel()
	const adaptive = `{"type":"adaptive","display":"summarized"}`
	budget := func(n int) string { return fmt.Sprintf(`{"type":"enabled","budget_tokens":%d}`, n) }
	for _, tc := range []struct {
		model, effort string
		limit         int // that the caller asks for
		maxTokens     int
		thinking      string
		output        string
	}{
		{opus, "", 0, 128_000, adaptive, ""},
		{opus, "minimal", 0, 128_000, adaptive, `{"effort":"low"}`},
		{opus, "high", 0, 128_000, adaptive, `{"effort":"high"}`},
		{"claude-fable-5", "", 4096, 4096 + 16_000, adaptive, ""},
		{"claude-haiku-5-5", "medium", 0, 128_000, adaptive, `{"effort":"medium"}`},
		{"claude-sonnet-6-20270101", "low", 0, 128_000, adaptive, `{"effort":"low"}`},
		{"anthropic/claude-opus-4.8", "", 0, 128_000, "", ""},
		{"claude-opus-4-6", "medium", 0, 128_000, adaptive, `{"effort":"medium"}`},
		{"claude-opus-4-6", "xhigh", 0, 128_000, adaptive, `{"effort":"high"}`},
		{"claude-opus-4-6", "max", 0, 128_000, adaptive, `{"effort":"max"}`},
		{"claude-sonnet-4-6", "xhigh", 0, 128_000, adaptive, `{"effort":"high"}`},
		{"claude-opus-4-7", "xhigh", 0, 128_000, adaptive, `{"effort":"xhigh"}`},
		{"claude-sonnet-4-6", "", 4096, 4096, "", ""},
		{"us.anthropic.claude-haiku-4-5-20251001-v1:0", "", 0, 64_000, "", ""},
		{"claude-haiku-4-5", "minimal", 0, 64_000, budget(1024), ""},
		{"claude-opus-4-5@20251101", "high", 0, 64_000, budget(24_000), ""},
		{"claude-haiku-4-5", "medium", 4096, 4096 + 10_000, budget(10_000), ""},
		{"claude-opus-4-1-20250805", "low", 0, 32_000, budget(4096), ""},
		{"claude-opus-4-20250514", "", 0, 32_000, "", ""},
		{"another-model", "", 0, 32_000, "", ""},
		{"another-model", "high", 20_000, 32_000, adaptive, `{"effort":"high"}`},
	} {
		client, sent := answering(t, fixture(t, "text"))
		temperature := 0.0
		req := hi(tc.model)
		req.ReasoningEffort, req.MaxTokens, req.Temperature = tc.effort, tc.limit, &temperature
		ask(t, client, req)
		got := decode(t, (*sent)[0])
		if got.Model != tc.model || !got.Stream || got.Temperature != nil || got.MaxTokens != tc.maxTokens || string(got.Thinking) != tc.thinking || string(got.OutputConfig) != tc.output {
			t.Errorf("%s with %q and %d: %s", tc.model, tc.effort, tc.limit, (*sent)[0])
		}
	}
}

func TestResponseSchema(t *testing.T) {
	t.Parallel()
	// The properties keep their order, because the answer follows it. One that
	// lists no properties would allow nothing else if it were closed.
	const schema = `{ "type": "object", "properties": {"why": {"type": "string"}, "answer": {"type": "array", "items": {"type": "object", "properties": {"type": {"enum": ["object", "<b>"]}, "properties": {"type": "object"}}}}}}`
	const closed = `{"type":"object","properties":{"why":{"type":"string"},"answer":{"type":"array","items":{"type":"object","properties":{"type":{"enum":["object","\u003cb\u003e"]},"properties":{"type":"object"}},"additionalProperties":false}}},"additionalProperties":false}`
	for name, tc := range map[string]struct{ schema, want string }{
		"closed for the API": {schema, closed},
		"as it is":           {`{"type":"object","properties":{},"additionalProperties":true}`, `{"type":"object","properties":{},"additionalProperties":true}`},
		"not an object":      {`true`, `true`},
	} {
		client, sent := answering(t, fixture(t, "text"))
		req := hi(opus)
		req.ResponseSchema, req.ReasoningEffort = json.RawMessage(tc.schema), "low"
		ask(t, client, req)
		if got := string(decode(t, (*sent)[0]).OutputConfig); got != `{"effort":"low","format":{"type":"json_schema","schema":`+tc.want+`}}` {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestRefusedResponseSchemaIsLeftOut(t *testing.T) {
	t.Parallel()
	requests := 0
	client := clientFor(t, "", func(w http.ResponseWriter, r *http.Request) {
		requests++
		if body, _ := io.ReadAll(r.Body); bytes.Contains(body, []byte("json_schema")) {
			http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"Schema is too complex for compilation."}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fixture(t, "text"))
	})
	req := hi(opus)
	req.ResponseSchema = json.RawMessage(`{"type":"object"}`)
	if resp := ask(t, client, req); resp.Message.Content != "Hello!" || requests != 2 {
		t.Errorf("%q after %d requests", resp.Message.Content, requests)
	}
}

// withoutCacheControl is what the API caches by: the request without the marks
// that say where to.
func withoutCacheControl(t *testing.T, body string) string {
	t.Helper()
	const mark = `,"cache_control":{"type":"ephemeral"}`
	out := strings.ReplaceAll(body, mark, "")
	if strings.Contains(out, "cache_control") {
		t.Fatalf("another kind of cache_control in %s", body)
	}
	return out
}

// breakpoints returns where the request marks the end of a cached prefix, as
// the number of content blocks up to and with the marked one.
func breakpoints(req wireBody) []int {
	var out []int
	n := 0
	count := func(parts []wirePart) {
		for _, p := range parts {
			n++
			if p["cache_control"] != nil {
				out = append(out, n)
			}
		}
	}
	count(req.Tools)
	count(req.System)
	for _, m := range req.Messages {
		count(m.Content)
	}
	return out
}

func blocks(req wireBody) int {
	n := len(req.Tools) + len(req.System)
	for _, m := range req.Messages {
		n += len(m.Content)
	}
	return n
}

// Every step reads what the last one wrote: it has the same bytes up to where
// that one ended, and a breakpoint there. The API looks only 20 blocks back
// from a breakpoint, which a step with many calls exceeds.
func TestEachStepReadsWhatTheLastOneCached(t *testing.T) {
	t.Parallel()
	calls := func(n int) string {
		events := []string{started(`{}`), textStart, helloText}
		for i := range n {
			events = append(events, strings.NewReplacer(`"index":1`, fmt.Sprintf(`"index":%d`, i+1), "toolu_1", fmt.Sprintf("toolu_%d_%d", n, i)).Replace(toolStart))
		}
		return sse(append(events, ended("tool_use", `{}`))...)
	}
	client, sent := answering(t, calls(1), calls(40), calls(2), fixture(t, "text"), calls(3), fixture(t, "text"))
	req := llm.ChatRequest{
		Model:    opus,
		Messages: []llm.Message{{Role: llm.RoleSystem, Content: "sys"}, {Role: llm.RoleUser, Content: "go"}},
		Tools:    []llm.ToolSpec{{Name: "a"}, {Name: "list_dir"}},
	}
	for range 6 {
		resp := ask(t, client, req)
		req.Messages = append(req.Messages, resp.Message)
		for _, tc := range resp.Message.ToolCalls {
			req.Messages = append(req.Messages, llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, Content: "out"})
		}
		if len(resp.Message.ToolCalls) == 0 {
			req.Messages = append(req.Messages, llm.Message{Role: llm.RoleUser, Content: "go on"})
		}
	}
	for i, body := range *sent {
		now := decode(t, body)
		marks := breakpoints(now)
		if len(marks) > 4 || !slices.Contains(marks, 3) || !slices.Contains(marks, blocks(now)) {
			t.Errorf("request %d: breakpoints %v of %d blocks", i, marks, blocks(now))
		}
		if i == 0 {
			continue
		}
		last := blocks(decode(t, (*sent)[i-1]))
		if !slices.Contains(marks, last) {
			t.Errorf("request %d: breakpoints %v, but the last one ended at %d", i, marks, last)
		}
		// What follows the messages does not count: only settings are there.
		before, _, _ := strings.Cut(withoutCacheControl(t, (*sent)[i-1]), `]}],"max_tokens"`)
		if after := withoutCacheControl(t, body); !strings.HasPrefix(after, before) {
			t.Errorf("request %d changed what was sent before:\n%s\n%s", i, before, after)
		}
	}
}

// A summary or a drawing asks once and never again, so writing the cache would
// only cost more.
func TestARequestWithoutToolsIsNotCached(t *testing.T) {
	t.Parallel()
	client, sent := answering(t, fixture(t, "text"))
	ask(t, client, llm.ChatRequest{Model: opus, Messages: []llm.Message{{Role: llm.RoleSystem, Content: "sum up"}, {Role: llm.RoleUser, Content: "all"}}})
	if strings.Contains((*sent)[0], "cache_control") {
		t.Errorf("sent %s", (*sent)[0])
	}
}

func TestCacheModeNoneWritesNoCache(t *testing.T) {
	t.Parallel()
	client := clientWith(t, llm.CacheModeNone, "", func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); bytes.Contains(body, []byte("cache_control")) {
			t.Errorf("sent %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fixture(t, "text"))
	})
	req := hi(opus)
	req.Tools = []llm.ToolSpec{{Name: "a"}}
	ask(t, client, req)
}

func TestCacheWithoutASystemPrompt(t *testing.T) {
	t.Parallel()
	client, sent := answering(t, fixture(t, "text"))
	req := hi(opus)
	req.Tools = []llm.ToolSpec{{Name: "a"}, {Name: "b"}}
	ask(t, client, req)
	if marks := breakpoints(decode(t, (*sent)[0])); !slices.Equal(marks, []int{2, 3}) {
		t.Errorf("breakpoints %v", marks)
	}
}
