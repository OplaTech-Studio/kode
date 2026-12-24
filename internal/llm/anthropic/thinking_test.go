package anthropic_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/anthropic"
)

// boundAPI checks the thinking that it gets back as
// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks
// describes it for the models that answer 400: a block is good only where the
// system prompt, the tools and all that came before it are as they were when it
// was made, and the thinking block before it too.
type boundAPI struct {
	t       *testing.T
	client  *anthropic.Client
	made    map[string]string // the fingerprint of each signature
	revoked map[string]bool   // signatures that are refused whatever came before
	// answer is the content of the next answers, "%d" in it their number.
	answer   string
	answers  int
	refused  int      // requests answered with 400
	thinking []string // the signatures in the last request
}

const interleaved = `[
	{"type":"thinking","thinking":"first <%[1]d> é","signature":"sig-%[1]d-a"},
	{"type":"redacted_thinking","data":"red-%[1]d"},
	{"type":"text","text":"I look."},
	{"type":"thinking","thinking":"","signature":"sig-%[1]d-b"},
	{"type":"tool_use","id":"toolu_%[1]d_a","name":"list_dir","input":{}},
	{"type":"text","text":" Then"},
	{"type":"tool_use","id":"toolu_%[1]d_b","name":"list_dir","input":{"path":"b"}}]`

func newBoundAPI(t *testing.T) *boundAPI {
	t.Helper()
	api := &boundAPI{t: t, made: map[string]string{}, revoked: map[string]bool{}, answer: interleaved}
	api.client = clientFor(t, "", api.serve)
	return api
}

func (a *boundAPI) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		a.t.Errorf("%v in %s", err, body)
	}
	a.thinking = nil
	for _, block := range fingerprints(req) {
		a.thinking = append(a.thinking, block.signature)
		if a.made[block.signature] != block.of || a.revoked[block.signature] {
			a.refused++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid `+"`signature` in `thinking`"+` block. The block is bound to a different conversation. Remove the block, or set `+"`thinking.block_binding.prefix_mismatch_behavior` to \\\"drop_block\\\""+`."}}`)
			return
		}
	}
	a.answers++
	content := a.answer
	if strings.Contains(content, "%") {
		content = fmt.Sprintf(content, a.answers)
	}
	var blocks []map[string]any
	if err := json.Unmarshal([]byte(content), &blocks); err != nil {
		a.t.Errorf("%v in %s", err, content)
	}
	parts := make([]any, len(blocks))
	stop := "end_turn"
	events := []string{started(`{}`)}
	for i, b := range blocks {
		parts[i] = b
		events = append(events, streamed(i, b)...)
		if b["type"] == "tool_use" {
			stop = "tool_use"
		}
	}
	req["messages"] = append(req["messages"].([]any), map[string]any{"role": "assistant", "content": parts})
	for _, block := range fingerprints(req) {
		a.made[block.signature] = block.of
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, sse(append(events, ended(stop, `{}`))...))
}

// streamed is the block as the events that bring it.
func streamed(index int, b map[string]any) []string {
	event := func(kind, key string, value any) string {
		raw, _ := json.Marshal(map[string]any{"type": kind, "index": index, key: value})
		return string(raw)
	}
	delta := func(kind, key string, value any) string {
		return event("content_block_delta", "delta", map[string]any{"type": kind, key: value})
	}
	switch b["type"] {
	case "text":
		return []string{event("content_block_start", "content_block", map[string]any{"type": "text", "text": ""}), delta("text_delta", "text", b["text"])}
	case "thinking":
		return []string{
			event("content_block_start", "content_block", map[string]any{"type": "thinking", "thinking": "", "signature": ""}),
			delta("thinking_delta", "thinking", b["thinking"]), delta("signature_delta", "signature", b["signature"]),
		}
	case "tool_use":
		input, _ := json.Marshal(b["input"])
		return []string{
			event("content_block_start", "content_block", map[string]any{"type": "tool_use", "id": b["id"], "name": b["name"], "input": map[string]any{}}),
			delta("input_json_delta", "partial_json", string(input)),
		}
	}
	return []string{event("content_block_start", "content_block", b)}
}

type fingerprint struct{ signature, of string }

// fingerprints returns that of each thinking block of the request: all that is
// before it but the thinking, as JSON, and the thinking block before it.
func fingerprints(req map[string]any) []fingerprint {
	var out []fingerprint
	previous := ""
	before := []any{req["system"], req["tools"]}
	for _, m := range req["messages"].([]any) {
		role := m.(map[string]any)["role"]
		for _, part := range m.(map[string]any)["content"].([]any) {
			block := part.(map[string]any)
			signature, _ := block["signature"].(string)
			if block["type"] == "redacted_thinking" {
				signature, _ = block["data"].(string)
			}
			if signature == "" {
				kept := map[string]any{"role": role}
				for k, v := range block {
					if k != "cache_control" {
						kept[k] = v
					}
				}
				before = append(before, kept)
				continue
			}
			raw, _ := json.Marshal([]any{before, previous, block["thinking"]})
			out = append(out, fingerprint{signature, strings.ReplaceAll(string(raw), `,"cache_control":{"type":"ephemeral"}`, "")})
			previous = signature
		}
	}
	return out
}

