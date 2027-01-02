package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

type chunk struct {
	Error      json.RawMessage `json:"error"`
	Candidates []struct {
		Content struct {
			Parts []json.RawMessage `json:"parts"`
		} `json:"content"`
		FinishReason  string `json:"finishReason"`
		FinishMessage string `json:"finishMessage"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Usage *usage `json:"usageMetadata"`
}

type usage struct {
	Prompt     int `json:"promptTokenCount"` // with the cached ones
	Cached     int `json:"cachedContentTokenCount"`
	Candidates int `json:"candidatesTokenCount"`
	Thoughts   int `json:"thoughtsTokenCount"` // billed as output
}

func (u usage) tokens() llm.TokenUsage {
	in := max(0, u.Prompt)
	return llm.TokenUsage{
		InputTokens:       in,
		CachedInputTokens: min(max(0, u.Cached), in),
		OutputTokens:      max(0, u.Candidates) + max(0, u.Thoughts),
	}
}

// answer collects what the reply does not: the parts as they came.
type answer struct {
	*stream.Reply
	parts    []json.RawMessage
	calls    int
	said     bool // there is more than thoughts
	unusable bool // a part cannot go back as it came
}

func decodeChat(body io.Reader, reply *stream.Reply) error {
	a := answer{Reply: reply}
	events := httpclient.NewSSEScanner(body, stream.MaxFrameBytes)
	for events.Next() {
		data := events.Event().Data
		if data == "" {
			continue
		}
		var c chunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return fmt.Errorf("decode a chunk of the answer: %w", err)
		}
		if err := a.add(c); err != nil {
			return err
		}
	}
	// Nothing marks the end of the stream but the reason why the model
	// stopped, so the scanner's error counts only without one.
	if reply.FinishReason == "" {
		if err := events.Err(); err != nil {
			return err
		}
		return io.ErrUnexpectedEOF
	}
	if err := events.Err(); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = reply.EndedBy(err)
	}
	if !a.said || a.unusable {
		return nil
	}
	var err error
	reply.State, err = json.Marshal(a.parts)
	return err
}

func (a *answer) add(c chunk) error {
	if len(c.Error) > 0 && string(c.Error) != "null" {
		return a.Fail(stream.StatusCode(c.Error), c.Error)
	}
	if c.Usage != nil {
		tokens := c.Usage.tokens()
		a.Usage = &tokens
	}
	if c.PromptFeedback.BlockReason != "" {
		a.FinishReason = "content_filter"
	}
	for _, candidate := range c.Candidates {
		for _, raw := range candidate.Content.Parts {
			if err := a.addPart(raw); err != nil {
				return err
			}
		}
		if candidate.FinishReason != "" {
			if err := a.finish(candidate.FinishReason, candidate.FinishMessage); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *answer) addPart(raw json.RawMessage) error {
	var p struct {
		Text             *string       `json:"text"`
		Thought          bool          `json:"thought"`
		ThoughtSignature string        `json:"thoughtSignature"`
		FunctionCall     *functionCall `json:"functionCall"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return fmt.Errorf("decode a part of the answer: %w", err)
	}
	if p.Text != nil && *p.Text == "" && p.ThoughtSignature == "" && p.FunctionCall == nil {
		return nil // Vertex AI refuses such a part when it comes back
	}
	if err := a.Grow(len(raw)); err != nil {
		return err
	}
	a.parts = append(a.parts, raw)
	a.said = a.said || !p.Thought
	if call := p.FunctionCall; call != nil {
		args := string(call.Args)
		if args == "null" {
			args = ""
		}
		if call.Name != llm.ToolName(call.Name) || (args != "" && !llm.ValidToolArguments(args)) {
			a.unusable = true
		}
		a.calls++
		return a.AddToolCall(stream.ToolCallDelta{Index: a.calls - 1, ID: call.ID, Name: call.Name, Arguments: args})
	}
	if p.Text == nil {
		return nil
	}
	if p.Thought {
		return a.Emit(llm.StreamEvent{ReasoningDelta: *p.Text})
	}
	return a.Emit(llm.StreamEvent{TextDelta: *p.Text})
}

// finish takes the reason why the model stopped. message explains some of them.
func (a *answer) finish(reason, message string) error {
	status := 0
	switch reason {
	case "STOP":
		a.FinishReason = "stop"
		if a.calls > 0 {
			a.FinishReason = "tool_calls"
		}
		return nil
	case "MAX_TOKENS", "CONTINUATION":
		a.FinishReason = "length"
		return nil
	case "SAFETY", "RECITATION", "LANGUAGE", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "MODEL_ARMOR", "ESCALATION":
		a.FinishReason = "content_filter"
		return nil
	case "MALFORMED_FUNCTION_CALL", "MALFORMED_RESPONSE", "UNEXPECTED_TOOL_CALL", "OTHER":
		status = http.StatusBadGateway // the model may do better when asked again
	}
	if err := a.Grow(len(reason)); err != nil { // the model wrote something, which costs its tokens
		return err
	}
	return a.Fail(status, []byte(strings.TrimSuffix("the model stopped with "+reason+": "+message, ": ")))
}
