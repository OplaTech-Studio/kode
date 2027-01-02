package anthropic

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// finishReasons are the stop reasons after which the answer counts, in the
// words of llm.ChatResponse. After any other its tool calls do not run.
var finishReasons = map[string]string{
	"end_turn":                      "stop",
	"stop_sequence":                 "stop",
	"tool_use":                      "tool_calls",
	"max_tokens":                    "length",
	"model_context_window_exceeded": "length",
	"server_timeout":                "length",
}

// errorStatus is the HTTP status that each type of error has outside a stream.
var errorStatus = map[string]int{
	"invalid_request_error": http.StatusBadRequest,
	"authentication_error":  http.StatusUnauthorized,
	"billing_error":         http.StatusPaymentRequired,
	"permission_error":      http.StatusForbidden,
	"not_found_error":       http.StatusNotFound,
	"request_too_large":     http.StatusRequestEntityTooLarge,
	"rate_limit_error":      http.StatusTooManyRequests,
	"api_error":             http.StatusInternalServerError,
	"timeout_error":         http.StatusGatewayTimeout,
	"overloaded_error":      529,
}

// answer reads one stream.
type answer struct {
	log   *zap.Logger
	reply *stream.Reply
	sent  sentPrefix

	blocks  []*streamBlock       // in order of arrival
	byIndex map[int]*streamBlock // the latest that began with each index
	stop    string
	why     string // the API refused to answer, if it says
	usage   *wireUsage
}

// streamBlock is a content block as it begins, and what came of it since.
type streamBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`

	textBytes int
	thought   strings.Builder
	arguments strings.Builder
}

type wireUsage struct {
	InputTokens      int `json:"input_tokens"`
	CacheWriteTokens int `json:"cache_creation_input_tokens"`
	CacheReadTokens  int `json:"cache_read_input_tokens"`
	OutputTokens     int `json:"output_tokens"`
}

func (a *answer) read(body io.Reader) error {
	a.byIndex = map[int]*streamBlock{}
	scanner := httpclient.NewSSEScanner(body, stream.MaxFrameBytes)
	for scanner.Next() {
		data := bytes.TrimSpace([]byte(scanner.Event().Data))
		if len(data) == 0 {
			continue
		}
		var event struct {
			Type  string          `json:"type"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode sse json event: %w", err)
		}
		if event.Type == "error" || len(event.Error) > 0 && string(event.Error) != "null" {
			return a.fail(event.Error)
		}
		if event.Type == "message_stop" {
			return a.finish()
		}
		if err := a.add(event.Type, data); err != nil {
			return err
		}
	}
	if a.stop != "" { // the reason of the end comes after all blocks
		return a.finish()
	}
	return cmp.Or(scanner.Err(), io.ErrUnexpectedEOF)
}

func (a *answer) fail(raw json.RawMessage) error {
	kind, _ := typeOf(raw) // an error that is no object has none
	return a.reply.Fail(errorStatus[kind], raw)
}

// typeOf reads the type of an object first: one that kode does not know may use
// the other names for something else.
func typeOf(raw json.RawMessage) (string, error) {
	var object struct {
		Type string `json:"type"`
	}
	err := json.Unmarshal(raw, &object)
	return object.Type, err
}

func (a *answer) add(kind string, data []byte) error {
	var err error
	switch kind {
	case "message_start":
		var event struct {
			Message struct {
				Usage *wireUsage `json:"usage"`
			} `json:"message"`
		}
		err = json.Unmarshal(data, &event)
		a.count(event.Message.Usage)
	case "content_block_start":
		var event struct {
			Index int             `json:"index"`
			Block json.RawMessage `json:"content_block"`
		}
		if err = json.Unmarshal(data, &event); err == nil {
			err = a.begin(event.Index, event.Block)
		}
	case "content_block_delta":
		var event struct {
			Index int             `json:"index"`
			Delta json.RawMessage `json:"delta"`
		}
		if err = json.Unmarshal(data, &event); err == nil {
			err = a.extend(event.Index, event.Delta)
		}
	case "message_delta":
		var event struct {
			Delta struct {
				StopReason  string `json:"stop_reason"`
				StopDetails struct {
					Category    string `json:"category"`
					Explanation string `json:"explanation"`
				} `json:"stop_details"`
			} `json:"delta"`
			Usage *wireUsage `json:"usage"`
		}
		err = json.Unmarshal(data, &event)
		a.stop = cmp.Or(event.Delta.StopReason, a.stop)
		a.why = cmp.Or(event.Delta.StopDetails.Explanation, event.Delta.StopDetails.Category, a.why)
		a.count(event.Usage)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", kind, err)
	}
	return nil
}

// count takes the larger of each number: they only grow during an answer, and
// some gateways send zeros at its start or at its end. The input comes with the first
// event, so that an answer which breaks off has cost at least that.
func (a *answer) count(u *wireUsage) {
	if u == nil {
		return
	}
	if a.usage == nil {
		a.usage = &wireUsage{}
	}
	a.usage.InputTokens = max(a.usage.InputTokens, u.InputTokens)
	a.usage.CacheWriteTokens = max(a.usage.CacheWriteTokens, u.CacheWriteTokens)
	a.usage.CacheReadTokens = max(a.usage.CacheReadTokens, u.CacheReadTokens)
	a.usage.OutputTokens = max(a.usage.OutputTokens, u.OutputTokens)
	a.reply.SoFar = &llm.TokenUsage{
		InputTokens:       a.usage.InputTokens + a.usage.CacheReadTokens + a.usage.CacheWriteTokens,
		CachedInputTokens: a.usage.CacheReadTokens,
		CacheWriteTokens:  a.usage.CacheWriteTokens,
		OutputTokens:      a.usage.OutputTokens,
	}
}

