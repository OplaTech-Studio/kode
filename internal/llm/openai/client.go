// Package openai implements llm.Client over standard OpenAI-compatible HTTP/SSE
// endpoints without external vendor SDK dependencies.
package openai

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

const (
	defaultIdleTimeout     = 300 * time.Second
	maxErrorBodyBytes      = 64 * 1024
	maxErrorSnippetRunes   = 256
	maxSSEFrameBytes       = 4 << 20 // 4 MiB
	maxToolCallsPerTurn    = 128
	maxResponseBytes       = 16 << 20 // text + reasoning + tool arguments of one turn
	maxEphemeralCacheHints = 4
)

// Options configures an OpenAI-compatible Client.
type Options struct {
	BaseURL        string
	APIKey         config.Secret
	APIKeyEnv      string // named in the error when the key is missing
	CacheMode      llm.CacheMode
	HTTPClient     *httpclient.Client
	IdleTimeout    time.Duration
	MaxRetries     int
	RetryBaseDelay time.Duration
	RetryMaxDelay  time.Duration
	// SendReasoning replays reasoning_content on every assistant message when
	// true and never when false, so a sent message never changes bytes later.
	SendReasoning bool
}

// Client speaks /chat/completions (streaming SSE) and /embeddings over httpclient.
type Client struct {
	baseURL        string
	apiKey         config.Secret
	apiKeyEnv      string
	cacheMode      llm.CacheMode
	httpClient     *httpclient.Client
	idleTimeout    time.Duration
	maxRetries     int
	retryBaseDelay time.Duration
	retryMaxDelay  time.Duration
	sendReasoning  bool
}

// NewClient constructs an OpenAI-compatible Client.
func NewClient(opts Options) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		hc = httpclient.New()
	}
	idle := opts.IdleTimeout
	if idle <= 0 {
		idle = defaultIdleTimeout
	}
	maxRetries := opts.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 3
	}
	cacheMode := opts.CacheMode
	if cacheMode == "" {
		cacheMode = llm.CacheModeNone
	}
	return &Client{
		baseURL:        strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/"),
		apiKey:         opts.APIKey,
		apiKeyEnv:      opts.APIKeyEnv,
		cacheMode:      cacheMode,
		httpClient:     hc,
		idleTimeout:    idle,
		maxRetries:     maxRetries,
		retryBaseDelay: opts.RetryBaseDelay,
		retryMaxDelay:  opts.RetryMaxDelay,
		sendReasoning:  opts.SendReasoning,
	}
}

// StreamChat streams an assistant turn over SSE, enforcing strict [DONE] termination,
// Content-Type verification, mid-stream error detection, idle watchdog cancellation,
// and pre-first-event-only retries.
func (c *Client) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	if err := c.checkAPIKey(); err != nil {
		return llm.ChatResponse{}, err
	}
	payloadBytes, err := c.encodeChatRequest(req)
	if err != nil {
		return llm.ChatResponse{}, err
	}

	var finalResp llm.ChatResponse
	emittedAny := false

	retryOpts := []httpclient.RetryOption{
		httpclient.WithMaxAttempts(c.maxRetries),
		httpclient.WithRetryIf(func(err error) bool {
			if emittedAny {
				return false
			}
			return httpclient.IsRetryableError(err)
		}),
	}
	if c.retryBaseDelay > 0 {
		retryOpts = append(retryOpts, httpclient.WithBaseDelay(c.retryBaseDelay))
	}
	if c.retryMaxDelay > 0 {
		retryOpts = append(retryOpts, httpclient.WithMaxDelay(c.retryMaxDelay))
	}
	if notify := llm.RetryNoticeFromContext(ctx); notify != nil {
		retryOpts = append(retryOpts, httpclient.WithOnRetry(notify))
	}

	err = httpclient.Retry(ctx, func(attemptCtx context.Context) error {
		resp, attemptErr := c.streamOnce(attemptCtx, payloadBytes, func(ev llm.StreamEvent) error {
			if ev.TextDelta != "" || ev.ReasoningDelta != "" {
				emittedAny = true
			}
			if onEvent != nil {
				return onEvent(ev)
			}
			return nil
		}, &emittedAny)
		if attemptErr != nil {
			return attemptErr
		}
		finalResp = resp
		return nil
	}, retryOpts...)
	if err != nil {
		return llm.ChatResponse{}, apiError(ctx, err, req.Model)
	}
	return finalResp, nil
}

