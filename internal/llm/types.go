// Package llm defines provider-agnostic chat/embedding contracts, model routing,
// and token/cost accounting for kode.
package llm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// Sentinel errors returned by streaming LLM clients.
var (
	ErrStreamIdleTimeout = errors.New("the provider sent nothing more for too long")
	// ErrSilent ends a request whose provider has sent nothing at all for so long
	// that the model which takes over from it is the better choice.
	ErrSilent                   = errors.New("the provider does not answer")
	ErrInvalidStreamContentType = errors.New("the answer is not that of a model: its Content-Type must be")
	// ErrGarbled is an answer that cannot be read. The next one mostly can.
	ErrGarbled = errors.New("the answer is garbled")
)

// Role identifies the author of a conversation message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// CacheMode controls how explicit prompt-cache hints are serialized on the wire.
type CacheMode string

const (
	CacheModeNone            CacheMode = "none"
	CacheModeEphemeralBlocks CacheMode = "ephemeral_blocks"
)

// ToolSpec describes a callable tool in JSON Schema format.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall represents an assembled function invocation requested by the model.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Message is a single turn item in the conversation history.
type Message struct {
	Role             Role       `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	// IsError marks a failed, rejected or interrupted tool result. It is kept
	// in saved sessions so /resume can show the outcome; providers never see it
	// (requests are built from their own wire types).
	IsError bool `json:"is_error,omitempty"`
	// Images are pictures attached to a user message. The text keeps their
	// "[Image #N]" placeholders, which is all /resume and summaries show.
	Images []Image `json:"images,omitempty"`
	// State is set on an assistant message whose provider needs more back with
	// it than the fields above.
	State *ProviderState `json:"provider_state,omitempty"`
}

// ProviderState is what a provider must get back byte for byte with a message
// it wrote, such as signed thinking blocks or encrypted reasoning. Only the
// protocol and model that made it can read it, so internal/llm/stream leaves it
// out of the requests to any other. It is saved with the session and shown
// nowhere.
type ProviderState struct {
	Protocol string `json:"protocol"`
	Model    string `json:"model"`
	// Data is JSON whose layout only the protocol's package knows. As bytes it
	// is saved unchanged, where JSON inside JSON would be written anew.
	Data []byte `json:"data"`
}

// Limits for images attached to one user message.
const (
	MaxImageBytes       = 5 << 20
	MaxImagesPerMessage = 4
)

// Image is a PNG, JPEG, GIF or WebP picture sent with a user message.
type Image struct {
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

// ImageMediaType returns the media type of data when its leading bytes are a
// PNG, JPEG, GIF or WebP image, and "" for anything else.
func ImageMediaType(data []byte) string {
	switch mt := http.DetectContentType(data); mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mt
	}
	return ""
}

// StreamEvent carries an incremental delta emitted while streaming an assistant turn.
type StreamEvent struct {
	TextDelta      string
	ReasoningDelta string
	// ToolName is set while the model writes a call of that tool, and ToolBytes is
	// how much of its arguments has come. A long file takes minutes.
	ToolName  string
	ToolBytes int
}

// TokenUsage holds normalized token and optional gateway-reported cost metrics.
type TokenUsage struct {
	// InputTokens is all that was sent; the two after it are parts of it. Some
	// providers (Anthropic, Bedrock) report the three side by side: add them up.
	InputTokens int
	// CachedInputTokens were read from the prompt cache.
	CachedInputTokens int
	// CacheWriteTokens were written to it, which some providers bill higher.
	CacheWriteTokens int
	OutputTokens     int
	ReportedCostUSD  float64
	HasReportedCost  bool
	// Estimated says that kode has filled in what the provider did not report: the
	// last count comes at the end of an answer, which one that was cut off or broke on
	// the way never reaches.
	Estimated bool
}

// WholeOutput is output with the reasoning, which xAI counts beside it: its total is then the
// sum of all three (https://docs.x.ai/docs/guides/reasoning). The others count it in output.
func WholeOutput(input, output, reasoning, total int) int {
	if reasoning > 0 && total == input+output+reasoning {
		return output + reasoning
	}
	return output
}

// ChatRequest contains all inputs for a single chat completion call.
type ChatRequest struct {
	Model       string
	Messages    []Message
	Tools       []ToolSpec
	Temperature *float64
	MaxTokens   int
	// ReasoningEffort is sent as reasoning_effort when non-empty.
	ReasoningEffort string
	// ResponseSchema, when set, asks for an answer that matches this JSON
	// Schema. A provider that cannot do so answers as if it were not set.
	ResponseSchema json.RawMessage
	// HasFallback says that another model takes over when this one fails, so it
	// is asked fewer times.
	HasFallback bool
	// Patient says that the work of a turn ends when this request fails, so a
	// provider that has answered before and is out of reach now is waited for.
	Patient bool
}

// FinishRepeated is the finish reason of an answer that kode stopped because
// the model had come to say the same thing over and over.
const FinishRepeated = "repeated"

// ChatResponse holds the complete validated assistant message and final usage metrics
// once the stream has come to its proper end.
type ChatResponse struct {
	Message Message
	// FinishReason is in the words of OpenAI: "length" for an answer cut at the
	// token limit and "content_filter" for a withheld one, which the agent acts
	// on. Any other, such as "stop", ends the answer as the model wanted.
	FinishReason string
	Usage        TokenUsage
	HasUsage     bool
}

// Client abstracts an OpenAI-compatible chat and embeddings endpoint.
type Client interface {
	StreamChat(ctx context.Context, req ChatRequest, onEvent func(StreamEvent) error) (ChatResponse, error)
	Embed(ctx context.Context, model string, inputs []string) ([][]float32, error)
}

// ModelInfo is one model a provider lists at GET /models, with the metadata
// it gave; zero values mean the provider did not say.
type ModelInfo struct {
	ID            string
	ContextWindow int
	// Pricing is in USD per 1M tokens; HasPricing is false when unknown.
	Pricing    config.ModelPricing
	HasPricing bool
	// Vision is meaningful only when VisionKnown.
	Vision      bool
	VisionKnown bool
	// Efforts are the reasoning levels the provider says the model accepts.
	Efforts []string
	// MaxContext is what a server at home could give the model, where it does not say how much it
	// gives: then ContextWindow is 0.
	MaxContext int
	// MaxOutput is the longest answer in tokens, 0 when unknown.
	MaxOutput int
	// Ends is the day on which the provider takes it away, such as 2027-01-28.
	Ends string
	// Tags are what only this provider says of it, each a few words to show as they are.
	Tags []string
	// Unfit is in a few words why kode cannot work with it, such as "no tools", and "" for one that it
	// can. Who offers models leaves it out.
	Unfit string
}

// Fit returns the models that kode can work with.
func Fit(models []ModelInfo) []ModelInfo {
	return slices.DeleteFunc(slices.Clone(models), func(m ModelInfo) bool { return m.Unfit != "" })
}

// ModelLister is a Client that can list the models its provider serves.
type ModelLister interface {
	ListModels(ctx context.Context) ([]ModelInfo, error)
}

// BalanceReader is a Client that may know how much money is left with its
// provider.
type BalanceReader interface {
	// Balance is such as "$1.20", or "" where the provider does not tell.
	Balance(ctx context.Context) (string, error)
}

// Retry is a request that failed and is sent again after Delay.
type Retry struct {
	// Attempt is the number of the coming try and Most how many there are. Both are 0
	// while a provider that is out of reach, or a quota, is waited for.
	Attempt, Most int
	Delay         time.Duration
	// Left is about how long it goes on from now if no try works, Delay included.
	Left time.Duration
	Err  error
}

// RetryNoticeFunc observes retryable upstream failures right before backoff sleep.
type RetryNoticeFunc func(Retry)

type retryNoticeKey struct{}

// WithRetryNotice attaches an optional retry observer to ctx for StreamChat UI
// feedback. With one, an answer that broke off is asked for again although its
// text was shown: the observer tells the user, and the new text follows.
func WithRetryNotice(ctx context.Context, fn RetryNoticeFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, retryNoticeKey{}, fn)
}

// RetryNoticeFromContext extracts the retry observer from ctx, if any.
func RetryNoticeFromContext(ctx context.Context) RetryNoticeFunc {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(retryNoticeKey{}).(RetryNoticeFunc)
	return fn
}

type quotaWaitKey struct{}

// WithQuotaWait has a turn wait for a quota that is used up while wait says so:
// nobody is there who could take another model.
func WithQuotaWait(ctx context.Context, wait func() bool) context.Context {
	return context.WithValue(ctx, quotaWaitKey{}, wait)
}

// WaitsForQuota reports what WithQuotaWait was told.
func WaitsForQuota(ctx context.Context) bool {
	wait, ok := ctx.Value(quotaWaitKey{}).(func() bool)
	return ok && wait()
}

// UsageEmbedder is implemented by clients that report the token usage of an
// embeddings call, so the router can count it in the session cost.
type UsageEmbedder interface {
	EmbedWithUsage(ctx context.Context, model string, inputs []string) ([][]float32, TokenUsage, error)
}

// maxToolName is what OpenAI and Amazon Bedrock take, the least of all.
const maxToolName = 64

// ToolName is name as every provider takes it back in a history. A model may make up one that
// has other characters, such as multi_tool_use.parallel, and its call would have each later
// request refused.
func ToolName(name string) string { return WireName(name, maxToolName) }

// WireName is s with "_" for all but letters, digits, "_" and "-", and of at most so many bytes.
func WireName(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, s)
	return cmp.Or(s[:min(len(s), most)], "_")
}

// ValidToolArguments reports whether raw tool-call arguments are a JSON object.
// A reply cut at the output token limit leaves them unfinished, and providers
// reject anything else when the call is sent back in history.
func ValidToolArguments(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed))
}
