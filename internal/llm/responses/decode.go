package responses

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

type event struct {
	Type         string          `json:"type"`
	OutputIndex  int             `json:"output_index"`
	SummaryIndex int             `json:"summary_index"`
	Delta        string          `json:"delta"`
	Arguments    string          `json:"arguments"`
	Item         json.RawMessage `json:"item"`
	Error        json.RawMessage `json:"error"`
	Response     struct {
		Error             json.RawMessage `json:"error"`
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage *wireUsage `json:"usage"`
	} `json:"response"`

	raw []byte // all of it
}

type wireUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type functionCall struct {
	id, name  string
	arguments strings.Builder
	counted   bool // the arguments came in parts
}

// decoder collects one answer. Its maps are by output index.
type decoder struct {
	reply *stream.Reply
	items map[int]json.RawMessage // the finished ones
	calls map[int]*functionCall
	// textBlock and reasoningBlock name what was shown last: see paragraph.
	textBlock      string
	reasoningBlock string
	done           bool
}

// handlers are the events that matter. All others are skipped: most repeat what
// these say, and new ones may come at any time.
var handlers = map[string]func(*decoder, event) error{
	"response.output_text.delta":             (*decoder).text,
	"response.refusal.delta":                 (*decoder).text,
	"response.reasoning_summary_text.delta":  (*decoder).reasoning,
	"response.reasoning_text.delta":          (*decoder).reasoning,
	"response.output_item.added":             (*decoder).itemAdded,
	"response.function_call_arguments.delta": (*decoder).argumentsDelta,
	"response.function_call_arguments.done":  (*decoder).argumentsDone,
	"response.output_item.done":              (*decoder).itemDone,
	"response.completed":                     (*decoder).completed,
	"response.incomplete":                    (*decoder).incomplete,
	"response.failed":                        (*decoder).failed,
	"error":                                  (*decoder).failed,
}

// decode reads a stream, which must come to one of its terminal events.
func decode(body io.Reader, reply *stream.Reply) error {
	d := &decoder{reply: reply, items: map[int]json.RawMessage{}, calls: map[int]*functionCall{}}
	scanner := httpclient.NewSSEScanner(body, stream.MaxFrameBytes)
	for !d.done && scanner.Next() {
		ev := event{raw: []byte(scanner.Event().Data)}
		if strings.TrimSpace(scanner.Event().Data) == "" {
			continue
		}
		err := json.Unmarshal(ev.raw, &ev)
		handle, known := handlers[ev.Type]
		if _, mistyped := errors.AsType[*json.UnmarshalTypeError](err); mistyped && !known {
			continue // an event kode does not know may use a field its own way
		}
		if err != nil {
			return fmt.Errorf("decode sse event: %w", err)
		}
		if !known {
			continue
		}
		if err := handle(d, ev); err != nil {
			return err
		}
	}
	if d.done {
		return nil
	}
	return cmp.Or(scanner.Err(), io.ErrUnexpectedEOF)
}

func (d *decoder) text(ev event) error {
	return d.reply.Emit(llm.StreamEvent{TextDelta: paragraph(&d.textBlock, ev)})
}

func (d *decoder) reasoning(ev event) error {
	return d.reply.Emit(llm.StreamEvent{ReasoningDelta: paragraph(&d.reasoningBlock, ev)})
}

// paragraph returns the delta of ev, after a blank line where another message
// or another part of a summary begins: they do not end in one themselves.
func paragraph(last *string, ev event) string {
	if ev.Delta == "" {
		return ""
	}
	before := *last
	*last = fmt.Sprintf("%d.%d", ev.OutputIndex, ev.SummaryIndex)
	if before == "" || before == *last {
		return ev.Delta
	}
	return "\n\n" + ev.Delta
}

func (d *decoder) call(index int) *functionCall {
	if d.calls[index] == nil {
		d.calls[index] = &functionCall{}
	}
	return d.calls[index]
}

func (c *functionCall) setArguments(whole string) {
	if whole != "" {
		c.arguments.Reset()
		c.arguments.WriteString(whole)
	}
}

// itemAdded notes a call that has begun. finish adds it to the answer, once its
// arguments are whole.
func (d *decoder) itemAdded(ev event) error {
	isCall, err := d.readCall(ev)
	if err != nil || !isCall {
		return err
	}
	return d.reply.Grow(1) // the answer has begun, and costs its tokens
}

func (d *decoder) argumentsDelta(ev event) error {
	c := d.call(ev.OutputIndex)
	c.arguments.WriteString(ev.Delta)
	c.counted = true
	d.reply.Wrote(len(ev.Delta))
	if err := d.reply.Grow(len(ev.Delta)); err != nil || c.name == "" {
		return err
	}
	return d.reply.Writes(c.name, c.arguments.Len())
}

func (d *decoder) argumentsDone(ev event) error {
	d.call(ev.OutputIndex).setArguments(ev.Arguments)
	return nil
}

