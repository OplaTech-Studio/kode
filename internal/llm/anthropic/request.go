package anthropic

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// maxNameBytes is the longest name that the API takes for a tool.
const maxNameBytes = 128

type cacheControl struct {
	Type string `json:"type"`
}

// block is a content block of any type that kode sends.
type block struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// Thinking is sent when it is empty too, as it is when the API shows none.
	Thinking  *string `json:"thinking,omitempty"`
	Signature string  `json:"signature,omitempty"`
	Data      string  `json:"data,omitempty"` // of redacted_thinking

	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`

	Source       *imageSource  `json:"source,omitempty"`
	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

type imageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

type wireTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema"`
	CacheControl *cacheControl   `json:"cache_control,omitempty"`
}

type wireMessage struct {
	Role    llm.Role `json:"role"`
	Content []block  `json:"content"`
}

type wireRequest struct {
	Model        string        `json:"model"`
	Tools        []wireTool    `json:"tools,omitempty"`
	System       []block       `json:"system,omitempty"`
	Messages     []wireMessage `json:"messages"`
	MaxTokens    int           `json:"max_tokens"`
	Stream       bool          `json:"stream"`
	Thinking     *wireThinking `json:"thinking,omitempty"`
	OutputConfig *outputConfig `json:"output_config,omitempty"`
}

type outputConfig struct {
	Effort string        `json:"effort,omitempty"`
	Format *outputFormat `json:"format,omitempty"`
}

type outputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

// encoder builds the messages of a request.
type encoder struct {
	messages []wireMessage
	// open is set while the last message takes more of what the user says: all
	// results of an answer have to be in the one message after it.
	open bool
	// prefix is the hash of the tools, the system prompt and the first hashed
	// messages, before any cache_control.
	prefix hash.Hash
	hashed int
	// bare is set while no thinking was added.
	bare    bool
	callIDs callIDs
}

// encodeRequest returns the body for req and what the answer to it has to
// remember. Thinking of earlier answers is in it only if withThinking.
func (c *Client) encodeRequest(req llm.ChatRequest, withThinking bool) ([]byte, sentPrefix, error) {
	out := wireRequest{Model: req.Model, Stream: true}
	out.MaxTokens, out.Thinking, out.OutputConfig = settingsFor(req)
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, encodeTool(t))
	}
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem {
			out.System = appendText(out.System, m.Content)
		}
	}
	e := encoder{prefix: sha256.New(), bare: true, callIDs: callIDs{used: map[string]bool{}, sent: map[string]string{}}}
	if err := json.NewEncoder(e.prefix).Encode([]any{out.Tools, out.System}); err != nil {
		return nil, sentPrefix{}, err
	}
	firstThinking := len(req.Messages)
	if withThinking {
		firstThinking = firstWithThinking(req.Messages)
	}
	leftOut := LeftOut(req.Messages, llm.MaxImageBytes)
	for i, m := range req.Messages {
		switch m.Role {
		case llm.RoleUser:
			e.user(userBlocks(m, leftOut)...)
		case llm.RoleTool:
			e.user(toolResult(m, e.callIDs.latest(m.ToolCallID)))
		case llm.RoleAssistant:
			if err := e.assistant(m, i >= firstThinking); err != nil {
				return nil, sentPrefix{}, err
			}
		}
	}
	sum, err := e.sum()
	if err != nil {
		return nil, sentPrefix{}, err
	}
	out.Messages = e.messages
	// A request without tools, such as one for a summary, is asked once and never
	// built upon: writing the cache would cost more and save nothing.
	if len(out.Tools) > 0 && c.cacheMode == llm.CacheModeEphemeralBlocks {
		out.markCache()
	}
	payload, err := json.Marshal(out)
	return payload, sentPrefix{Prefix: sum, Bare: e.bare}, err
}

// sum returns the hash of the request up to and with the last message.
func (e *encoder) sum() ([]byte, error) {
	for ; e.hashed < len(e.messages); e.hashed++ {
		if err := json.NewEncoder(e.prefix).Encode(e.messages[e.hashed]); err != nil {
			return nil, err
		}
	}
	return e.prefix.Sum(nil), nil
}

func (e *encoder) user(content ...block) {
	if len(content) == 0 {
		return
	}
	if !e.open {
		e.messages = append(e.messages, wireMessage{Role: llm.RoleUser})
		e.open = true
	}
	last := &e.messages[len(e.messages)-1]
	last.Content = append(last.Content, content...)
}

// assistant adds an answer in the order the model wrote it. Its thinking is
// left out when what is before it is not what the model saw, which the API
// would refuse or read as thoughts about something else.
func (e *encoder) assistant(m llm.Message, withThinking bool) error {
	e.open = false
	state := stateOf(m)
	if state.Discard {
		return nil
	}
	sum, err := e.sum()
	if err != nil {
		return err
	}
	withThinking = withThinking && bytes.Equal(state.Prefix, sum)
	var content []block
	said, thought := 0, false
	text, calls := m.Content, m.ToolCalls
	for _, p := range state.Parts {
		switch {
		case p.Thinking != nil:
			if withThinking {
				content = append(content, *p.Thinking)
				thought = true
			}
			continue
		case p.Text > 0:
			before := len(content)
			content = appendText(content, text[:p.Text])
			text = text[p.Text:]
			// Thinking after text that is left out was made with it.
			withThinking = withThinking && len(content) > before
		default:
			content = append(content, toolUse(calls[0], e.callIDs.next(calls[0].ID)))
			calls = calls[1:]
		}
		said = len(content)
	}
	if said == 0 {
		return nil // nothing but thinking, which the API takes only before more
	}
	e.messages = append(e.messages, wireMessage{Role: llm.RoleAssistant, Content: content})
	e.bare = e.bare && !thought
	return nil
}

