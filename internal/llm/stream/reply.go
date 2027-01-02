package stream

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	maxResponseBytes     = 16 << 20 // text + reasoning + tool arguments of one turn
	maxErrorSnippetRunes = 256
)

// Reply collects one answer while a protocol decodes its stream.
type Reply struct {
	// FinishReason is why the answer ended, in the words of llm.ChatResponse.
	FinishReason string
	// Usage stays nil when the provider reports none.
	Usage *llm.TokenUsage
	// SoFar is what the provider reports while the answer goes on, when it says itself
	// that this is not the last count.
	SoFar *llm.TokenUsage
	// State is what the provider needs back with this answer: see
	// llm.ProviderState, which gets it as Data.
	State []byte

	onEvent   func(llm.StreamEvent) error
	redact    func(string) string
	text      strings.Builder
	reasoning strings.Builder
	toolCalls toolCallAssembler
	// received is how many bytes the answer keeps, and wrote how many of them the model
	// has written, each once: that is what it costs.
	received, wrote int
	// textLoop and reasoningLoop hold the shortened text once it repeats itself.
	textLoop, reasoningLoop watched
	// begun is set once text was given to someone who cannot be shown another
	// try, or the answer failed in a way that another try does not mend. There
	// is no retry from then on. Reasoning and calls do not set it: nothing acts
	// on either before the answer is whole.
	begun bool
	// again reports that whoever gets the text can be shown another try.
	again bool
	// sent is set once the request went out to a server, and taken once the
	// provider began to answer it.
	sent  atomic.Bool
	taken bool
	// ended is set once the stream came to its proper end, whatever the answer is worth.
	ended bool
}

// neverReached reports that err is from a request that no provider worked on.
func (r *Reply) neverReached(err error) bool {
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return !r.taken && slices.Contains(awayStatuses, status.StatusCode)
	}
	return !r.sent.Load()
}

// Emit adds text or reasoning to the answer and shows it to the user.
func (r *Reply) Emit(ev llm.StreamEvent) error {
	if ev.TextDelta == "" && ev.ReasoningDelta == "" {
		return nil
	}
	if err := r.Grow(len(ev.TextDelta) + len(ev.ReasoningDelta)); err != nil {
		return err
	}
	r.wrote += len(ev.TextDelta) + len(ev.ReasoningDelta)
	r.begun = r.begun || ev.TextDelta != "" && !r.again
	r.text.WriteString(ev.TextDelta)
	r.reasoning.WriteString(ev.ReasoningDelta)
	if r.onEvent != nil {
		if err := r.onEvent(ev); err != nil {
			return err
		}
	}
	return r.checkLoop(ev)
}

// AddToolCall adds a part of a tool call to the answer.
func (r *Reply) AddToolCall(d ToolCallDelta) error {
	if err := r.Grow(len(d.Arguments)); err != nil {
		return err
	}
	if !d.Counted {
		r.wrote += len(d.Arguments)
	}
	looping, err := r.toolCalls.add(d)
	if looping {
		// A call cut like one at the output limit gets an error for an answer,
		// and the model another try.
		r.FinishReason, r.State = "length", nil
		return errLoops
	}
	if err != nil {
		return err
	}
	call := r.toolCalls.latest[d.Index]
	return r.Writes(call.name, call.args.Len())
}

// Writes tells that n bytes of the arguments of a call of tool have come. A protocol
// that adds its calls only when they are whole says so for each part.
func (r *Reply) Writes(tool string, n int) error {
	if r.onEvent == nil {
		return nil
	}
	return r.onEvent(llm.StreamEvent{ToolName: tool, ToolBytes: n})
}

// Wrote counts n bytes that the model has written and that do not come with Emit or
// AddToolCall, such as the arguments of a call that is added once it is whole.
func (r *Reply) Wrote(n int) { r.wrote += n }

// Grow counts n bytes that the answer keeps. Each frame has its own cap; this
// one is for the whole turn, so a server that never stops cannot grow the
// answer without bound. Emit and AddToolCall call it themselves.
func (r *Reply) Grow(n int) error {
	r.received += n
	if r.received > maxResponseBytes {
		return fmt.Errorf("assistant response exceeds %d bytes", maxResponseBytes)
	}
	return nil
}

// EndedBy returns err, with which the stream ended, or nil when the model had told before why it
// stopped. All of the answer is there then, and another would be paid for once more. What it
// has cost is estimated when the provider did not come to say so.
func (r *Reply) EndedBy(err error) error {
	if err == nil || r.FinishReason == "" {
		return err
	}
	if r.Usage == nil {
		usage, _ := r.spent(err)
		r.Usage = &usage
	}
	return nil
}

