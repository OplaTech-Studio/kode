package gemini

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// foreignSignature is what Google documents for a call that another model made.
// Without a signature on the first call of a step the request is refused.
const foreignSignature = "skip_thought_signature_validator"

// thinkingBudgets are the efforts as tokens, for Gemini 2.5, which knows no
// levels. They are those of Google's own OpenAI-compatible API.
var thinkingBudgets = map[string]int{"minimal": 1024, "low": 1024, "medium": 8192, "high": 24576}

// thinkingRoom is added to a limit on the answer. Google counts the thoughts
// too, and a summary of 4,096 tokens would often end before its first word. For
// Gemini 4 it asks for a limit of minOutputTokens at least:
// https://ai.google.dev/gemini-api/docs/long-decode.
const (
	thinkingRoom    = 24576
	minOutputTokens = 32768
)

type chatRequest struct {
	SystemInstruction *content         `json:"systemInstruction,omitempty"`
	Contents          []content        `json:"contents"`
	Tools             []tool           `json:"tools,omitempty"`
	GenerationConfig  generationConfig `json:"generationConfig"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []any  `json:"parts"` // a part, or one of the model as raw JSON
}

type part struct {
	Text             string            `json:"text,omitempty"`
	InlineData       *blob             `json:"inlineData,omitempty"`
	FunctionCall     *functionCall     `json:"functionCall,omitempty"`
	FunctionResponse *functionResponse `json:"functionResponse,omitempty"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
}

type blob struct {
	MIMEType string `json:"mimeType"`
	Data     []byte `json:"data"`
}

type functionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type functionResponse struct {
	ID       string            `json:"id,omitempty"`
	Name     string            `json:"name"`
	Response map[string]string `json:"response"`
}

type tool struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type functionDeclaration struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Schema is JSON Schema as it is, where the older parameters field takes
	// only a part of it.
	Schema json.RawMessage `json:"parametersJsonSchema,omitempty"`
}

type generationConfig struct {
	Temperature      *float64        `json:"temperature,omitempty"`
	MaxOutputTokens  int             `json:"maxOutputTokens,omitempty"`
	ThinkingConfig   *thinkingConfig `json:"thinkingConfig,omitempty"`
	ResponseMIMEType string          `json:"responseMimeType,omitempty"`
	ResponseSchema   json.RawMessage `json:"responseJsonSchema,omitempty"`
}

type thinkingConfig struct {
	IncludeThoughts bool   `json:"includeThoughts"`
	Level           string `json:"thinkingLevel,omitempty"`
	Budget          int    `json:"thinkingBudget,omitempty"`
}

func (c *Client) chatRequest(ctx context.Context, req llm.ChatRequest) (*http.Request, error) {
	wire := chatRequest{GenerationConfig: generationConfig{
		Temperature:     req.Temperature,
		MaxOutputTokens: req.MaxTokens,
		ThinkingConfig:  thinking(req.Model, req.ReasoningEffort),
		ResponseSchema:  req.ResponseSchema,
	}}
	if req.MaxTokens > 0 && wire.GenerationConfig.ThinkingConfig != nil {
		wire.GenerationConfig.MaxOutputTokens = max(req.MaxTokens+thinkingRoom, minOutputTokens)
	}
	if len(req.ResponseSchema) > 0 {
		wire.GenerationConfig.ResponseMIMEType = "application/json"
	}
	wire.SystemInstruction, wire.Contents = c.history(req)
	if len(req.Tools) > 0 {
		declarations := make([]functionDeclaration, len(req.Tools))
		for i, t := range req.Tools {
			declarations[i] = functionDeclaration{Name: t.Name, Description: t.Description, Schema: t.Parameters}
		}
		wire.Tools = []tool{{declarations}}
	}
	return c.post(ctx, req.Model, "streamGenerateContent?alt=sse", "text/event-stream", wire)
}

func isGemini25(model string) bool { return strings.HasPrefix(model, "gemini-2.5") }

// thinking asks for the thoughts and, when the user chose one, for an effort. A
// model that cannot think refuses the whole of it, so one that is no Gemini
// gets it only with an effort.
func thinking(model, effort string) *thinkingConfig {
	switch {
	case isGemini25(model):
		return &thinkingConfig{IncludeThoughts: true, Budget: budget(effort)}
	case effort != "" || strings.HasPrefix(model, "gemini-"):
		return &thinkingConfig{IncludeThoughts: true, Level: level(model, effort)}
	}
	return nil
}

func budget(effort string) int {
	if effort == "" {
		return 0
	}
	return cmp.Or(thinkingBudgets[effort], thinkingBudgets["high"])
}

// highest finds the models that know a level above high.
var highest = regexp.MustCompile(`gemini-(?:4-neon|4-hydrogen|helium)`)

