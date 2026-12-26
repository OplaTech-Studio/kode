package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// savedMessage is the line above the text of a message in the file with what a
// compaction replaced. The text stands below it as it is, in so many lines, where
// read_file and grep can find it.
type savedMessage struct {
	llm.Message
	Content string `json:"content,omitempty"` // stays empty, in place of that of the message
	Lines   int    `json:"lines"`
}

var errCutOff = errors.New("the file with the replaced messages is cut off")

func encodeConversation(msgs []llm.Message) string {
	var b strings.Builder
	heads := newJSONLineWriter(&b)
	for _, m := range msgs {
		_ = heads.Write(savedMessage{Message: m, Lines: strings.Count(m.Content, "\n") + 1}) // plain values always encode
		b.WriteString(m.Content + "\n")
	}
	return b.String()
}

func decodeConversation(text string) (msgs []llm.Message, err error) {
	lines := strings.Split(text, "\n")
	for len(lines) > 1 {
		var head savedMessage
		if err := json.Unmarshal([]byte(lines[0]), &head); err != nil {
			return nil, err
		}
		if head.Lines < 1 || head.Lines >= len(lines) {
			return nil, errCutOff
		}
		head.Message.Content = strings.Join(lines[1:1+head.Lines], "\n")
		msgs, lines = append(msgs, head.Message), lines[1+head.Lines:]
	}
	if lines[0] != "" {
		return nil, errCutOff
	}
	return msgs, nil
}

// saveReplaced writes the messages that a compaction takes out of a conversation
// of this session, or of one of its sub-agents, to a file in the log directory.
// Commands can read there, so no secret may be in it, also none that the model
// wrote.
func (a *app) saveReplaced(msgs []llm.Message) string {
	if a.sessionID == nil {
		return ""
	}
	msgs = slices.Clone(msgs)
	for i, m := range msgs {
		msgs[i].ToolCalls = slices.Clone(m.ToolCalls)
		if len(m.Images) > 0 {
			msgs[i].Images, msgs[i].Content = nil, m.Content+agent.AgedImagesNote
		}
	}
	scrub := newEventScrubber(a.Config)
	redactMessages(msgs, scrub)
	for i, m := range msgs {
		if m.Role == llm.RoleAssistant {
			msgs[i].Content, msgs[i].ReasoningContent = scrub.Clean(m.Content), scrub.Clean(m.ReasoningContent)
		}
	}
	file := a.Checkpoints.SaveConversation(a.sessionID(), encodeConversation(msgs))
	if file == "" {
		a.warnOnce("the messages that a summary replaced could not be saved to " + a.Workspace.TmpDir)
	}
	return file
}

// wholeConversation returns hist with the messages that compactions replaced
// before each summary. lost is why those before the first one are not there.
func (a *app) wholeConversation(hist []llm.Message) (whole []llm.Message, lost error) {
	file := agent.ReplacedIn(hist)
	if file == "" {
		return hist, nil
	}
	text, err := a.Checkpoints.Conversation(file)
	if err != nil {
		return hist, err
	}
	older, err := decodeConversation(text)
	if err != nil {
		return hist, err
	}
	older, lost = a.wholeConversation(older)
	if strings.Contains(hist[0].Content, agent.RunningTurnNote) && len(hist) > 2 {
		hist = slices.Delete(slices.Clone(hist), 2, 3) // the message of the turn is among the older ones
	}
	return slices.Concat(older, hist), lost
}