// step asks for one answer and adds it to req, with results for its calls.
func (a *boundAPI) step(req *llm.ChatRequest) llm.Message {
	a.t.Helper()
	resp := ask(a.t, a.client, *req)
	req.Messages = append(req.Messages, resp.Message)
	for _, tc := range resp.Message.ToolCalls {
		req.Messages = append(req.Messages, llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, Content: "result of " + tc.ID})
	}
	return resp.Message
}

// signed are the signatures of the answers with these numbers.
func signed(numbers ...int) []string {
	var out []string
	for _, n := range numbers {
		out = append(out, fmt.Sprintf("sig-%d-a", n), fmt.Sprintf("red-%d", n), fmt.Sprintf("sig-%d-b", n))
	}
	return out
}

func (a *boundAPI) wantSent(when string, numbers ...int) {
	a.t.Helper()
	if want := signed(numbers...); !slices.Equal(a.thinking, want) {
		a.t.Errorf("%s: the request held the thinking %v, want %v", when, a.thinking, want)
	}
	if a.refused != 0 {
		a.t.Errorf("%s: %d requests were refused", when, a.refused)
	}
}

func conversation(model string) *llm.ChatRequest {
	return &llm.ChatRequest{
		Model:           model,
		ReasoningEffort: "high",
		Tools:           []llm.ToolSpec{{Name: "list_dir", Description: "lists"}},
		Messages:        []llm.Message{{Role: llm.RoleSystem, Content: "You are kode."}, {Role: llm.RoleUser, Content: "go"}},
	}
}

func TestThinkingGoesBackAsItCame(t *testing.T) {
	t.Parallel()
	api := newBoundAPI(t)
	var last string
	record := clientFor(t, "", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		last = string(body)
		w.WriteHeader(http.StatusTeapot)
	})
	req := conversation(opus)
	for i := range 4 {
		m := api.step(req)
		if want := fmt.Sprintf("first <%d> é", i+1); m.ReasoningContent != want || m.Content != "I look. Then" || len(m.ToolCalls) != 2 {
			t.Fatalf("answer %+v", m)
		}
	}
	api.wantSent("the fourth step", 1, 2, 3)

	// /resume reads the messages from JSON.
	saved, err := json.Marshal(req.Messages)
	if err != nil {
		t.Fatal(err)
	}
	req.Messages = nil
	if err := json.Unmarshal(saved, &req.Messages); err != nil {
		t.Fatal(err)
	}
	api.step(req)
	api.wantSent("after /resume", 1, 2, 3, 4)

	_, _ = record.StreamChat(t.Context(), *req, nil)
	sameJSON(t, "the first answer", decode(t, withoutCacheControl(t, last)).Messages[1].Content, fmt.Sprintf(interleaved, 1))
}

func TestThinkingAfterTheHistoryChanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*llm.ChatRequest)
		first  []int // in the request after three steps and the change
		later  []int // two steps on
	}{
		{"pruned", func(r *llm.ChatRequest) {
			r.Messages = slices.Clone(r.Messages)
			r.Messages[6].Content = "[old tool result cleared]" // of the second answer
		}, []int{1, 2}, []int{1, 2, 4, 5}},
		{"compacted", func(r *llm.ChatRequest) {
			r.Messages = append([]llm.Message{
				r.Messages[0], {Role: llm.RoleUser, Content: "checkpoint"}, {Role: llm.RoleAssistant, Content: "Checkpoint loaded."}, {Role: llm.RoleUser, Content: "go"},
			}, r.Messages[5:]...)
		}, nil, []int{4, 5}},
		{"another system prompt", func(r *llm.ChatRequest) {
			r.Messages = slices.Clone(r.Messages)
			r.Messages[0].Content = "You are kode, resumed."
		}, nil, []int{4, 5}},
		{"another tool", func(r *llm.ChatRequest) { r.Tools = append(r.Tools, llm.ToolSpec{Name: "new"}) }, nil, []int{4, 5}},
		{"another effort", func(r *llm.ChatRequest) { r.ReasoningEffort = "low" }, []int{1, 2, 3}, []int{1, 2, 3, 4, 5}},
		{"another user message", func(r *llm.ChatRequest) {
			r.Messages = append(r.Messages, llm.Message{Role: llm.RoleUser, Content: "said meanwhile"})
		}, []int{1, 2, 3}, []int{1, 2, 3, 4, 5}},
		{"state that kode cannot read", func(r *llm.ChatRequest) {
			r.Messages = slices.Clone(r.Messages)
			r.Messages[5].State = &llm.ProviderState{Protocol: config.ProtocolAnthropic, Model: opus, Data: []byte(`{"parts":[{"text":-5},{"text":99}]`)}
		}, []int{1}, []int{1, 4, 5}},
		{"text that another part of kode changed", func(r *llm.ChatRequest) {
			r.Messages = slices.Clone(r.Messages)
			r.Messages[5].Content = "I"
		}, []int{1}, []int{1, 4, 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := newBoundAPI(t)
			req := conversation(opus)
			for range 3 {
				api.step(req)
			}
			tc.change(req)
			api.step(req)
			api.wantSent("after the change", tc.first...)
			api.step(req)
			api.step(req)
			api.wantSent("two steps on", tc.later...)
		})
	}
}

