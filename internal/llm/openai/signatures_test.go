package openai_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// Gemini refuses the second step of every tool loop, "Function call is missing a
// thought_signature in functionCall parts", unless it gets back what came with the call:
// Google sends that as extra_content of the call, and OpenRouter as reasoning_details of the
// message.
func TestSignaturesOfGeminiGoBack(t *testing.T) {
	t.Parallel()
	const (
		model  = "google/gemini-3.8-flash"
		base   = "https://openrouter.ai/api/v1"
		text   = `{"type":"reasoning.text","text":"I look.","format":"google-gemini-v1","index":0}`
		signed = `{"type":"reasoning.encrypted","data":"EpoGCpcG","id":"tool_0_glob","format":"google-gemini-v1","index":1}`
		extra  = `{"google":{"thought_signature":"EpoGCpcG"}}`
	)
	call := func(rest string) string {
		return `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"tool_0_glob","function":{"name":"glob","arguments":"{}"}` + rest + `}]}}]}`
	}
	details := chunks(`{"choices":[{"delta":{"reasoning":"I look.","reasoning_details":[`+text+`]}}]}`, call(""),
		`{"choices":[{"delta":{"reasoning_details":[`+signed+`]},"finish_reason":"tool_calls"}]}`, "[DONE]")
	result := llm.Message{Role: llm.RoleTool, ToolCallID: "tool_0_glob", Content: "main.go"}

	answer, _ := chatAt(t, base, model, details)
	if answer.Message.ReasoningContent != "I look." {
		t.Errorf("reasoning = %q", answer.Message.ReasoningContent)
	}
	_, sent := chatAt(t, base, model, oneWord, answer.Message, result)
	if want := []json.RawMessage{json.RawMessage(text), json.RawMessage(signed)}; !reflect.DeepEqual(sent[0].Details, want) {
		t.Errorf("OpenRouter gets back %s", sent[0].Details)
	}
	if _, sent = chatAt(t, base, "google/gemini-4-pro", oneWord, answer.Message, result); sent[0].Details != nil {
		t.Errorf("another model gets %s", sent[0].Details)
	}

	answer, _ = chatAt(t, base, model, chunks(call(`,"extra_content":`+extra), `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, "[DONE]"))
	if _, sent = chatAt(t, base, model, oneWord, answer.Message, result); string(sent[0].ToolCalls[0].Extra) != extra {
		t.Errorf("Google gets back %s", sent[0].ToolCalls[0].Extra)
	}
	if answer, _ = chatAt(t, base, model, chunks(call(`,"extra_content":null`), `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, "[DONE]")); answer.Message.State != nil {
		t.Errorf("nothing is kept as %s", answer.Message.State.Data)
	}
	if answer, _ = chatAt(t, base, "anthropic/claude-opus-5.6", details); answer.Message.State != nil {
		t.Errorf("a model that can do without is sent %s", answer.Message.State.Data)
	}
}

// The calls of another model have no signature. Google names what to send in its place.
func TestGeminiTakesOverInTheMiddle(t *testing.T) {
	t.Parallel()
	_, sent := chatAt(t, "https://generativelanguage.googleapis.com/v1beta/openai", "gemini-3.8-flash", oneWord,
		llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "a", Name: "glob", Arguments: "{}"}, {ID: "b", Name: "glob", Arguments: "{}"}}},
		llm.Message{Role: llm.RoleTool, ToolCallID: "a", Content: "main.go"}, llm.Message{Role: llm.RoleTool, ToolCallID: "b", Content: "main.go"})
	if calls := sent[0].ToolCalls; string(calls[0].Extra) != `{"google":{"thought_signature":"skip_thought_signature_validator"}}` || calls[1].Extra != nil {
		t.Errorf("the calls go with %s and %s", calls[0].Extra, calls[1].Extra)
	}
	if _, sent = chatAt(t, "https://api.openai.com/v1", "gpt-6.2", oneWord, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "a", Name: "glob", Arguments: "{}"}}}); sent[0].ToolCalls[0].Extra != nil {
		t.Errorf("OpenAI gets %s", sent[0].ToolCalls[0].Extra)
	}
}
