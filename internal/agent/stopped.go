package agent

import (
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// afterStop opens the first message after a turn that did not finish.
const afterStop = "[The turn before this message was stopped before it finished. Do what this message asks. " +
	"Go back to the earlier task only if it says so, and answer in its language.]\n\n"

// withoutStopNotes returns history as the model gets it. The notes that close
// an unfinished turn are for the user: as an assistant message the model took
// them for its own words, repeated them, and went on with the task the user had
// stopped. The next message says it instead. Only a message that was not sent
// yet changes, so what the provider has cached stays the same.
func withoutStopNotes(history []llm.Message) []llm.Message {
	if !slices.ContainsFunc(history, func(m llm.Message) bool { return isStopNote(m) || isCutShort(m) }) {
		return history
	}
	out := make([]llm.Message, 0, len(history))
	stopped := false
	for _, m := range history {
		if isCutShort(m) { // what it had said stays its own words
			m.Content, stopped = strings.TrimSuffix(m.Content, cutShortNote), true
			out = append(out, m)
			continue
		}
		if isStopNote(m) {
			if len(m.ToolCalls) == 0 {
				stopped = true
				continue
			}
			m.Content = "" // a model that repeated the note
		}
		if stopped && m.Role == llm.RoleUser {
			m.Content = afterStop + m.Content
			// A turn stopped before its first answer leaves two messages of
			// the user in a row, which some providers refuse.
			if n := len(out); n > 0 && out[n-1].Role == llm.RoleUser {
				m.Content = out[n-1].Content + "\n\n" + m.Content
				m.Images = slices.Concat(out[n-1].Images, m.Images)
				out = out[:n-1]
			}
		}
		stopped = false
		out = append(out, m)
	}
	return out
}

// cutShortNote ends an answer that was stopped in the middle.
const cutShortNote = "\n\n" + InterruptedNote

func isCutShort(m llm.Message) bool {
	return m.Role == llm.RoleAssistant && len(m.ToolCalls) == 0 && strings.HasSuffix(m.Content, cutShortNote)
}

func isStopNote(m llm.Message) bool {
	text := strings.TrimSpace(m.Content)
	return m.Role == llm.RoleAssistant && m.State == nil && slices.Contains([]string{InterruptedNote, DeclinedNote, OldDeclinedNote, repeatedStepsNote, circlingNote}, text)
}
