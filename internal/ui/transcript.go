package ui

import (
	"fmt"
	"io"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// Transcript reprints a restored conversation the way it looked live: the
// last user turns, each prompt shaded after "> ", assistant text rendered as
// Markdown after ⏺, and every tool call as its one-line status, ✗ with the
// reason when its result reads as a failure; tool output is left out. One
// blank line separates the blocks: a prompt, an answer, a group of tool
// lines. label names a tool call the way the live status line does; nil
// uses the tool name.
func (r *Renderer) Transcript(history []llm.Message, label func(name, args string) string) {
	turns := transcriptMaxTurns
	if s, ok := r.rows.w.(*Screen); ok && s.Active() {
		turns = transcriptPageTurns
	}
	start := transcriptStart(history, turns)
	t := &transcript{r: r, results: transcriptResults(history, start), label: label, imgBudget: maxImageBytesPerStream}
	if start > 0 {
		t.begin()
		t.b.WriteString("  " + r.styles.Dim(fmt.Sprintf("… %d earlier messages", start)) + "\n")
	}
	for i, m := range history[start:] {
		if at := start + i; at == 1 && strings.HasPrefix(history[0].Content, CheckpointHeader) {
			continue // the answer to it is kode's, too
		}
		t.message(m)
	}
	_, _ = io.WriteString(r.out, t.b.String())
}

// CheckpointHeader opens the message that stands for a conversation once it is
// summarized. The user has not typed it.
const CheckpointHeader = "[Session Compaction Checkpoint]"

// These open the messages with which kode sends the model on in the middle of a turn: with
// what a Stop hook objects to, and after a reply that led nowhere. Saved sessions hold
// them, so their bytes must not change.
const (
	StopFeedbackHeader = "[hook blocked stop; address the feedback below before finishing]\n"
	SentOnHeader       = "[kode: the last reply "
)

// SaidByKode reports whether text, of a user message, is not from the user but such a message.
func SaidByKode(text string) bool {
	return strings.HasPrefix(text, StopFeedbackHeader) || strings.HasPrefix(text, SentOnHeader)
}

// transcript writes a restored conversation into its builder, holding the tool
// results of the reprinted turns, the label and the image budget they share.
type transcript struct {
	r       *Renderer
	b       strings.Builder
	results map[string]llm.Message
	label   func(name, args string) string
	// imgBudget is one budget for the whole transcript: it bounds what a
	// resume draws.
	imgBudget int
}

// transcriptStart is the index of the first message of the last most user turns.
func transcriptStart(history []llm.Message, most int) int {
	turns := 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != llm.RoleUser || strings.HasPrefix(history[i].Content, CheckpointHeader) || SaidByKode(history[i].Content) {
			continue
		}
		if turns++; turns == most {
			return i
		}
	}
	return 0
}

// transcriptResults indexes the tool results of the reprinted turns by the
// call they answer.
func transcriptResults(history []llm.Message, start int) map[string]llm.Message {
	results := make(map[string]llm.Message)
	for _, m := range history[start:] {
		if m.Role == llm.RoleTool {
			results[m.ToolCallID] = m
		}
	}
	return results
}

// begin separates two entries with one blank line.
func (t *transcript) begin() {
	if t.b.Len() > 0 {
		t.b.WriteString("\n")
	}
}

// message reprints one message of the conversation.
func (t *transcript) message(m llm.Message) {
	switch m.Role {
	case llm.RoleUser:
		t.user(m)
	case llm.RoleAssistant:
		t.assistant(m)
	}
}

// user reprints a user message: each bash-mode run after "! " with its
// output, then what the user typed after "> ".
func (t *transcript) user(m llm.Message) {
	if strings.HasPrefix(m.Content, CheckpointHeader) {
		t.begin()
		t.b.WriteString("  " + t.r.styles.Dim("… what came before was summarized") + "\n")
		return
	}
	if SaidByKode(m.Content) {
		return
	}
	runs, rest := SplitBashContext(m.Content)
	for _, run := range runs {
		t.begin()
		t.r.transcriptPrompt(&t.b, "!", strings.TrimSpace(run.Command))
		t.r.writeBashOutput(&t.b, run)
	}
	if text := strings.TrimSpace(strings.ReplaceAll(TypedText(rest), "\r\n", "\n")); text != "" {
		t.begin()
		t.r.transcriptPrompt(&t.b, ">", text)
		t.r.attached(&t.b, m.Images, &t.imgBudget)
	}
}

// assistant reprints an assistant message: its text as Markdown, then one
// line per tool call.
func (t *transcript) assistant(m llm.Message) {
	if text := strings.TrimSpace(strings.ReplaceAll(m.Content, "\r\n", "\n")); text != "" {
		t.begin()
		t.r.markdown(&t.b, text, &t.imgBudget)
	}
	for _, tc := range m.ToolCalls {
		t.toolCall(tc)
	}
}

// toolCall reprints one tool call as its one-line status, with the reason
// when its result reads as a failure.
func (t *transcript) toolCall(tc llm.ToolCall) {
	text := tc.Name
	if t.label != nil {
		text = t.label(tc.Name, tc.Arguments)
	}
	res, ok := t.results[tc.ID]
	failed := ok && res.IsError
	reason, outcome := "", toolOK
	if failed {
		reason = ellipsize(flatten(firstLine(res.Content)), 80)
		outcome = toolFailed
	}
	if what, note, _ := strings.Cut(firstLine(res.Content), "; feedback: "); failed && strings.HasSuffix(what, " was not approved") {
		reason, outcome = "Declined: "+ellipsize(flatten(firstNonEmpty(note, "not done")), 80), toolDeclined
	}
	if failed && tc.Name == "ask_user" && strings.HasPrefix(res.Content, "user ") { // closed it, with esc or Ctrl+C
		reason, outcome = "Not answered", toolDeclined
	}
	t.begin()
	t.b.WriteString(t.r.toolEntry("", text, reason, outcome, -1))
}