// apiError turns a non-2xx answer into an *llm.APIError that prints only the
// provider's message, and writes the full body to the log file.
func apiError(ctx context.Context, err error, model string) error {
	status, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok {
		return err
	}
	logging.FromContext(ctx).Warn("model API error",
		zap.Int("status", status.StatusCode),
		zap.String("model", model),
		zap.String("body", status.Body),
	)
	return llm.NewAPIError(status, model)
}

func (c *Client) streamOnce(
	ctx context.Context,
	payloadBytes []byte,
	emit func(llm.StreamEvent) error,
	emittedAny *bool,
) (llm.ChatResponse, error) {
	reqCtx, cancelReq := context.WithCancelCause(ctx)
	defer cancelReq(nil)

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(payloadBytes))
	if err != nil {
		return llm.ChatResponse{}, fmt.Errorf("build chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if !c.apiKey.IsEmpty() {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey.Value())
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return llm.ChatResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// The whole bounded body: StreamChat parses the message out of it
		// and logs it; a cut body is no longer valid JSON.
			RetryAfter: httpclient.RetryAfter(resp.Header),
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return llm.ChatResponse{}, &httpclient.StatusError{
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(body)),
		}
	}

	if err := verifyEventStreamContentType(resp.Header.Get("Content-Type")); err != nil {
		return llm.ChatResponse{}, err
	}

	watchdog := newIdleWatchdogReader(resp.Body, c.idleTimeout, func() {
		cancelReq(llm.ErrStreamIdleTimeout)
	})
	defer watchdog.Stop()

	scanner := httpclient.NewSSEScanner(watchdog, maxSSEFrameBytes)

	var textBuf strings.Builder
	var reasoningBuf strings.Builder
	var finishReason string
	var usage llm.TokenUsage
	hasUsage := false
	toolAccum := make(map[int]*toolCallBuilder)
	// Each frame is capped by the scanner; this caps the whole turn so a server
	// that never stops cannot grow the answer without bound.
	received := 0
	grow := func(n int) error {
		received += n
		if received > maxResponseBytes {
			return fmt.Errorf("assistant response exceeds %d bytes", maxResponseBytes)
		}
		return nil
	}

	for scanner.Next() {
		rawFrame := strings.TrimSpace(scanner.Event().Data)
		if rawFrame == "" {
			continue
		}

		var chunk wireStreamChunk
		if err := json.Unmarshal([]byte(rawFrame), &chunk); err != nil {
			return llm.ChatResponse{}, fmt.Errorf("decode sse json chunk: %w", err)
		}

		if streamErr := extractMidStreamError(chunk.Error); streamErr != nil {
			*emittedAny = true
			return llm.ChatResponse{}, streamErr
		}

		if chunk.Usage != nil {
			usage = normalizeWireUsage(*chunk.Usage)
			hasUsage = true
		}

		for _, choice := range chunk.Choices {
			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
			}
			reasoningDelta := choice.Delta.ReasoningContent
			if reasoningDelta == "" {
				reasoningDelta = choice.Delta.Reasoning
			}
			textDelta := choice.Delta.Content
			if err := grow(len(textDelta) + len(reasoningDelta)); err != nil {
				return llm.ChatResponse{}, err
			}

			if textDelta != "" {
				textBuf.WriteString(textDelta)
			}
			if reasoningDelta != "" {
				reasoningBuf.WriteString(reasoningDelta)
			}

			for _, tc := range choice.Delta.ToolCalls {
				*emittedAny = true
				if tc.Index < 0 || tc.Index >= maxToolCallsPerTurn {
					return llm.ChatResponse{}, fmt.Errorf("tool call index %d out of bounds [0, %d)", tc.Index, maxToolCallsPerTurn)
				}
				b, exists := toolAccum[tc.Index]
				if !exists {
					b = &toolCallBuilder{index: tc.Index}
					toolAccum[tc.Index] = b
				}
				if err := grow(len(tc.Function.Arguments)); err != nil {
					return llm.ChatResponse{}, err
				}
				if tc.ID != "" {
					b.id = tc.ID
				}
				// OpenAI sends the name once; some compatible proxies repeat it in
				// every delta, so keep the first instead of concatenating.
				if b.name == "" {
					b.name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					b.args.WriteString(tc.Function.Arguments)
				}
			}

			if textDelta != "" || reasoningDelta != "" {
				if err := emit(llm.StreamEvent{
					TextDelta:      textDelta,
					ReasoningDelta: reasoningDelta,
				}); err != nil {
					return llm.ChatResponse{}, err
				}
			}
		}
	}

	if scanErr := scanner.Err(); scanErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return llm.ChatResponse{}, ctxErr
		}
		if errors.Is(context.Cause(reqCtx), llm.ErrStreamIdleTimeout) {
			return llm.ChatResponse{}, llm.ErrStreamIdleTimeout
		}
		return llm.ChatResponse{}, scanErr
	}
	if !scanner.Done() {
		return llm.ChatResponse{}, io.ErrUnexpectedEOF
	}

	assembledCalls, err := finalizeToolCalls(toolAccum)
	if err != nil {
		return llm.ChatResponse{}, err
	}

	return llm.ChatResponse{
		Message: llm.Message{
			Role:             llm.RoleAssistant,
			Content:          textBuf.String(),
			ReasoningContent: reasoningBuf.String(),
			ToolCalls:        assembledCalls,
		},
		FinishReason: finishReason,
		Usage:        usage,
		HasUsage:     hasUsage,
	}, nil
}

