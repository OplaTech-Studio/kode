package openai

import (
	"encoding/json"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// skipSignature is what Google documents for a call that another model made:
// https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/thinking/thought-signatures.
const skipSignature = `{"google":{"thought_signature":"skip_thought_signature_validator"}}`

func isGemini(model string) bool { return strings.Contains(model, "gemini-") }

// signatures is the llm.ProviderState of an answer of Gemini, which refuses its own tool calls
// without what came with them.
type signatures struct {
	// Details are the reasoning_details in which OpenRouter sends it, all in their order:
	// https://openrouter.ai/docs/guides/best-practices/reasoning-tokens.
	Details []json.RawMessage `json:"reasoning_details,omitempty"`
	// Calls has the extra_content in which Google sends it, by the ID of the call.
	Calls map[string]json.RawMessage `json:"extra_content,omitempty"`
}

func (s *signatures) add(reply *stream.Reply, delta wireDelta) error {
	for _, raw := range delta.ReasoningDetails {
		s.Details = append(s.Details, raw)
		if err := reply.Grow(len(raw)); err != nil {
			return err
		}
	}
	for _, tc := range delta.ToolCalls {
		if len(tc.ExtraContent) == 0 || string(tc.ExtraContent) == "null" || tc.ID == "" {
			continue
		}
		if s.Calls == nil {
			s.Calls = map[string]json.RawMessage{}
		}
		s.Calls[tc.ID] = tc.ExtraContent
		if err := reply.Grow(len(tc.ExtraContent)); err != nil {
			return err
		}
	}
	return nil
}

func (s *signatures) state() ([]byte, error) {
	if len(s.Details) == 0 && len(s.Calls) == 0 {
		return nil, nil
	}
	return json.Marshal(s)
}

// signaturesOf is what goes back to model with m.
func signaturesOf(m llm.Message, model string) signatures {
	var s signatures
	if !isGemini(model) {
		return s
	}
	if m.State != nil && json.Unmarshal(m.State.Data, &s) != nil {
		s = signatures{} // a damaged session file
	}
	if len(s.Details) == 0 && len(s.Calls) == 0 && len(m.ToolCalls) > 0 && !strings.Contains(model, "gemini-2") { // which asks for none
		s.Calls = map[string]json.RawMessage{m.ToolCalls[0].ID: json.RawMessage(skipSignature)}
	}
	return s
}
