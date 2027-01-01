// Package openai implements llm.Client over standard OpenAI-compatible HTTP/SSE
// endpoints, Azure OpenAI included, without external vendor SDK dependencies.
package openai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

const maxEphemeralCacheHints = 4

// Options configures an OpenAI-compatible Client.
type Options struct {
	stream.Endpoint
	CacheMode llm.CacheMode
	// SendReasoning is "always", "never" or, for anything else, up to the model:
	// see config.ProviderConfig. It holds for every assistant message, so a sent
	// message never changes bytes later.
	SendReasoning string
	// APIVersion picks the older API of Azure; see config.ProviderConfig.
	APIVersion string
}

// Client speaks /chat/completions (streaming SSE) and /embeddings over httpclient.
type Client struct {
	endpoint      *stream.Endpoint
	cacheMode     llm.CacheMode
	sendReasoning string
	apiVersion    string
}

// NewClient constructs an OpenAI-compatible Client.
func NewClient(opts Options) *Client {
	return &Client{
		endpoint:      stream.New(opts.Endpoint),
		cacheMode:     opts.CacheMode,
		sendReasoning: opts.SendReasoning,
		apiVersion:    opts.APIVersion,
	}
}

func (c *Client) isAzure() bool { return c.endpoint.Protocol == config.ProtocolAzure }

func (c *Client) isDeepSeek() bool { return c.endpoint.Protocol == config.ProtocolDeepSeek }

// sendsReasoning reports whether model gets back what it thought. The makers of
// these ask for it between the steps of a tool loop:
// https://api-docs.deepseek.com/guides/thinking_mode,
// https://docs.z.ai/guides/capabilities/thinking-mode and
// https://platform.kimi.ai/docs/guide/use-thinking-models, read on 2026-12-26.
func (c *Client) sendsReasoning(model string) bool {
	switch c.sendReasoning {
	case "always":
		return true
	case "never":
		return false
	}
	return slices.ContainsFunc([]string{"deepseek", "glm-", "kimi-"}, func(family string) bool {
		return strings.Contains(strings.ToLower(model), family)
	})
}

// url is where path, such as /chat/completions, is for model. On Azure the
// model is the name of a deployment. The v1 API takes it in the body, as OpenAI
// does, and the older one in the URL, next to a version of the API.
func (c *Client) url(path, model string) string {
	base := c.endpoint.BaseURL
	if !c.isAzure() {
		return base + path
	}
	base = strings.TrimSuffix(base, "/openai/v1") // the URL that Azure shows ends in it
	if c.apiVersion == "" {
		return base + "/openai/v1" + path
	}
	return base + "/openai/deployments/" + url.PathEscape(model) + path + "?api-version=" + url.QueryEscape(c.apiVersion)
}

// header holds the key as the endpoint takes it.
func (c *Client) header() http.Header {
	h := http.Header{}
	switch key := c.endpoint.APIKey; {
	case key.IsEmpty():
	case c.isAzure():
		h.Set("Api-Key", key.Value())
	default:
		h.Set("Authorization", "Bearer "+key.Value())
	}
	return h
}

// StreamChat streams an assistant turn over SSE, which must end with [DONE] or at least come to
// the reason why the model stopped.
func (c *Client) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	return c.endpoint.Chat(ctx, req, onEvent, c.chatRequest, func(body io.Reader, reply *stream.Reply) error {
		var signed *signatures
		if isGemini(req.Model) {
			signed = &signatures{}
		}
		return decodeChat(body, reply, signed)
	})
}