// level is the effort, or the next one that the model takes:
// https://ai.google.dev/gemini-api/docs/thinking#thinking-levels.
func level(model, effort string) string {
	switch {
	case effort == "xhigh" || effort == "max":
		effort = "high"
		if highest.MatchString(model) {
			effort = "xhigh"
		}
	case effort == "minimal" && (strings.HasPrefix(model, "gemini-4-") || strings.HasPrefix(model, "gemini-3.8-") || strings.Contains(model, "-pro-")):
		effort = "low"
	case effort == "medium" && strings.HasPrefix(model, "gemini-3-pro-"):
		effort = "high"
	}
	return strings.ToUpper(effort)
}

// history returns the system instruction and the turns. Messages of one side
// that follow each other are one turn: the sides must alternate, and the
// results of a step belong together.
func (c *Client) history(req llm.ChatRequest) (system *content, turns []content) {
	turns = []content{}
	answers := map[string]functionResponse{} // to each call, by the ID that kode knows it by
	for _, m := range req.Messages {
		role, parts := "user", []any(nil)
		switch m.Role {
		case llm.RoleSystem:
			if system == nil {
				system = &content{}
			}
			system.Parts = append(system.Parts, part{Text: m.Content})
			continue
		case llm.RoleAssistant:
			role, parts = "model", c.modelParts(m, req.Model, answers)
		case llm.RoleTool:
			answer := answers[m.ToolCallID]
			key := "output"
			if m.IsError {
				key = "error"
			}
			answer.Response = map[string]string{key: m.Content}
			parts = []any{part{FunctionResponse: &answer}}
		default:
			parts = c.userParts(m)
		}
		if n := len(turns); n > 0 && turns[n-1].Role == role {
			turns[n-1].Parts = append(turns[n-1].Parts, parts...)
		} else if len(parts) > 0 {
			turns = append(turns, content{Role: role, Parts: parts})
		}
	}
	return system, turns
}

func (c *Client) userParts(m llm.Message) []any {
	var parts []any
	if m.Content != "" {
		parts = append(parts, part{Text: m.Content})
	}
	for _, img := range m.Images {
		if c.isVertex() && img.MediaType == "image/gif" {
			// Vertex AI would refuse this request and every later one.
			parts = append(parts, part{Text: "[a GIF image was left out: Vertex AI takes only PNG, JPEG and WebP]"})
			continue
		}
		parts = append(parts, part{InlineData: &blob{MIMEType: img.MediaType, Data: img.Data}})
	}
	return parts
}

// modelParts returns the parts of an answer as the model wrote them, or made
// from the message when another model did. It adds what answers its calls.
func (c *Client) modelParts(m llm.Message, model string, answers map[string]functionResponse) []any {
	if parts, ids := savedParts(m.State); len(parts) > 0 && len(ids) == len(m.ToolCalls) {
		for i, tc := range m.ToolCalls {
			answers[tc.ID] = functionResponse{ID: ids[i], Name: tc.Name}
		}
		return parts
	}
	var parts []any
	if m.Content != "" {
		parts = append(parts, part{Text: m.Content})
	}
	for i, tc := range m.ToolCalls {
		call := functionCall{ID: tc.ID, Name: llm.ToolName(tc.Name), Args: json.RawMessage(tc.Arguments)}
		if c.isVertex() {
			call.ID = "" // v1 has no such field
		}
		if !llm.ValidToolArguments(tc.Arguments) {
			call.Args = json.RawMessage("{}")
		}
		p := part{FunctionCall: &call}
		if i == 0 && !isGemini25(model) {
			p.ThoughtSignature = foreignSignature
		}
		parts = append(parts, p)
		answers[tc.ID] = functionResponse{ID: call.ID, Name: call.Name}
	}
	return parts
}

// savedParts reads the state of an answer: its parts, and the ID that the model
// gave each call, which may be none. A damaged state has no parts.
func savedParts(state *llm.ProviderState) (parts []any, ids []string) {
	if state == nil {
		return nil, nil
	}
	var raw []json.RawMessage
	if json.Unmarshal(state.Data, &raw) != nil {
		return nil, nil
	}
	for _, r := range raw {
		var p part
		if json.Unmarshal(r, &p) != nil {
			return nil, nil
		}
		if p.FunctionCall != nil {
			args := string(p.FunctionCall.Args)
			if p.FunctionCall.Name != llm.ToolName(p.FunctionCall.Name) || (args != "" && args != "null" && !llm.ValidToolArguments(args)) {
				return nil, nil
			}
			ids = append(ids, p.FunctionCall.ID)
		}
		parts = append(parts, r)
	}
	return parts, ids
}
