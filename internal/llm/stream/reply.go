package stream

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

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
	// begun is set once a part of the answer was seen, or it failed in a way
	// that another try does not mend. There is no retry from then on. Reasoning
	// is no such part: nothing acts on it, and many models show it each time.
	begun bool
}

// Emit adds text or reasoning to the answer and shows it to the user.
func (r *Reply) Emit(ev llm.StreamEvent) error {
	if ev.TextDelta == "" && ev.ReasoningDelta == "" {
		return nil
	}
	if err := r.Grow(len(ev.TextDelta) + len(ev.ReasoningDelta)); err != nil {
		return err
	}
	r.begun = r.begun || ev.TextDelta != ""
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
	r.begun = true
	if err := r.Grow(len(d.Arguments)); err != nil {
		return err
	}
	return r.toolCalls.add(d)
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

// StatusCode returns the HTTP status that an error object in the stream holds
// as its code, or 0. A gateway that answered 200 already sends it this way.
func StatusCode(raw []byte) int {
	var parsed struct {
		Code json.RawMessage `json:"code"`
	}
	_ = json.Unmarshal(raw, &parsed) // an error that is no object has no code
	code, _ := strconv.Atoi(strings.Trim(string(parsed.Code), `"`))
	if code < http.StatusBadRequest || code > 599 {
		return 0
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