func (a *answer) begin(index int, raw json.RawMessage) error {
	b := &streamBlock{}
	a.byIndex[index] = b
	kind, err := typeOf(raw)
	if err != nil {
		return err
	}
	switch kind {
	case "text", "thinking", "redacted_thinking", "tool_use":
	default:
		return nil // such as the blocks of tools that run at the provider
	}
	if err := json.Unmarshal(raw, b); err != nil {
		return err
	}
	a.blocks = append(a.blocks, b)
	if err := a.reply.Grow(len(raw)); err != nil {
		return err
	}
	if kind == "redacted_thinking" {
		a.reply.Wrote(len(raw))
	}
	if err := a.addText(b, b.Text); err != nil {
		return err
	}
	return a.addThinking(b, b.Thinking)
}

func (a *answer) extend(index int, raw json.RawMessage) error {
	b := a.byIndex[index]
	if b == nil {
		return fmt.Errorf("the stream began no block %d", index)
	}
	kind, err := typeOf(raw)
	if err != nil {
		return err
	}
	var delta struct {
		Text      string `json:"text"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
		JSON      string `json:"partial_json"`
	}
	switch kind {
	case "text_delta", "thinking_delta", "signature_delta", "input_json_delta":
		if err := json.Unmarshal(raw, &delta); err != nil {
			return err
		}
	}
	// Shown text and thinking count themselves.
	if err := a.reply.Grow(len(delta.Signature) + len(delta.JSON)); err != nil {
		return err
	}
	a.reply.Wrote(len(delta.JSON))
	b.Signature += delta.Signature
	b.arguments.WriteString(delta.JSON)
	if delta.JSON != "" && b.Type == "tool_use" {
		if err := a.reply.Writes(b.Name, b.arguments.Len()); err != nil {
			return err
		}
	}
	if err := a.addText(b, delta.Text); err != nil {
		return err
	}
	return a.addThinking(b, delta.Thinking)
}

func (a *answer) addText(b *streamBlock, text string) error {
	b.textBytes += len(text)
	return a.reply.Emit(llm.StreamEvent{TextDelta: text})
}

func (a *answer) addThinking(b *streamBlock, text string) error {
	b.thought.WriteString(text)
	return a.reply.Emit(llm.StreamEvent{ReasoningDelta: text})
}

// finish hands over what only counts now that the answer is whole: why it
// ended, its tool calls, and the state it needs to go back.
func (a *answer) finish() error {
	a.reply.Usage = a.reply.SoFar
	state := answerState{sentPrefix: a.sent}
	reason, usable := finishReasons[a.stop]
	switch {
	case usable:
	case a.stop == "refusal":
		reason, state.Discard = "content_filter", true
		if err := a.explain(); err != nil {
			return err
		}
	case a.stop == "schema_enforcement_failed":
		return a.reply.Fail(http.StatusBadGateway, []byte("the model stopped with schema_enforcement_failed"))
	default:
		reason = "length"
		a.log.Warn("the answer ended for a reason that kode does not know", zap.String("stop_reason", a.stop))
	}
	a.reply.FinishReason = reason
	calls := 0
	for _, b := range a.blocks {
		p, ok := b.part()
		if b.Type == "tool_use" && usable {
			if err := a.reply.AddToolCall(stream.ToolCallDelta{Index: calls, ID: b.ID, Name: b.Name, Arguments: b.input(), Counted: b.arguments.Len() > 0}); err != nil {
				return err
			}
			calls++
			ok = true
		}
		if ok && !state.Discard {
			state.Parts = append(state.Parts, p)
		}
	}
	var err error
	a.reply.State, err = json.Marshal(state)
	return err
}

// explain tells the user why the API refused to answer.
func (a *answer) explain() error {
	why := a.why
	for _, b := range a.blocks {
		if b.textBytes > 0 && why != "" {
			why = "\n\n" + a.why
		}
	}
	return a.reply.Emit(llm.StreamEvent{TextDelta: why})
}

// part is what the state keeps of a block that is no tool call; ok is false
// when that is nothing. Thinking without a signature was cut off, and the API
// would refuse it.
func (b *streamBlock) part() (_ part, ok bool) {
	switch {
	case b.Type == "text" && b.textBytes > 0:
		return part{Text: b.textBytes}, true
	case b.Type == "thinking" && b.Signature != "":
		text := b.thought.String()
		return part{Thinking: &block{Type: b.Type, Thinking: &text, Signature: b.Signature}}, true
	case b.Type == "redacted_thinking" && b.Data != "":
		return part{Thinking: &block{Type: b.Type, Data: b.Data}}, true
	}
	return part{}, false
}

// input returns the arguments of a tool call, "" when none arrived.
func (b *streamBlock) input() string {
	if b.arguments.Len() == 0 && string(b.Input) != "{}" && string(b.Input) != "null" {
		return string(b.Input)
	}
	return b.arguments.String()
}