func (d *decoder) itemDone(ev event) error {
	if d.items[ev.OutputIndex] != nil {
		return fmt.Errorf("two output items have the index %d", ev.OutputIndex)
	}
	d.items[ev.OutputIndex] = ev.Item
	if _, err := d.readCall(ev); err != nil {
		return err
	}
	var item struct {
		Encrypted string `json:"encrypted_content"` // thoughts that nobody is shown, in base64
	}
	if json.Unmarshal(ev.Item, &item) == nil {
		d.reply.Wrote(len(item.Encrypted) * 3 / 4)
	}
	return d.reply.Grow(len(ev.Item))
}

// readCall takes over the item of ev when it is a function call.
func (d *decoder) readCall(ev event) (isCall bool, err error) {
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(ev.Item, &kind); err != nil {
		return false, fmt.Errorf("decode output item: %w", err)
	}
	if kind.Type != "function_call" {
		return false, nil
	}
	var item struct {
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(ev.Item, &item); err != nil {
		return false, fmt.Errorf("decode function call: %w", err)
	}
	c := d.call(ev.OutputIndex)
	c.id, c.name = cmp.Or(item.CallID, c.id), cmp.Or(item.Name, c.name)
	c.setArguments(item.Arguments)
	return true, nil
}

func (d *decoder) completed(ev event) error {
	d.reply.State = d.state()
	reason := "stop"
	if len(d.calls) > 0 {
		reason = "tool_calls"
	}
	return d.finish(ev, reason)
}

// incomplete ends an answer that was cut. It gets no state, because its last
// item is a part of one.
func (d *decoder) incomplete(ev event) error {
	reason := "length"
	if ev.Response.IncompleteDetails.Reason == "content_filter" {
		reason = "content_filter"
	}
	return d.finish(ev, reason)
}

func (d *decoder) finish(ev event, reason string) error {
	d.done = true
	d.reply.FinishReason = reason
	if u := ev.Response.Usage; u != nil {
		d.reply.Usage = &llm.TokenUsage{
			InputTokens:       u.InputTokens,
			CachedInputTokens: u.InputTokensDetails.CachedTokens,
			CacheWriteTokens:  u.InputTokensDetails.CacheWriteTokens,
			OutputTokens:      llm.WholeOutput(u.InputTokens, u.OutputTokens, u.OutputTokensDetails.ReasoningTokens, u.TotalTokens),
		}
	}
	for i, index := range slices.Sorted(maps.Keys(d.calls)) {
		c := d.calls[index]
		if err := d.reply.AddToolCall(stream.ToolCallDelta{Index: i, ID: c.id, Name: c.name, Arguments: c.arguments.String(), Counted: c.counted}); err != nil {
			return err
		}
	}
	return nil
}

// state returns the finished items in their order, or nil when the provider
// would refuse them or the results of their calls. The answer then goes back as
// kode has it.
func (d *decoder) state() []byte {
	ids := map[string]bool{}
	for index, c := range d.calls {
		if d.items[index] == nil || c.id == "" || ids[c.id] || c.name != llm.ToolName(c.name) || !llm.ValidToolArguments(c.arguments.String()) {
			return nil
		}
		ids[c.id] = true
	}
	var items [][]byte
	for _, index := range slices.Sorted(maps.Keys(d.items)) {
		var item struct {
			Type             string `json:"type"`
			EncryptedContent string `json:"encrypted_content"`
			Content          []any  `json:"content"`
		}
		// Reasoning with nothing in it is only the ID of what was not stored.
		err := json.Unmarshal(d.items[index], &item)
		if item.Type == "reasoning" && (err != nil || item.EncryptedContent == "" && len(item.Content) == 0) {
			return nil
		}
		items = append(items, d.items[index])
	}
	if len(items) == 0 {
		return nil
	}
	return slices.Concat([]byte("["), bytes.Join(items, []byte(",")), []byte("]"))
}

func (d *decoder) failed(ev event) error {
	raw := ev.raw // an error event is an error object itself
	if ev.Type == "response.failed" {
		raw = ev.Response.Error
	}
	if len(ev.Error) > 0 && ev.Error[0] == '{' { // some gateways nest it
		raw = ev.Error
	}
	var detail struct {
		Code string `json:"code"`
	}
	if len(raw) == 0 || raw[0] != '{' {
		raw = []byte(`{"message":"the provider gave no reason"}`)
	}
	_ = json.Unmarshal(raw, &detail) // a code that is a number is for StatusCode
	return d.reply.Fail(cmp.Or(statusOf(detail.Code), stream.StatusCode(raw)), raw)
}

// statusOf returns the HTTP status with which the documentation lists an error
// code, 0 for one that stands for none.
func statusOf(code string) int {
	switch code {
	case "server_error":
		return http.StatusInternalServerError
	case "server_is_overloaded", "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		return http.StatusServiceUnavailable
	case "slow_down", "insufficient_quota", "credit_balance_exhausted":
		return http.StatusTooManyRequests
	case "invalid_encrypted_content", "invalid_prompt", "context_length_exceeded":
		return http.StatusBadRequest
	}
	if strings.HasSuffix(code, "_limit_exceeded") {
		return http.StatusTooManyRequests
	}
	return 0
}
