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
	// State is what the provider needs back with this answer: see
	// llm.ProviderState, which gets it as Data.
	State []byte

	onEvent   func(llm.StreamEvent) error
	redact    func(string) string
	text      strings.Builder
	reasoning strings.Builder
	toolCalls toolCallAssembler
	received  int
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

// Fail returns the error for one that the provider sent in the stream. raw is
// its JSON object, or its text. status is the HTTP status it stands for, 0 when
// it names none: with one it is as good as an answer with that status while
// nothing was seen, so it may be tried again. Any other is not worth a retry.
func (r *Reply) Fail(status int, raw []byte) error {
	raw = bytes.TrimSpace(raw)
	if status != 0 && !r.begun {
		return &httpclient.StatusError{StatusCode: status, Body: r.redact(string(raw))}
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