// Embed requests vector embeddings for inputs from POST /embeddings.
func (c *Client) Embed(ctx context.Context, model string, inputs []string) ([][]float32, error) {
	vecs, _, err := c.EmbedWithUsage(ctx, model, inputs)
	return vecs, err
}

// EmbedWithUsage is Embed that also returns the usage object of the response.
func (c *Client) EmbedWithUsage(ctx context.Context, model string, inputs []string) ([][]float32, llm.TokenUsage, error) {
	if err := c.checkAPIKey(); err != nil {
		return nil, llm.TokenUsage{}, err
	}
	if len(inputs) == 0 {
		return [][]float32{}, llm.TokenUsage{}, nil
	}

	reqPayload := struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{
		Model: model,
		Input: inputs,
	}

	var respPayload struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage *wireUsage `json:"usage"`
	}

	retryOpts := []httpclient.RetryOption{
		httpclient.WithMaxAttempts(c.maxRetries),
		httpclient.WithRetryIf(httpclient.IsRetryableError),
	}
	if c.retryBaseDelay > 0 {
		retryOpts = append(retryOpts, httpclient.WithBaseDelay(c.retryBaseDelay))
	}
	if c.retryMaxDelay > 0 {
		retryOpts = append(retryOpts, httpclient.WithMaxDelay(c.retryMaxDelay))
	}

	err := httpclient.Retry(ctx, func(attemptCtx context.Context) error {
		encoded, marshalErr := json.Marshal(reqPayload)
		if marshalErr != nil {
			return fmt.Errorf("marshal embeddings request: %w", marshalErr)
		}
		httpReq, buildErr := http.NewRequestWithContext(attemptCtx, http.MethodPost, c.baseURL+"/embeddings", bytes.NewReader(encoded))
		if buildErr != nil {
			return fmt.Errorf("build embeddings request: %w", buildErr)
		}
				RetryAfter: httpclient.RetryAfter(resp.Header),
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "application/json")
		if !c.apiKey.IsEmpty() {
			httpReq.Header.Set("Authorization", "Bearer "+c.apiKey.Value())
		}

		resp, doErr := c.httpClient.Do(httpReq)
		if doErr != nil {
			return doErr
		}
		defer func() { _ = resp.Body.Close() }()

		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if readErr != nil {
			return fmt.Errorf("read embeddings response: %w", readErr)
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			return &httpclient.StatusError{
				StatusCode: resp.StatusCode,
				Body:       strings.TrimSpace(string(data[:min(len(data), maxErrorBodyBytes)])),
			}
		}
		if unmarshalErr := json.Unmarshal(data, &respPayload); unmarshalErr != nil {
			return fmt.Errorf("decode embeddings response: %w", unmarshalErr)
		}
		return nil
	}, retryOpts...)
	if err != nil {
		return nil, llm.TokenUsage{}, apiError(ctx, err, model)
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
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function wireToolCallFunction `json:"function"`
}