// Fail returns the error for one that the provider sent in the stream. raw is
// its JSON object, or its text. status is the HTTP status it stands for, 0 when
// it names none: with one it is as good as an answer with that status while
// nothing was seen, so it may be tried again. Any other is not worth a retry.
func (r *Reply) Fail(status int, raw []byte) error {
	raw = bytes.TrimSpace(raw)
	if status != 0 && !r.begun {
		se := &httpclient.StatusError{StatusCode: status, Body: r.redact(string(raw)), RetryAfter: namedPause(status, string(raw))}
		if llm.OverTheRate(se.Body) || status == http.StatusTooManyRequests && llm.BillingBlocked(se.Body) {
			se.ShouldRetry = new(false)
		}
		return se
	}
	r.begun = true
	var parsed struct {
		Message string `json:"message"`
	}
	msg := string(raw)
	if err := json.Unmarshal(raw, &parsed); err == nil && parsed.Message != "" {
		msg = parsed.Message
	}
	return fmt.Errorf("upstream stream error: %s", truncateRunes(r.redact(msg), maxErrorSnippetRunes))
}

// passingErrors are the types that gateways give an error that may be gone at the
// next try, when they name no status.
var passingErrors = map[string]int{
	"upstream_error": http.StatusBadGateway, "server_error": http.StatusBadGateway, "api_error": http.StatusBadGateway,
	"internal_error": http.StatusBadGateway, "internal_server_error": http.StatusBadGateway, "timeout_error": http.StatusGatewayTimeout,
	"overloaded_error": http.StatusServiceUnavailable, "service_unavailable": http.StatusServiceUnavailable,
	"rate_limit_error": http.StatusTooManyRequests, "rate_limit_exceeded": http.StatusTooManyRequests,
}

// StatusCode returns the HTTP status that an error object in the stream holds
// as its code, or that its type stands for, or 0. A gateway that answered 200
// already sends it this way.
func StatusCode(raw []byte) int {
	var parsed struct {
		Code json.RawMessage `json:"code"`
		Type string          `json:"type"`
	}
	_ = json.Unmarshal(raw, &parsed) // an error that is no object has no code
	code, _ := strconv.Atoi(strings.Trim(string(parsed.Code), `"`))
	if code < http.StatusBadRequest || code > 599 {
		return passingErrors[parsed.Type]
	}
	return code
}

// spent is what an answer has cost that did not come to its end: kode cut it off, or it
// ended with err. The output is an estimate, unless more was reported, and the input is
// left at 0 when nobody has named it. known is false when nothing says that the provider
// has worked on it: one that is overloaded opens an answer to refuse it, and bills nothing.
// One that has begun to answer has read the input, though nothing of its answer came.
func (r *Reply) spent(err error) (usage llm.TokenUsage, known bool) {
	_, refused := errors.AsType[*httpclient.StatusError](err)
	switch {
	case r.Usage != nil && r.ended:
		return *r.Usage, true
	case r.Usage != nil:
		usage = *r.Usage
	case r.SoFar != nil && (r.received > 0 || !refused):
		usage = *r.SoFar
	case r.received == 0 && (!r.taken || refused):
		return usage, false
	}
	usage.Estimated = true
	usage.OutputTokens = max(usage.OutputTokens, llm.EstimateTokens(r.wrote))
	return usage, true
}

func (r *Reply) response(protocol, model string) (llm.ChatResponse, error) {
	calls, err := r.toolCalls.finish(r.FinishReason == "length" || r.FinishReason == "content_filter" || r.FinishReason == llm.FinishRepeated)
	if err != nil {
		return llm.ChatResponse{}, err
	}
	resp := llm.ChatResponse{
		Message: llm.Message{
			Role:             llm.RoleAssistant,
			Content:          cmp.Or(r.textLoop.text, r.text.String()),
			ReasoningContent: cmp.Or(r.reasoningLoop.text, r.reasoning.String()),
			ToolCalls:        calls,
		},
		FinishReason: r.FinishReason,
	}
	if r.Usage != nil {
		resp.Usage, resp.HasUsage = *r.Usage, true
	}
	if len(r.State) > 0 {
		resp.Message.State = &llm.ProviderState{Protocol: protocol, Model: model, Data: r.State}
	}
	return resp, nil
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}
