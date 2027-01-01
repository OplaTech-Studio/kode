package openai

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// maxCallIDBytes is what OpenAI takes. Those of vLLM are longer.
const maxCallIDBytes = 40

// mistralID is the only form that many models of Mistral take.
var mistralID = textutil.Lazily(`^[a-zA-Z0-9]{9}$`)

// callID is the ID of a tool call as the provider takes it, the same for the call and its
// result. Another provider may have made it.
func (c *Client) callID(id string) string {
	size, fits := maxCallIDBytes, len(id) <= maxCallIDBytes
	if strings.Contains(c.endpoint.BaseURL, "mistral.ai") {
		size, fits = 9, mistralID.Get().MatchString(id)
	}
	if fits || id == "" {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:size]
}

// reasoningOf is what goes back as the reasoning_content of m, nil for nothing.
//
// All or nothing per model: replaying reasoning only for the current tool loop would change
// an assistant message's bytes once the next user message arrives, and miss the prompt cache
// from there on.
func (c *Client) reasoningOf(m llm.Message, model string) *string {
	model = strings.ToLower(model)
	switch {
	case !c.sendsReasoning(model):
		return nil
	case m.ReasoningContent != "":
		return &m.ReasoningContent
	// An answer that another model gave has none. DeepSeek wants the field of every answer
	// all the same, and Kimi something in it with every call: it refuses the request for
	// one that is empty.
	case m.Role == llm.RoleAssistant && (c.isDeepSeek() || strings.Contains(model, "deepseek")):
		return &m.ReasoningContent
	case len(m.ToolCalls) > 0 && strings.Contains(model, "kimi-"):
		return new(" ")
	}
	return nil
}