func (c *Client) chatRequest(ctx context.Context, req llm.ChatRequest) (*http.Request, error) {
	payload, err := c.encodeChatRequest(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := stream.Post(ctx, c.url("/chat/completions", req.Model), "text/event-stream", c.header(), payload)
	if err != nil {
		return nil, fmt.Errorf("build chat request: %w", err)
	}
	return httpReq, nil
}

// decodeChat reads an answer, and into signed what its model needs back with it, nil for one
// that needs nothing.
func decodeChat(body io.Reader, reply *stream.Reply, signed *signatures) error {
	scanner := httpclient.NewSSEScanner(body, stream.MaxFrameBytes)
	for scanner.Next() {
		rawFrame := strings.TrimSpace(scanner.Event().Data)
		if rawFrame == "" {
			continue
		}
		var chunk wireStreamChunk
		if err := json.Unmarshal([]byte(rawFrame), &chunk); err != nil {
			return fmt.Errorf("%w: decode sse json chunk: %w", llm.ErrGarbled, err)
		}
		if err := chunk.addTo(reply, signed); err != nil {
			return err
		}
	}
	if err := reply.EndedBy(scanner.Err()); err != nil || signed == nil {
		return err
	}
	var err error
	reply.State, err = signed.state()
	return err
}

func (chunk wireStreamChunk) addTo(reply *stream.Reply, signed *signatures) error {
	if raw := bytes.TrimSpace(chunk.Error); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		return reply.Fail(stream.StatusCode(raw), raw)
	}
	if chunk.Usage != nil {
		usage := normalizeWireUsage(*chunk.Usage)
		if had := reply.Usage; had != nil { // some gateways send it in parts
			usage.InputTokens, usage.CachedInputTokens = max(usage.InputTokens, had.InputTokens), max(usage.CachedInputTokens, had.CachedInputTokens)
			usage.OutputTokens = max(usage.OutputTokens, had.OutputTokens)
			usage.ReportedCostUSD, usage.HasReportedCost = max(usage.ReportedCostUSD, had.ReportedCostUSD), usage.HasReportedCost || had.HasReportedCost
		}
		reply.Usage = &usage
	}
	for _, choice := range chunk.Choices {
		if choice.FinishReason != "" {
			if err := finish(reply, choice.FinishReason); err != nil {
				return err
			}
		}
		if signed != nil {
			if err := signed.add(reply, choice.Delta); err != nil {
				return err
			}
		}
		for _, tc := range choice.Delta.ToolCalls {
			if err := reply.AddToolCall(stream.ToolCallDelta{
				Index: tc.Index, ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments,
			}); err != nil {
				return err
			}
		}
		if err := reply.Emit(llm.StreamEvent{
			TextDelta:      choice.Delta.Content.text + choice.Delta.Refusal,
			ReasoningDelta: cmp.Or(choice.Delta.ReasoningContent, choice.Delta.Reasoning, choice.Delta.Content.thinking),
		}); err != nil {
			return err
		}
	}
	return nil
}

// Embed requests vector embeddings for inputs from POST /embeddings.
func (c *Client) Embed(ctx context.Context, model string, inputs []string) ([][]float32, error) {
	vecs, _, err := c.EmbedWithUsage(ctx, model, inputs)
	return vecs, err
}

// EmbedWithUsage is Embed that also returns the usage object of the response.
func (c *Client) EmbedWithUsage(ctx context.Context, model string, inputs []string) ([][]float32, llm.TokenUsage, error) {
	if len(inputs) == 0 {
		return [][]float32{}, llm.TokenUsage{}, nil
	}
	encoded, err := json.Marshal(struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{
		Model: model,
		Input: inputs,
	})
	if err != nil {
		return nil, llm.TokenUsage{}, fmt.Errorf("marshal embeddings request: %w", err)
	}

	var respPayload struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage *wireUsage `json:"usage"`
	}
	err = c.endpoint.Embed(ctx, model, &respPayload, func(ctx context.Context) (*http.Request, error) {
		req, err := stream.Post(ctx, c.url("/embeddings", model), "application/json", c.header(), encoded)
		if err != nil {
			return nil, fmt.Errorf("build embeddings request: %w", err)
		}
		return req, nil
	})
	if err != nil {
		return nil, llm.TokenUsage{}, err
	}

	var usage llm.TokenUsage
	if respPayload.Usage != nil {
		usage = normalizeWireUsage(*respPayload.Usage)
	}
	if len(respPayload.Data) != len(inputs) {
		return nil, usage, fmt.Errorf("embeddings count mismatch: got %d, want %d", len(respPayload.Data), len(inputs))
	}
	// Place each vector by its index; a duplicate or out-of-range index would
	// otherwise pair a vector with the wrong input.
	out := make([][]float32, len(inputs))
	for _, item := range respPayload.Data {
		if item.Index < 0 || item.Index >= len(out) || out[item.Index] != nil {
			return nil, usage, fmt.Errorf("embeddings response has a missing, duplicate or out-of-range index %d", item.Index)
		}
		out[item.Index] = item.Embedding
	}
	return out, usage, nil
}

type cacheControl struct {
	Type string `json:"type"`
}