// markCache puts a breakpoint at the end of the system prompt, of the last
// message and of the user message before it. That one is where the last request
// ended: the API looks only 20 blocks back from a breakpoint for what it has
// cached, and a step may add more. Without breakpoints every step pays for the
// whole history again; a write costs a quarter more than input, once, and every
// later read a tenth or less.
func (r *wireRequest) markCache() {
	mark := &cacheControl{Type: "ephemeral"}
	if n := len(r.System); n > 0 {
		r.System[n-1].CacheControl = mark
	} else {
		r.Tools[len(r.Tools)-1].CacheControl = mark
	}
	for i, left := len(r.Messages)-1, 2; i >= 0 && left > 0; i-- {
		if m := r.Messages[i]; m.Role == llm.RoleUser {
			m.Content[len(m.Content)-1].CacheControl = mark
			left--
		}
	}
}

// appendText leaves out text that is blank, which the API refuses.
func appendText(content []block, text string) []block {
	if strings.TrimSpace(text) == "" {
		return content
	}
	return append(content, block{Type: "text", Text: text})
}

func userBlocks(m llm.Message, leftOut func(llm.Image) string) []block {
	var content []block
	for _, img := range m.Images {
		if note := leftOut(img); note != "" {
			content = append(content, block{Type: "text", Text: note})
			continue
		}
		content = append(content, block{Type: "image", Source: &imageSource{Type: "base64", MediaType: img.MediaType, Data: img.Data}})
	}
	return appendText(content, m.Content)
}

func toolResult(m llm.Message, id string) block {
	out := block{Type: "tool_result", ToolUseID: id, Content: m.Content, IsError: m.IsError}
	if strings.TrimSpace(m.Content) == "" {
		out.Content = ""
		if m.IsError {
			out.Content = "the tool failed without a message" // the API refuses an error that says nothing
		}
	}
	return out
}

func toolUse(tc llm.ToolCall, id string) block {
	input := json.RawMessage(`{}`)
	if llm.ValidToolArguments(tc.Arguments) {
		input = json.RawMessage(tc.Arguments)
	}
	return block{Type: "tool_use", ID: id, Name: wireName(tc.Name), Input: input}
}

// wireName makes a name or an ID one that the API takes. Those of other
// providers may have characters it refuses.
func wireName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, s)
	return cmp.Or(s[:min(len(s), maxNameBytes)], "_")
}

// callIDs gives each tool call of a request an ID of its own: some providers
// count from 0 in every answer.
type callIDs struct {
	used map[string]bool
	sent map[string]string // the ID of the latest call by the one in the history
}

func (c *callIDs) next(id string) string {
	name := wireName(id)
	out := name
	for n := 2; c.used[out]; n++ {
		out = name + "_" + strconv.Itoa(n)
	}
	c.used[out] = true
	c.sent[id] = out
	return out
}

func (c *callIDs) latest(id string) string { return cmp.Or(c.sent[id], wireName(id)) }

// encodeTool moves the keywords that the API refuses at the top of a schema
// into the description, as the schema of an MCP tool may have them.
func encodeTool(t llm.ToolSpec) wireTool {
	out := wireTool{Name: t.Name, Description: t.Description, InputSchema: t.Parameters}
	if len(t.Parameters) == 0 {
		out.InputSchema = json.RawMessage(`{"type":"object"}`)
	}
	var schema map[string]json.RawMessage
	if json.Unmarshal(t.Parameters, &schema) != nil {
		return out
	}
	moved := map[string]json.RawMessage{}
	for _, keyword := range []string{"oneOf", "anyOf", "allOf"} {
		if v, ok := schema[keyword]; ok {
			moved[keyword] = v
			delete(schema, keyword)
		}
	}
	if len(moved) == 0 {
		return out
	}
	// Both are maps of JSON that was read before.
	rest, _ := json.Marshal(schema)
	rule, _ := json.Marshal(moved)
	out.InputSchema = rest
	out.Description = strings.TrimSpace(fmt.Sprintf("%s\nIts input must match this JSON Schema too: %s", t.Description, rule))
	return out
}

// CloseObjects returns the schema with every object that lists its properties
// closed to others, which the API demands. The properties keep their order,
// because the answer follows it.
func CloseObjects(schema json.RawMessage) json.RawMessage {
	schema = bytes.TrimSpace(schema)
	dec := json.NewDecoder(bytes.NewReader(schema))
	if open, err := dec.Token(); err != nil || open != json.Delim('{') && open != json.Delim('[') {
		return schema
	}
	var object map[string]json.RawMessage
	_ = json.Unmarshal(schema, &object) // stays nil for a list
	out := schema[:1:1]
	for dec.More() {
		if len(out) > 1 {
			out = append(out, ',')
		}
		if object != nil {
			key, err := dec.Token()
			if err != nil {
				return schema
			}
			name, _ := json.Marshal(key)
			out = append(append(out, name...), ':')
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return schema
		}
		out = append(out, CloseObjects(value)...)
	}
	if string(object["type"]) == `"object"` && object["properties"] != nil && object["additionalProperties"] == nil {
		out = append(out, `,"additionalProperties":false`...)
	}
	return append(out, schema[len(schema)-1])
}
