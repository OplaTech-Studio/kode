package responses

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	// The API refuses a smaller max_output_tokens and a longer call_id.
	minOutputTokens = 16
	// reasoningRoom is added to a limit on the answer, which covers the reasoning
	// too: https://developers.openai.com/api/docs/guides/reasoning asks to
	// reserve that much.
	reasoningRoom  = 25_000
	maxCallIDBytes = 64

	// toolNamespace groups the tools where a plain function is refused.
	toolNamespace = "kode"
)

// wireRequest ends with what grows from step to step.
type wireRequest struct {
	Model           string        `json:"model"`
	Stream          bool          `json:"stream"`
	Store           bool          `json:"store"`
	Include         []string      `json:"include,omitempty"`
	Reasoning       wireReasoning `json:"reasoning,omitzero"`
	Text            *wireText     `json:"text,omitempty"`
	Temperature     *float64      `json:"temperature,omitempty"`
	MaxOutputTokens int           `json:"max_output_tokens,omitempty"`
	Tools           []wireTool    `json:"tools,omitempty"`
	Input           []any         `json:"input"`
}

type wireReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type wireText struct {
	Format wireFormat `json:"format"`
}

type wireFormat struct {
	Type   string          `json:"type"`
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}

// wireTool is a function, or a namespace with functions in Tools.
type wireTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
	Tools       []wireTool      `json:"tools,omitempty"`
}

// wireItem is a message, a function_call or a function_call_output.
type wireItem struct {
	Type      string  `json:"type"`
	Role      string  `json:"role,omitempty"`
	Content   any     `json:"content,omitempty"` // text, or []wirePart
	CallID    string  `json:"call_id,omitempty"`
	Namespace string  `json:"namespace,omitempty"`
	Name      string  `json:"name,omitempty"`
	Arguments string  `json:"arguments,omitempty"`
	Output    *string `json:"output,omitempty"`
}

type wirePart struct {
	Type            string          `json:"type"`
	Text            string          `json:"text,omitempty"`
	ImageURL        string          `json:"image_url,omitempty"`
	Detail          string          `json:"detail,omitempty"`
	CacheBreakpoint *wireBreakpoint `json:"prompt_cache_breakpoint,omitempty"`
}

type wireBreakpoint struct {
	Mode string `json:"mode"`
}

// wireRequest has no prompt_cache_key. OpenAI finds the cache by the tools and
// the system prompt, and with a key for each session no session could use what
// another one cached of them.
func (c *Client) wireRequest(req llm.ChatRequest) wireRequest {
	wire := wireRequest{
		Model:       req.Model,
		Stream:      true,
		Reasoning:   wireReasoning{Effort: req.ReasoningEffort},
		Temperature: req.Temperature,
		Tools:       wireTools(req.Tools),
		Input:       c.input(req.Messages),
	}
	if c.wantsExtras(req.Model) {
		wire.Include = []string{"reasoning.encrypted_content"}
		wire.Reasoning.Summary = "auto"
	}
	if len(req.ResponseSchema) > 0 {
		wire.Text = &wireText{Format: wireFormat{Type: "json_schema", Name: "answer", Schema: req.ResponseSchema}}
	}
	if req.MaxTokens > 0 {
		wire.MaxOutputTokens = max(req.MaxTokens, minOutputTokens)
		if c.wantsExtras(req.Model) {
			wire.MaxOutputTokens += reasoningRoom
		}
	}
	if c.subscriptionToken != nil {
		wire.Temperature, wire.MaxOutputTokens = nil, 0
		if len(wire.Tools) > 0 {
			wire.Tools = []wireTool{{Type: "namespace", Name: toolNamespace, Description: "The tools of kode, a coding agent.", Tools: wire.Tools}}
		}
	}
	return wire
}

// wireTools sends every schema as it is. Without strict set to false the API
// makes all optional arguments of a tool required.
func wireTools(specs []llm.ToolSpec) []wireTool {
	tools := make([]wireTool, len(specs))
	for i, t := range specs {
		params := t.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools[i] = wireTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: params, Strict: new(false)}
	}
	return tools
}

func (c *Client) input(messages []llm.Message) []any {
	input := make([]any, 0, len(messages))
	ownIDs := false // whether the calls before a result went back as they came
	for _, m := range messages {
		switch m.Role {
		case llm.RoleSystem:
			input = append(input, c.developerItem(m.Content))
		case llm.RoleUser:
			input = append(input, wireItem{Type: "message", Role: "user", Content: userContent(m)})
		case llm.RoleAssistant:
			items := c.stateItems(m.State)
			if ownIDs = len(items) > 0; !ownIDs {
				input = append(input, c.assistantItems(m)...)
			}
			for _, item := range items {
				input = append(input, item)
			}
		case llm.RoleTool:
			result := wireItem{Type: "function_call_output", CallID: m.ToolCallID, Output: &m.Content}
			if !ownIDs {
				result.CallID = callID(m.ToolCallID)
			}
			if m.Content == "" && m.IsError {
				result.Output = new("failed") // the API has no error flag
			}
			input = append(input, result)
		}
	}
	return input
}

// developerItem holds the system prompt. As instructions, models from GPT-6.2 on
// would read it after the history and never from the cache, and a ChatGPT plan
// refuses the role system.
func (c *Client) developerItem(text string) wireItem {
	item := wireItem{Type: "message", Role: "developer", Content: text}
	if c.cacheMode == llm.CacheModeEphemeralBlocks {
		item.Content = []wirePart{{Type: "input_text", Text: text, CacheBreakpoint: &wireBreakpoint{Mode: "explicit"}}}
	}
	return item
}

func userContent(m llm.Message) any {
	if len(m.Images) == 0 {
		return m.Content
	}
	var parts []wirePart
	if m.Content != "" {
		parts = append(parts, wirePart{Type: "input_text", Text: m.Content})
	}
	for _, img := range m.Images {
		url := "data:" + img.MediaType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
		parts = append(parts, wirePart{Type: "input_image", ImageURL: url, Detail: "auto"})
	}
	return parts
}

// assistantItems builds an answer that has no state to send back.
func (c *Client) assistantItems(m llm.Message) []any {
	var items []any
	if m.Content != "" {
		items = append(items, wireItem{Type: "message", Role: "assistant", Content: m.Content})
	}
	for _, tc := range m.ToolCalls {
		call := wireItem{Type: "function_call", CallID: callID(tc.ID), Name: llm.ToolName(tc.Name), Arguments: "{}"}
		if llm.ValidToolArguments(tc.Arguments) {
			call.Arguments = tc.Arguments
		}
		if c.subscriptionToken != nil {
			call.Namespace = toolNamespace
		}
		items = append(items, call)
	}
	return items
}

// callID shortens an ID that another protocol made longer than this one takes.
func callID(id string) string {
	if len(id) <= maxCallIDBytes {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}
