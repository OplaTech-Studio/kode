package bedrock

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/anthropic"
)

// request is the body of ConverseStream:
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html.
type request struct {
	System    []block         `json:"system,omitempty"`
	Messages  []message       `json:"messages"`
	Tools     *toolConfig     `json:"toolConfig,omitempty"`
	Inference inferenceConfig `json:"inferenceConfig,omitzero"`
	// Extra are the fields that only a family of models knows.
	Extra  map[string]any `json:"additionalModelRequestFields,omitempty"`
	Output map[string]any `json:"outputConfig,omitempty"`
}

type message struct {
	Role    llm.Role `json:"role"`
	Content []block  `json:"content"`
}

// block has exactly one of its fields.
type block struct {
	Text       string      `json:"text,omitempty"`
	Image      *image      `json:"image,omitempty"`
	ToolUse    *toolUse    `json:"toolUse,omitempty"`
	ToolResult *toolResult `json:"toolResult,omitempty"`
	Reasoning  *reasoning  `json:"reasoningContent,omitempty"`
	CachePoint *cachePoint `json:"cachePoint,omitempty"`
}

type image struct {
	Format string `json:"format"`
	Source struct {
		Bytes []byte `json:"bytes"`
	} `json:"source"`
}

type toolUse struct {
	ID    string          `json:"toolUseId"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type toolResult struct {
	ID      string  `json:"toolUseId"`
	Content []block `json:"content"`
	Status  string  `json:"status,omitempty"`
}

// reasoning is either a text with a signature or encrypted.
type reasoning struct {
	Text     *reasoningText `json:"reasoningText,omitempty"`
	Redacted []byte         `json:"redactedContent,omitempty"`
}

type reasoningText struct {
	Text      string `json:"text"`
	Signature string `json:"signature"`
}

type cachePoint struct {
	Type string `json:"type"`
}

type inferenceConfig struct {
	MaxTokens   int      `json:"maxTokens,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
}

type toolConfig struct {
	Tools []tool `json:"tools"`
}

type tool struct {
	Spec       *toolSpec   `json:"toolSpec,omitempty"`
	CachePoint *cachePoint `json:"cachePoint,omitempty"`
}

type toolSpec struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	InputSchema inputSchema `json:"inputSchema"`
}

type inputSchema struct {
	JSON json.RawMessage `json:"json"`
}

func (r request) hasReasoning() bool {
	return slices.ContainsFunc(r.Messages, func(m message) bool {
		return slices.ContainsFunc(m.Content, func(b block) bool { return b.Reasoning != nil })
	})
}

// maxImageBytes is the limit of
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Message.html,
// below llm.MaxImageBytes. A picture above it would fail every request while it
// stays in the history.
const maxImageBytes = 3_750_000

// converse returns the body for req.
func (c *Client) converse(req llm.ChatRequest) request {
	var out request
	out.System, out.Messages = conversation(req)
	if len(req.Tools) > 0 {
		out.Tools = &toolConfig{Tools: toolSpecs(req)}
	}
	out.Inference, out.Extra = settings(req)
	if len(req.ResponseSchema) > 0 {
		out.Output = map[string]any{"textFormat": map[string]any{
			"type":      "json_schema",
			"structure": map[string]any{"jsonSchema": map[string]string{"name": "answer", "schema": string(anthropic.CloseObjects(req.ResponseSchema))}},
		}}
	}
	if c.cacheMode == llm.CacheModeEphemeralBlocks {
		out.addCachePoints(req.Model)
	}
	return out
}

// conversation turns the history into what Bedrock takes: roles that alternate,
// all results of a turn in the one user message after it, and no block without
// text.
func conversation(req llm.ChatRequest) (system []block, out []message) {
	states := loadStates(req.Messages)
	out = []message{}
	for i, m := range req.Messages {
		role, blocks := llm.RoleUser, textBlock(m.Content)
		switch m.Role {
		case llm.RoleSystem:
			system = append(system, blocks...)
			continue
		case llm.RoleAssistant:
			role, blocks = llm.RoleAssistant, answerBlocks(m, states[i].Parts)
		case llm.RoleTool:
			blocks = []block{resultBlock(m, req.Model)}
		}
		for _, img := range m.Images {
			if len(img.Data) > maxImageBytes {
				blocks = append(blocks, textBlock("[an image is left out: it has more than the 3.75 MB that Amazon Bedrock takes]")...)
				continue
			}
			picture := &image{Format: strings.TrimPrefix(img.MediaType, "image/")}
			picture.Source.Bytes = img.Data
			blocks = append(blocks, block{Image: picture})
		}
		switch last := len(out) - 1; {
		case len(blocks) == 0:
		case last >= 0 && out[last].Role == role:
			out[last].Content = append(out[last].Content, blocks...)
		default:
			out = append(out, message{Role: role, Content: blocks})
		}
	}
	return system, out
}

