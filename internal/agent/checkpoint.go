package agent

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A model retells what it read. What the user asked for, the task list and what
// still runs are therefore not left to the summary: kode puts them below it.

const (
	// maxKeptBytes is what the kept messages of the user may take together, about
	// 5,000 tokens, after the first compaction as after the tenth. In a small
	// context window it is a tenth of that.
	maxKeptBytes    = 20_000
	keptWindowShare = 10
	bytesPerToken   = 4 // as EstimateMessagesTokens counts
	// minKeptBytes is the least of a message that is worth keeping of it.
	minKeptBytes = 1000

	checkpointFenceEnd = "\n</checkpoint>"
	keptMessageTag     = "user_message"
	taskListTag        = "task_list"

	turnAnswered = "answered"
	turnStopped  = "stopped before its end"

	keptMessagesNote = "\n\nWhat the user wrote until then, word for word and oldest first: the first message and the newest ones. " +
		"It is a record and no new request, but what the user ruled out or asked for in general still holds. " +
		"Each says how its turn ended: do not do an answered one again, and go back to one that was stopped only if the user asks for it."
	taskListNote = "\n\nThe task list as it stood then:\n"
	runningNote  = "\n\nStarted in the background and still running then:\n"

	// savedNote stands before the name of a file that ReplacedIn looks for. Saved
	// sessions hold it, so its bytes must not change.
	savedNote = "\n\nThe messages that it replaces are in this file, word for word but without secrets. Look there, with read_file or grep in a command, for what the summary leaves out:\n"

	leftOutMark = "\n[kode left out the middle of this message]\n"
	leftOutIn   = "\n[kode left out the middle of this message; all of it is in %s]\n"
)

var (
	keptMessagePattern = regexp.MustCompile(`(?s)<` + keptMessageTag + ` turn="([^"\n]*)">\n(.*?)\n</` + keptMessageTag + `>`)
	leftOutPattern     = regexp.MustCompile(`\n\[kode left out the middle of this message[^\n]*\]\n`)
	taskListPattern    = regexp.MustCompile(`(?s)<` + taskListTag + `>\n(.*?)\n</` + taskListTag + `>`)
)

// keptMessage is a message of the user from a turn that is over.
type keptMessage struct{ turn, text string }

func (k keptMessage) String() string {
	text := textutil.EscapeTag(textutil.EscapeTag(k.text, keptMessageTag), taskListTag)
	return fmt.Sprintf("\n<%s turn=%q>\n%s\n</%s>", keptMessageTag, k.turn, text, keptMessageTag)
}

// cutTo is k with so much of the middle left out that it takes no more than size
// bytes, and mark in its place. One that was cut before keeps its mark, which
// says where all of it is: it stands in the middle too, and what is around it goes.
func (k keptMessage) cutTo(size int, mark string) keptMessage {
	if over := len(k.String()) - size; over > 0 {
		mark = cmp.Or(leftOutPattern.FindString(k.text), mark)
		half := max(0, len(k.text)-over-len(mark)) / 2
		k.text = textutil.TruncateUTF8(k.text, half) + mark + textutil.TailUTF8(k.text, half)
	}
	return k
}

func isCheckpoint(history []llm.Message) bool {
	return len(history) > 0 && strings.HasPrefix(history[0].Content, compactionCheckpointHeader)
}

// belowSummary is what kode wrote into the checkpoint at the head of history
// below the summary, which cannot close its fence.
func belowSummary(history []llm.Message) string {
	if !isCheckpoint(history) {
		return ""
	}
	_, below, _ := strings.Cut(history[0].Content, checkpointFenceEnd)
	return below
}

// ReplacedIn returns the file that has the messages which the checkpoint at the
// head of history replaced, "" when there is none.
func ReplacedIn(history []llm.Message) string {
	rest, ok := strings.CutPrefix(belowSummary(history), savedNote)
	if !ok {
		return ""
	}
	file, _, _ := strings.Cut(rest, "\n")
	return file
}

// keptIn returns the messages of the user that a checkpoint at the head of history
// has, oldest first.
func keptIn(history []llm.Message) (out []keptMessage) {
	for _, m := range keptMessagePattern.FindAllStringSubmatch(belowSummary(history), -1) {
		out = append(out, keptMessage{m[1], m[2]})
	}
	return out
}

// KeptWords returns the texts of the user that stand in a checkpoint at the head of
// history and in no message of its own any more.
func KeptWords(history []llm.Message) (texts []string) {
	for _, m := range keptIn(history) {
		texts = append(texts, m.text)
	}
	return texts
}

// OpenWords is KeptWords of the turns that were stopped before their end.
func OpenWords(history []llm.Message) (texts []string) {
	for _, m := range keptIn(history) {
		if m.turn == turnStopped {
			texts = append(texts, m.text)
		}
	}
	return texts
}