type wireMessage struct {
	Role             llm.Role       `json:"role"`
	Content          any            `json:"content,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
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
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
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

	breakpointIdx := make(map[int]bool)
	if ephemeral {
		for i, m := range req.Messages {
			if m.Role == llm.RoleSystem && m.Content != "" && usedHints < maxEphemeralCacheHints-1 {
				breakpointIdx[i] = true
				usedHints++
			}
		}
		// Place one rolling breakpoint on the last non-system message with non-empty
		// text, tool results included (their content takes text blocks too), so a
		// long tool loop caches up to its latest step and not only to the prompt.
		for i := len(req.Messages) - 1; i >= 0 && usedHints < maxEphemeralCacheHints; i-- {
			m := req.Messages[i]
			if m.Role != llm.RoleSystem && m.Content != "" {
				breakpointIdx[i] = true
				break
			}
		}
	}

	msgs := make([]wireMessage, len(req.Messages))
	for i, m := range req.Messages {
		wm := wireMessage{
			Role:       m.Role,
			ToolCallID: m.ToolCallID,
		}
		// All or nothing per provider: replaying reasoning only for the current
		// tool loop would change an assistant message's bytes once the next user
		// message arrives, and miss the prompt cache from there on.
		if c.sendReasoning {
			wm.ReasoningContent = m.ReasoningContent
		}
		if len(m.ToolCalls) > 0 {
			wm.ToolCalls = make([]wireToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				wm.ToolCalls[j] = wireToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: wireToolCallFunction{
						Name:      tc.Name,
						Arguments: replayArguments(tc.Arguments),
					},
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
	}
	encoded, err := json.Marshal(wireReq)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}
	return encoded, nil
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

type wireStreamChunk struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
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

func verifyEventStreamContentType(rawHeader string) error {
	mediaType, _, err := mime.ParseMediaType(rawHeader)
	if err != nil || !strings.EqualFold(mediaType, "text/event-stream") {
		return fmt.Errorf("%w: got %q", llm.ErrInvalidStreamContentType, rawHeader)
	}
	return nil
}

func extractMidStreamError(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var parsed struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err == nil && parsed.Message != "" {
		return fmt.Errorf("upstream stream error: %s", truncateRunes(parsed.Message, maxErrorSnippetRunes))
	}
	return fmt.Errorf("upstream stream error: %s", truncateRunes(string(trimmed), maxErrorSnippetRunes))
}

type toolCallBuilder struct {
	index int
	id    string
	name  string
	args  strings.Builder
}

func finalizeToolCalls(accum map[int]*toolCallBuilder) ([]llm.ToolCall, error) {
	if len(accum) == 0 {
		return nil, nil
	}
	builders := make([]*toolCallBuilder, 0, len(accum))
	for _, b := range accum {
		builders = append(builders, b)
	}
	slices.SortFunc(builders, func(a, b *toolCallBuilder) int {
		return cmp.Compare(a.index, b.index)
	})

	calls := make([]llm.ToolCall, len(builders))
	seen := make(map[string]bool, len(builders))
	for i, b := range builders {
		name := strings.TrimSpace(b.name)
		if name == "" {
			return nil, fmt.Errorf("incomplete tool call at index %d: missing function name", b.index)
		}
		// Invalid arguments (a reply cut at the token limit) are kept as sent:
		// the agent loop answers the call with an error so the model can retry.
		rawArgs := strings.TrimSpace(b.args.String())
		if rawArgs == "" {
			rawArgs = "{}"
		}
		// A missing or repeated id would pair results with the wrong call, and
		// some proxies reject ids seen earlier in the conversation, so generate
		// a random one instead of call_<index>.
		id := b.id
		if id == "" || seen[id] {
			id = "call_" + rand.Text()
		}
		seen[id] = true
		calls[i] = llm.ToolCall{
			ID:        id,
			Name:      name,
			Arguments: rawArgs,
		}
	}
	return calls, nil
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

type idleWatchdogReader struct {
	body    io.Reader
	timeout time.Duration
	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

func newIdleWatchdogReader(body io.Reader, timeout time.Duration, onTimeout func()) *idleWatchdogReader {
	r := &idleWatchdogReader{
		body:    body,
		timeout: timeout,
		timer:   time.AfterFunc(timeout, onTimeout),
	}
	return r
}

func (r *idleWatchdogReader) Read(p []byte) (int, error) {
	r.touch()
	n, err := r.body.Read(p)
	if n > 0 {
		r.touch()
	}
	return n, err
}

func (r *idleWatchdogReader) touch() {
	r.mu.Lock()
	if !r.stopped && r.timer != nil {
		r.timer.Reset(r.timeout)
	}
	r.mu.Unlock()
}

func (r *idleWatchdogReader) Stop() {
	r.mu.Lock()
	if !r.stopped {
		r.stopped = true
		if r.timer != nil {
			r.timer.Stop()
		}
	}
	r.mu.Unlock()
}

// checkAPIKey refuses to call a remote provider without a key: it would answer
// 401 anyway, after the prompt (and the code in it) has already been sent.
// Local servers such as Ollama on localhost need no key.
func (c *Client) checkAPIKey() error {
	if !c.apiKey.IsEmpty() || config.IsLoopbackURL(c.baseURL) {
		return nil
	}
	env := c.apiKeyEnv
	if env == "" {
		env = "the provider's api_key_env"
	}
	return fmt.Errorf("API key is missing: run kode init (or /setup), or set %s in your environment or ~/.kode/.env (run /doctor to check)", env)
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}