func textBlock(s string) []block {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []block{{Text: s}}
}

func resultBlock(m llm.Message, model string) block {
	result := &toolResult{ID: toolUseID(m.ToolCallID), Content: textBlock(m.Content)}
	if result.Content == nil {
		result.Content = textBlock("(no output)")
	}
	if m.IsError && (isClaude(model) || strings.Contains(model, "amazon.nova")) { // no other model takes a status
		result.Status = "error"
	}
	return block{ToolResult: result}
}

// answerBlocks puts an answer together as it was: parts says where its
// reasoning stood. A message that was changed since does not fit them, and goes
// without reasoning as one from another provider does.
func answerBlocks(m llm.Message, parts []part) []block {
	if !fits(parts, m) {
		parts = []part{{Text: len(m.Content)}}
		for range m.ToolCalls {
			parts = append(parts, part{Tool: true})
		}
	}
	var out []block
	text, calls := m.Content, m.ToolCalls
	for _, p := range parts {
		switch {
		case p.Reasoning != nil:
			out = append(out, block{Reasoning: p.Reasoning})
		case p.Tool:
			out = append(out, callBlock(calls[0]))
			calls = calls[1:]
		default:
			out = append(out, textBlock(text[:p.Text])...)
			text = text[p.Text:]
		}
	}
	return out
}

func fits(parts []part, m llm.Message) bool {
	text, calls := len(m.Content), len(m.ToolCalls)
	for _, p := range parts {
		if p.Text < 0 || p.Text > text {
			return false
		}
		text -= p.Text
		if p.Tool {
			calls--
		}
	}
	return text == 0 && calls == 0
}

func callBlock(tc llm.ToolCall) block {
	use := &toolUse{ID: toolUseID(tc.ID), Name: toolName(tc.Name), Input: json.RawMessage(tc.Arguments)}
	if !llm.ValidToolArguments(tc.Arguments) {
		use.Input = json.RawMessage(`{}`) // cut off; the call was answered with an error
	}
	return block{ToolUse: use}
}

const maxNameBytes = 64

var (
	validID       = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	notInToolName = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
)

// toolUseID returns id, or one made from it where Claude would refuse it, as it
// does those that some other providers give.
func toolUseID(id string) string {
	if validID.MatchString(id) {
		return id
	}
	return fmt.Sprintf("call_%x", sha256.Sum256([]byte(id)))[:maxNameBytes]
}

// toolName mends a name that a model made up, which would be refused each time
// the history is sent.
func toolName(name string) string {
	name = notInToolName.ReplaceAllString(name, "_")
	return name[:min(len(name), maxNameBytes)]
}

func toolSpecs(req llm.ChatRequest) []tool {
	tools := make([]tool, len(req.Tools))
	for i, t := range req.Tools {
		schema := t.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		if strings.Contains(req.Model, "amazon.nova") {
			schema = novaSchema(schema)
		}
		tools[i].Spec = &toolSpec{Name: t.Name, Description: t.Description, InputSchema: inputSchema{JSON: schema}}
	}
	return tools
}

// novaSchema keeps the three fields that Nova supports in the top level of a
// schema: https://docs.aws.amazon.com/nova/latest/userguide/tool-use-definition.html.
func novaSchema(schema json.RawMessage) json.RawMessage {
	var top struct {
		Type       json.RawMessage `json:"type,omitempty"`
		Properties json.RawMessage `json:"properties,omitempty"`
		Required   json.RawMessage `json:"required,omitempty"`
	}
	if json.Unmarshal(schema, &top) != nil {
		return schema
	}
	kept, err := json.Marshal(top)
	if err != nil {
		return schema
	}
	return kept
}

// addCachePoints marks the ends of the prompt that the next request repeats, at
// most four. The one on the user message before the last finds what the previous
// request wrote even when the last step was a long one.
func (r *request) addCachePoints(model string) {
	inTools, inSystem, inMessages := cachePlaces(model)
	point := &cachePoint{Type: "default"}
	if inTools && r.Tools != nil {
		r.Tools.Tools = append(r.Tools.Tools, tool{CachePoint: point})
	}
	if inSystem && len(r.System) > 0 {
		r.System = append(r.System, block{CachePoint: point})
	}
	if !inMessages {
		return
	}
	left := 2
	for i := len(r.Messages) - 1; i >= 0 && left > 0; i-- {
		if m := &r.Messages[i]; m.Role == llm.RoleUser {
			m.Content = append(m.Content, block{CachePoint: point})
			left--
		}
	}
}