type wireContentBlock struct {
	Type         string        `json:"type"`
	Text         string        `json:"text"`
	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

// wireImagePart is an image_url content part carrying the image as a data URL.
type wireImagePart struct {
	Type         string        `json:"type"`
	ImageURL     wireImageURL  `json:"image_url"`
	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

type wireImageURL struct {
	URL string `json:"url"`
}

type wireToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireToolCall struct {
	ID           string               `json:"id"`
	Type         string               `json:"type"`
	Function     wireToolCallFunction `json:"function"`
	ExtraContent json.RawMessage      `json:"extra_content,omitempty"`
}

type wireMessage struct {
	Role             llm.Role          `json:"role"`
	Content          any               `json:"content,omitempty"`
	ReasoningContent *string           `json:"reasoning_content,omitempty"`
	ReasoningDetails []json.RawMessage `json:"reasoning_details,omitempty"`
	ToolCalls        []wireToolCall    `json:"tool_calls,omitempty"`
	ToolCallID       string            `json:"tool_call_id,omitempty"`
}

type wireToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type wireTool struct {
	Type         string           `json:"type"`
	Function     wireToolFunction `json:"function"`
	CacheControl *cacheControl    `json:"cache_control,omitempty"`
}

type wireStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireChatRequest struct {
	Model         string            `json:"model"`
	Messages      []wireMessage     `json:"messages"`
	Tools         []wireTool        `json:"tools,omitempty"`
	Stream        bool              `json:"stream"`
	StreamOptions wireStreamOptions `json:"stream_options"`
	Temperature   *float64          `json:"temperature,omitempty"`
	MaxTokens     int               `json:"max_tokens,omitempty"`
	// Sent only when the user chose a level, so providers without it never
	// see an unknown field.
	ReasoningEffort string              `json:"reasoning_effort,omitempty"`
	Thinking        *wireThinking       `json:"thinking,omitempty"`
	ResponseFormat  *wireResponseFormat `json:"response_format,omitempty"`
}

// wireThinking is how DeepSeek is told not to think.
type wireThinking struct {
	Type string `json:"type"`
}

type wireResponseFormat struct {
	Type       string         `json:"type"`
	JSONSchema wireJSONSchema `json:"json_schema"`
}

type wireJSONSchema struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}

func responseFormat(schema json.RawMessage) *wireResponseFormat {
	if len(schema) == 0 {
		return nil
	}
	return &wireResponseFormat{Type: "json_schema", JSONSchema: wireJSONSchema{Name: "answer", Schema: schema}}
}

func (c *Client) encodeChatRequest(req llm.ChatRequest) ([]byte, error) {
	ephemeral := c.cacheMode == llm.CacheModeEphemeralBlocks
	usedHints := 0

	tools := make([]wireTool, len(req.Tools))
	for i, t := range req.Tools {
		params := t.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object"}`)
		}
		wt := wireTool{
			Type: "function",
			Function: wireToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			},
		}
		if ephemeral && i == len(req.Tools)-1 && usedHints < maxEphemeralCacheHints {
			wt.CacheControl = &cacheControl{Type: "ephemeral"}
			usedHints++
		}
		tools[i] = wt
	}

	var breakpointIdx map[int]bool
	if ephemeral {
		breakpointIdx = cacheBreakpoints(req.Messages, maxEphemeralCacheHints-usedHints)
	}

	msgs := make([]wireMessage, len(req.Messages))
	for i, m := range req.Messages {
		signed := signaturesOf(m, req.Model)
		wm := wireMessage{
			Role:             m.Role,
			ReasoningContent: c.reasoningOf(m, req.Model),
			ReasoningDetails: signed.Details,
			ToolCallID:       c.callID(m.ToolCallID),
		}
		if len(m.ToolCalls) > 0 {
			wm.ToolCalls = make([]wireToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				wm.ToolCalls[j] = wireToolCall{
					ID:   c.callID(tc.ID),
					Type: "function",
					Function: wireToolCallFunction{
						Name:      llm.ToolName(tc.Name),
						Arguments: replayArguments(tc.Arguments),
					},
					ExtraContent: signed.Calls[tc.ID],
				}
			}
		}
		if len(m.Images) > 0 {
			wm.Content = contentWithImages(m, breakpointIdx[i])
		} else if breakpointIdx[i] {
			wm.Content = []wireContentBlock{
				{
					Type:         "text",
					Text:         m.Content,
					CacheControl: &cacheControl{Type: "ephemeral"},
				},
			}
		} else if m.Content != "" || len(m.ToolCalls) == 0 {
			wm.Content = m.Content
		}
		msgs[i] = wm
	}

	wireReq := wireChatRequest{
		Model:           req.Model,
		Messages:        msgs,
		Tools:           tools,
		Stream:          true,
		StreamOptions:   wireStreamOptions{IncludeUsage: true},
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		ReasoningEffort: req.ReasoningEffort,
		ResponseFormat:  responseFormat(req.ResponseSchema),
	}
	if c.isDeepSeek() {
		wireReq.ResponseFormat = nil // it has no format for a schema and refuses it
		if req.ReasoningEffort == "none" {
			wireReq.ReasoningEffort, wireReq.Thinking = "", &wireThinking{Type: "disabled"}
		}
	}
	encoded, err := json.Marshal(wireReq)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}
	return encoded, nil
}

