package anthropic

import (
	"encoding/json"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// sentPrefix is what an answer remembers of the request that asked for it.
type sentPrefix struct {
	// Prefix is the hash of all that was sent. The thinking in the answer goes
	// back only after the same.
	Prefix []byte `json:"prefix,omitempty"`
	// Bare says that no thinking was sent. The API takes only an unbroken run
	// of it, so what was thought before stays out from then on.
	Bare bool `json:"bare,omitempty"`
}

// answerState is what kode keeps of an answer for the next requests.
type answerState struct {
	sentPrefix
	// Discard says that the API wants no part of the answer back.
	Discard bool   `json:"discard,omitempty"`
	Parts   []part `json:"parts,omitempty"`
}

// part is a content block of an answer: thinking as it came, so many bytes of
// the message's text, or, when both are missing, its next tool call.
type part struct {
	Thinking *block `json:"thinking,omitempty"`
	Text     int    `json:"text,omitempty"`
}

// stateOf returns the state of an answer. One that does not fit the message,
// or was made by another provider, gives the text and then the calls.
func stateOf(m llm.Message) answerState {
	var s answerState
	if m.State != nil && json.Unmarshal(m.State.Data, &s) == nil {
		text, calls := 0, 0
		for _, p := range s.Parts {
			switch {
			case p.Thinking != nil:
			case p.Text > 0:
				text += p.Text
			default:
				calls++
			}
		}
		if s.Discard || text == len(m.Content) && calls == len(m.ToolCalls) {
			return s
		}
	}
	plain := make([]part, 0, 1+len(m.ToolCalls))
	if m.Content != "" {
		plain = append(plain, part{Text: len(m.Content)})
	}
	return answerState{Parts: append(plain, make([]part, len(m.ToolCalls))...)}
}

// firstWithThinking returns the index of the last answer to a request without
// thinking, or 0: what was thought before it was left out then.
func firstWithThinking(messages []llm.Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].State != nil && stateOf(messages[i]).Bare {
			return i
		}
	}
	return 0
}