// Every Claude gets the thinking of the others, and the API leaves out what the
// model cannot read.
func TestThinkingAfterAnotherModel(t *testing.T) {
	t.Parallel()
	api := newBoundAPI(t)
	req := conversation(opus)
	api.step(req)
	req.Model = "claude-sonnet-5-6"
	api.step(req)
	api.wantSent("with the other model", 1)
	api.step(req)
	api.wantSent("with the other model again", 1, 2)
	req.Model = opus
	api.step(req)
	api.wantSent("back with the first", 1, 2, 3)
	api.step(req)
	api.wantSent("and again", 1, 2, 3, 4)

	req.Model = "glm-5" // of another maker, behind the same protocol
	api.step(req)
	api.wantSent("with a model that is no Claude")
	req.Model = opus
	api.step(req)
	api.wantSent("without the thinking of that model", 1, 2, 3, 4, 5)
}

// Thinking is off on this model without an effort. What it thought before still
// goes back, which the API accepts.
func TestThinkingSwitchedOffInBetween(t *testing.T) {
	t.Parallel()
	api := newBoundAPI(t)
	req := conversation("claude-opus-4-8")
	api.step(req)
	req.ReasoningEffort = ""
	api.answer = `[{"type":"text","text":"no thinking"}]`
	api.step(req)
	api.wantSent("off", 1)
	req.Messages = append(req.Messages, llm.Message{Role: llm.RoleUser, Content: "on"})
	req.ReasoningEffort, api.answer = "high", interleaved
	api.step(req)
	api.step(req)
	api.wantSent("on again", 1, 3)
}

// Whatever the API has against the thinking, the session goes on: the request
// is sent again without, and no later one brings the refused blocks back.
func TestRefusedThinkingNeverStopsASession(t *testing.T) {
	t.Parallel()
	api := newBoundAPI(t)
	req := conversation(opus)
	for range 3 {
		api.step(req)
	}
	for _, signature := range signed(1, 2, 3) {
		api.revoked[signature] = true
	}
	api.step(req)
	if api.refused != 1 || len(api.thinking) != 0 {
		t.Fatalf("%d refused, then sent with %v", api.refused, api.thinking)
	}
	api.step(req)
	api.step(req)
	if want := signed(4, 5); api.refused != 1 || !slices.Equal(api.thinking, want) {
		t.Errorf("%d refused; sent with %v, want %v", api.refused, api.thinking, want)
	}
}

func TestOtherRefusalsAreNotSentTwice(t *testing.T) {
	t.Parallel()
	api := newBoundAPI(t)
	req := conversation(opus)
	api.step(req)
	requests := 0
	failing := clientFor(t, "", func(w http.ResponseWriter, _ *http.Request) {
		requests++
		http.Error(w, `{"type":"error","error":{"type":"permission_error","message":"no"}}`, http.StatusForbidden)
	})
	if _, err := failing.StreamChat(t.Context(), *req, nil); err == nil || requests != 1 {
		t.Errorf("%d requests, err = %v", requests, err)
	}
}

// Thinking that was cut off has no signature, and without one the API refuses
// the block for ever.
func TestUnsignedThinkingIsNotSent(t *testing.T) {
	t.Parallel()
	client, sent := answering(t, sse(
		started(`{}`),
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"x"}}`,
		ended("max_tokens", `{}`),
	))
	req := hi(opus)
	for range 2 {
		resp := ask(t, client, req)
		req.Messages = append(req.Messages, resp.Message, llm.Message{Role: llm.RoleUser, Content: "go on"})
	}
	sameJSON(t, "messages", decode(t, (*sent)[1]).Messages, `[{"role":"user","content":[{"type":"text","text":"hi"}]},
		{"role":"assistant","content":[{"type":"text","text":"x"}]},{"role":"user","content":[{"type":"text","text":"go on"}]}]`)
}

// The API takes no blank text back, and thinking after it was made with it.
func TestThinkingAfterBlankTextIsLeftOut(t *testing.T) {
	t.Parallel()
	api := newBoundAPI(t)
	api.answer = `[
		{"type":"thinking","thinking":"a","signature":"sig-%[1]d-a"},
		{"type":"text","text":"\n\n"},
		{"type":"thinking","thinking":"b","signature":"sig-%[1]d-b"},
		{"type":"tool_use","id":"toolu_%[1]d","name":"list_dir","input":{}}]`
	req := conversation(opus)
	for range 3 {
		api.step(req)
	}
	if want := []string{"sig-1-a", "sig-2-a"}; api.refused != 0 || !slices.Equal(api.thinking, want) {
		t.Errorf("%d refused; sent with %v, want %v", api.refused, api.thinking, want)
	}
}