// cacheBreakpoints picks the messages after which the provider caches, at most
// left of them: the system messages, the last message, so that a long tool loop
// caches up to its latest step, and the one where the last request ended. A
// provider looks only some 20 blocks back from a breakpoint for what it has
// cached, and a step may add more.
func cacheBreakpoints(messages []llm.Message, left int) map[int]bool {
	picked := make(map[int]bool)
	for i, m := range messages {
		if m.Role == llm.RoleSystem && m.Content != "" && left > 1 {
			picked[i] = true
			left--
		}
	}
	rolling, answered := 0, false
	for i := len(messages) - 1; i >= 0 && rolling < min(2, left); i-- {
		switch m := messages[i]; {
		case rolling == 1 && m.Role == llm.RoleAssistant:
			answered = true // the last request ended before this
		case m.Role == llm.RoleSystem || m.Content == "" || rolling == 1 && !answered:
		default:
			picked[i] = true
			rolling++
		}
	}
	return picked
}

// contentWithImages builds the content array of a message with images: its
// text first, then one image_url part per image in order. A cache breakpoint
// goes on the last part, so the cached prefix covers the whole message.
func contentWithImages(m llm.Message, breakpoint bool) []any {
	parts := make([]any, 0, 1+len(m.Images))
	if m.Content != "" {
		parts = append(parts, wireContentBlock{Type: "text", Text: m.Content})
	}
	for _, img := range m.Images {
		parts = append(parts, wireImagePart{
			Type:     "image_url",
			ImageURL: wireImageURL{URL: "data:" + img.MediaType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)},
		})
	}
	if breakpoint {
		last := parts[len(parts)-1].(wireImagePart)
		last.CacheControl = &cacheControl{Type: "ephemeral"}
		parts[len(parts)-1] = last
	}
	return parts
}

type wireToolCallDelta struct {
	Index        int                  `json:"index"`
	ID           string               `json:"id"`
	Function     wireToolCallFunction `json:"function"`
	ExtraContent json.RawMessage      `json:"extra_content"`
}

type wireDelta struct {
	Content          deltaText           `json:"content"`
	Refusal          string              `json:"refusal"`
	ReasoningContent string              `json:"reasoning_content"`
	Reasoning        string              `json:"reasoning"`
	ReasoningDetails []json.RawMessage   `json:"reasoning_details"`
	ToolCalls        []wireToolCallDelta `json:"tool_calls"`
}

type wireStreamChunk struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		FinishReason string    `json:"finish_reason"`
		Delta        wireDelta `json:"delta"`
	} `json:"choices"`
	Usage *wireUsage `json:"usage"`
}

type wireUsage struct {
	PromptTokens        int      `json:"prompt_tokens"`
	CompletionTokens    int      `json:"completion_tokens"`
	PromptCacheHit      int      `json:"prompt_cache_hit_tokens"`
	CacheReadInput      int      `json:"cache_read_input_tokens"`
	Cost                *float64 `json:"cost"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func normalizeWireUsage(u wireUsage) llm.TokenUsage {
	cached := u.PromptTokensDetails.CachedTokens
	if cached == 0 {
		cached = max(u.PromptCacheHit, u.CacheReadInput)
	}
	cached = min(max(0, cached), max(0, u.PromptTokens))

	out := llm.TokenUsage{
		InputTokens:       max(0, u.PromptTokens),
		CachedInputTokens: cached,
		OutputTokens:      max(0, u.CompletionTokens),
	}
	if u.Cost != nil && *u.Cost >= 0 {
		out.ReportedCostUSD = *u.Cost
		out.HasReportedCost = true
	}
	return out
}

// replayArguments sends invalid arguments back as {}: the call was answered
// with an error, and some providers reject a request whose history holds
// arguments that are not a JSON object.
func replayArguments(raw string) string {
	if llm.ValidToolArguments(raw) {
		return raw
	}
	return "{}"
}
