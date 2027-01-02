package bedrock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// partBytes is what keeping track of a block of the answer is counted as, so
// that empty ones without end meet the limit of the turn too.
const partBytes = 256

// exceptionStatus is the HTTP status each exception in the stream stands for:
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStreamOutput.html.
// The documentation asks to retry a modelStreamErrorException, so it is not
// given its own 424.
var exceptionStatus = map[string]int{
	"internalServerException":     http.StatusInternalServerError,
	"modelStreamErrorException":   http.StatusBadGateway,
	"serviceUnavailableException": http.StatusServiceUnavailable,
	"throttlingException":         http.StatusTooManyRequests,
	"validationException":         http.StatusBadRequest,
}

// finishReasons are those with a word of their own in llm.ChatResponse.
var finishReasons = map[string]string{
	"end_turn":                      "stop",
	"stop_sequence":                 "stop",
	"tool_use":                      "tool_calls",
	"max_tokens":                    "length",
	"model_context_window_exceeded": "length",
	"guardrail_intervened":          "content_filter",
	"content_filtered":              "content_filter",
}

// streamEvent has the fields of all events that count.
type streamEvent struct {
	Block int `json:"contentBlockIndex"`
	Start struct {
		ToolUse *struct {
			ID   string `json:"toolUseId"`
			Name string `json:"name"`
		} `json:"toolUse"`
	} `json:"start"`
	Delta struct {
		Text    string `json:"text"`
		ToolUse *struct {
			Input string `json:"input"`
		} `json:"toolUse"`
		Reasoning *struct {
			Text      string `json:"text"`
			Signature string `json:"signature"`
			Redacted  []byte `json:"redactedContent"`
		} `json:"reasoningContent"`
	} `json:"delta"`
	StopReason string `json:"stopReason"`
	Usage      *struct {
		Input      int `json:"inputTokens"`
		Output     int `json:"outputTokens"`
		CacheRead  int `json:"cacheReadInputTokens"`
		CacheWrite int `json:"cacheWriteInputTokens"`
	} `json:"usage"`
}

type answer struct {
	reply     *stream.Reply
	parts     []*answerPart       // in the order they began
	reasoning map[int]*answerPart // by the index of the block
	calls     map[int]int         // the number of each tool call, by the index of the block
	textBlock int                 // the index of the last part, when that is text
	malformed string              // why the model stopped, when it failed

	stopped, measured bool
}

// answerPart is a part whose reasoning still grows.
type answerPart struct {
	text                          int
	tool                          bool
	thought, signature, encrypted []byte
}

// readAnswer reads the stream of one answer. The usage comes in an event of its
// own, before or after the reason of the end. An answer that ends without it is
// whole all the same.
func readAnswer(body io.Reader, reply *stream.Reply, restart bool) error {
	a := answer{reply: reply, reasoning: map[int]*answerPart{}, calls: map[int]int{}}
	for !a.stopped || !a.measured {
		headers, payload, err := readFrame(body)
		if errors.Is(err, io.EOF) {
			if a.stopped {
				_ = reply.EndedBy(io.ErrUnexpectedEOF)
				break
			}
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
		switch headers[":message-type"] {
		case "exception":
			return reply.Fail(exceptionStatus[headers[":exception-type"]], payload)
		case "error":
			return reply.Fail(http.StatusInternalServerError, []byte(headers[":error-code"]+": "+headers[":error-message"]))
		}
		if err := a.add(headers[":event-type"], payload); err != nil {
			return err
		}
	}
	if a.malformed != "" {
		// The model failed, not the request, so it is worth another try.
		return reply.Fail(http.StatusBadGateway, []byte("the model gave an answer that Bedrock could not read: "+a.malformed))
	}
	state, err := a.state(restart)
	reply.State = state
	return err
}

func (a *answer) add(kind string, payload []byte) error {
	switch kind {
	case "contentBlockStart", "contentBlockDelta", "messageStop", "metadata":
	default:
		return nil
	}
	var ev streamEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return fmt.Errorf("decode %s: %w", kind, err)
	}
	switch kind {
	case "contentBlockStart":
		return a.start(ev)
	case "contentBlockDelta":
		return a.delta(ev)
	case "messageStop":
		a.stop(ev.StopReason)
		return nil
	}
	a.measured = true
	if u := ev.Usage; u != nil {
		read, write := max(0, u.CacheRead), max(0, u.CacheWrite)
		a.reply.Usage = &llm.TokenUsage{
			InputTokens:       max(0, u.Input) + read + write,
			CachedInputTokens: read,
			CacheWriteTokens:  write,
			OutputTokens:      max(0, u.Output),
		}
	}
	return nil
}

func (a *answer) stop(reason string) {
	switch reason {
	case "malformed_model_output", "malformed_tool_use":
		a.malformed = reason
	}
	a.stopped = true
	a.reply.FinishReason = reason
	if known, ok := finishReasons[reason]; ok {
		a.reply.FinishReason = known
	}
}

func (a *answer) start(ev streamEvent) error {
	use := ev.Start.ToolUse
	if use == nil {
		return nil
	}
	number := len(a.calls)
	a.calls[ev.Block] = number
	if _, err := a.begin(&answerPart{tool: true}); err != nil {
		return err
	}
	return a.reply.AddToolCall(stream.ToolCallDelta{Index: number, ID: use.ID, Name: use.Name})
}

func (a *answer) delta(ev streamEvent) error {
	if use := ev.Delta.ToolUse; use != nil {
		number, ok := a.calls[ev.Block]
		if !ok {
			return fmt.Errorf("input for block %d, which is no tool call", ev.Block)
		}
		return a.reply.AddToolCall(stream.ToolCallDelta{Index: number, Arguments: use.Input})
	}
	if ev.Delta.Reasoning != nil {
		return a.reason(ev)
	}
	text := ev.Delta.Text
	if text == "" {
		return nil
	}
	if last := len(a.parts) - 1; last >= 0 && a.parts[last].text > 0 && a.textBlock == ev.Block {
		a.parts[last].text += len(text)
	} else if _, err := a.begin(&answerPart{text: len(text)}); err != nil {
		return err
	}
	a.textBlock = ev.Block
	return a.reply.Emit(llm.StreamEvent{TextDelta: text})
}

func (a *answer) reason(ev streamEvent) error {
	p := a.reasoning[ev.Block]
	if p == nil {
		var err error
		if p, err = a.begin(&answerPart{}); err != nil {
			return err
		}
		a.reasoning[ev.Block] = p
	}
	d := ev.Delta.Reasoning
	if err := a.reply.Grow(len(d.Signature) + len(d.Redacted)); err != nil {
		return err
	}
	a.reply.Wrote(len(d.Redacted))
	p.thought = append(p.thought, d.Text...)
	p.signature = append(p.signature, d.Signature...)
	p.encrypted = append(p.encrypted, d.Redacted...)
	return a.reply.Emit(llm.StreamEvent{ReasoningDelta: d.Text})
}

func (a *answer) begin(p *answerPart) (*answerPart, error) {
	a.parts = append(a.parts, p)
	return p, a.reply.Grow(partBytes)
}
