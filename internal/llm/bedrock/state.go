package bedrock

import (
	"encoding/json"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// state is what llm.ProviderState holds for an answer of Bedrock: its reasoning,
// which goes back unchanged, and where that stood between text and tool calls.
type state struct {
	// Restart is set on an answer that was given after Bedrock refused the
	// reasoning before it. No older reasoning is sent again.
	Restart bool   `json:"restart,omitempty"`
	Parts   []part `json:"parts,omitempty"`
}

// part is reasoning, the next Text bytes of the message, or its next tool call.
type part struct {
	Reasoning *reasoning `json:"reasoning,omitempty"`
	Text      int        `json:"text,omitempty"`
	Tool      bool       `json:"tool,omitempty"`
}

// state returns the state of a finished answer, nil when it needs none.
// Reasoning without a signature is not kept: the models that send it do not take
// it back.
func (a *answer) state(restart bool) ([]byte, error) {
	s := state{Restart: restart}
	reasoned := false
	for _, p := range a.parts {
		switch {
		case len(p.signature) > 0:
			s.Parts = append(s.Parts, part{Reasoning: &reasoning{Text: &reasoningText{Text: string(p.thought), Signature: string(p.signature)}}})
			reasoned = true
		case len(p.encrypted) > 0:
			s.Parts = append(s.Parts, part{Reasoning: &reasoning{Redacted: p.encrypted}})
			reasoned = true
		case p.text > 0 || p.tool:
			s.Parts = append(s.Parts, part{Text: p.text, Tool: p.tool})
		}
	}
	if !reasoned && !restart {
		return nil, nil
	}
	return json.Marshal(s)
}

// loadStates returns the state of each message, from the last restart on.
func loadStates(messages []llm.Message) []state {
	states := make([]state, len(messages))
	for i := len(messages) - 1; i >= 0; i-- {
		saved := messages[i].State
		if saved == nil {
			continue
		}
		var s state
		if json.Unmarshal(saved.Data, &s) != nil {
			continue
		}
		states[i] = s
		if s.Restart {
			break
		}
	}
	return states
}

func withoutState(messages []llm.Message) []llm.Message {
	out := make([]llm.Message, len(messages))
	for i, m := range messages {
		m.State = nil
		out[i] = m
	}
	return out
}