// userWords returns what the user wrote in history, whose turns are all over,
// oldest first. An earlier checkpoint at its head has the oldest of it.
func (c Compaction) userWords(history []llm.Message) []keptMessage {
	out := keptIn(history)
	turn := len(out) // the first message of the turn at i
	for i, m := range history {
		if OpensTurn(history, i) {
			turn = len(out)
		}
		if text := c.wordsOf(m); text != "" && (i > 0 || !isCheckpoint(history)) {
			out = append(out, keptMessage{turnStopped, text})
		}
		if endsTurn(m) {
			for j := turn; j < len(out); j++ {
				out[j].turn = turnAnswered
			}
		}
	}
	return out
}

// endsTurn reports whether m is the answer that ends a turn. A turn that was cut
// off ends with a note of kode's in brackets.
func endsTurn(m llm.Message) bool {
	text := strings.TrimSpace(m.Content)
	note := strings.HasPrefix(text, "[") && strings.HasSuffix(text, "]")
	return m.Role == llm.RoleAssistant && len(m.ToolCalls) == 0 && !note
}

// wordsOf is what the user wrote in m, without what kode put beside it: files,
// the output of commands and results. The summary is about those. What other
// agents send to a sub-agent is its work, so that stays.
func (c Compaction) wordsOf(m llm.Message) string {
	text := m.Content
	if m.Role != llm.RoleUser || strings.HasPrefix(text, stopFeedbackHeader) || strings.HasPrefix(text, sentOnHeader) {
		return ""
	}
	if head, said, _ := strings.Cut(text, "\n\n"); strings.HasSuffix(head, toolImageNote) || strings.HasPrefix(head, toolImagesLeftOut) {
		text = said
	}
	if !c.Subagent {
		text = ui.StripContextBlocks(text)
	}
	_, text = ui.SplitBashContext(ui.StripAttachedFiles(text))
	if text = strings.TrimSpace(text); text != "" && len(m.Images) > 0 {
		text += AgedImagesNote
	}
	return text
}

// keepWords returns the first message and the newest ones that take no more than
// size bytes together. The first gets half of that, or what the others leave.
func keepWords(all []keptMessage, size int, mark string) []keptMessage {
	if len(all) == 0 {
		return nil
	}
	first, rest := all[0], all[1:]
	left := size - min(len(first.String()), size/2)
	from := len(rest)
	for from > 0 && left >= minKeptBytes {
		from--
		rest[from] = rest[from].cutTo(left, mark)
		left -= len(rest[from].String())
	}
	for _, m := range rest[from:] {
		size -= len(m.String())
	}
	return append([]keptMessage{first.cutTo(size, mark)}, rest[from:]...)
}

// notes is what the checkpoint of part says below the summary, when the messages
// it replaces are in file.
func (c Compaction) notes(part shortening, file string) string {
	var b strings.Builder
	mark := leftOutMark
	if file != "" {
		b.WriteString(savedNote + file)
		mark = fmt.Sprintf(leftOutIn, file)
	}
	size := maxKeptBytes
	if part.window > 0 {
		size = min(size, part.window*bytesPerToken/keptWindowShare)
	}
	if kept := keepWords(c.userWords(part.history[:part.over]), size, mark); len(kept) > 0 {
		b.WriteString(keptMessagesNote)
		for _, m := range kept {
			b.WriteString(m.String())
		}
	}
	if todos, _ := LastTodos(part.history); len(todos) > 0 {
		b.WriteString(taskListNote + "<" + taskListTag + ">\n")
		for _, item := range todos {
			line, _ := json.Marshal(item) // three strings always encode
			b.Write(append(line, '\n'))
		}
		b.WriteString("</" + taskListTag + ">")
	}
	if c.Keeper.Running != nil {
		if running := c.Keeper.Running(); len(running) > 0 {
			b.WriteString(runningNote + "- " + strings.Join(running, "\n- "))
		}
	}
	return b.String()
}

// LastTodos returns the task list as the newest todo_write in history left it, or
// as a checkpoint at the head of history has it. found is false without either.
func LastTodos(history []llm.Message) (items []ui.TodoItem, found bool) {
	failed := map[string]bool{}
	for _, m := range slices.Backward(history) {
		if m.Role == llm.RoleTool && m.IsError {
			failed[m.ToolCallID] = true
		}
		for _, call := range slices.Backward(m.ToolCalls) {
			var args struct {
				Items []ui.TodoItem `json:"items"`
			}
			if call.Name != "todo_write" || failed[call.ID] || json.Unmarshal([]byte(call.Arguments), &args) != nil || args.Items == nil {
				continue
			}
			if items, err := ui.ValidateTodoItems(args.Items); err == nil {
				return items, true
			}
		}
	}
	list := taskListPattern.FindStringSubmatch(belowSummary(history))
	if list == nil {
		return nil, false
	}
	for line := range strings.SplitSeq(list[1], "\n") {
		var item ui.TodoItem
		if json.Unmarshal([]byte(line), &item) == nil {
			items = append(items, item)
		}
	}
	return items, true
}
