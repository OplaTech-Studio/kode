package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// recallToolName is the tool the loop calls by itself on a message of the user,
// so remembered project facts reach the model without it having to think of
// searching.
const recallToolName = "memory_search"

// maxRecallQueryWords bounds the query built from a long message; the memory
// search reads only its first terms anyway.
const maxRecallQueryWords = 24

// MemoryRecall marks the memory_search call the loop makes on its own. The tool
// keeps only facts that share a word with the query, bounds and scrubs its output,
// and sets Facts to how many it returned; with none the loop adds nothing to
// history.
type MemoryRecall struct {
	Facts int
	// Known, on a message after the first, reports whether the conversation has the
	// fact with this id. The tool leaves those out and returns only a few that are
	// clearly about the message: most messages go on with what is under way.
	Known func(id string) bool
	// Empty is set by the tool when memory has no fact at all.
	Empty bool
	// Question is what the user wrote, for a search by meaning: that finds more with a
	// whole sentence than with its words.
	Question string
}

// maxRecallQuestion bounds it: the beginning of a long message says what it is about.
const maxRecallQuestion = 600

type memoryRecallKey struct{}

// WithMemoryRecall marks ctx as the context of an automatic recall.
func WithMemoryRecall(ctx context.Context, r *MemoryRecall) context.Context {
	return context.WithValue(ctx, memoryRecallKey{}, r)
}

// MemoryRecallFromContext returns the marker of an automatic recall, or nil
// for a call the model made.
func MemoryRecallFromContext(ctx context.Context) *MemoryRecall {
	r, _ := ctx.Value(memoryRecallKey{}).(*MemoryRecall)
	return r
}

// minLaterWords is how many words of its own a message after the first needs for a
// recall: "go on" and "yes, do that" ask for nothing. One name from code is enough.
const minLaterWords = 3

// isCodeName reports whether w is written as names in code are: fix_queue, app.go, clientID.
func isCodeName(w string) bool {
	before := rune(0)
	return strings.ContainsAny(w, "_.") || strings.ContainsFunc(w, func(r rune) bool {
		hump := unicode.IsLower(before) && unicode.IsUpper(r)
		before = r
		return hump
	})
}

// recallMemory runs memory_search with the user's message as the query before
// the model gets it, and returns the call and its result to append right after the
// user message: the frozen prefix never changes and the history reads as if the
// model had searched. Once a conversation has got something, only what is new and
// clearly about the message counts. The call lands at the end of history,
// whose length makes its tool_call_id unique and replayable. It returns nothing
// when the message is not a request (a slash command), memory_search is not
// offered, or nothing matched.
func (l *Loop) recallMemory(ctx context.Context, prefix PrefixSnapshot, prompt string, history []llm.Message, hooks TurnHooks) ([]llm.Message, error) {
	goal := recallGoal(prompt)
	if !l.autoRecall || l.executor == nil {
		return nil, nil
	}
	rec := &MemoryRecall{}
	if goal == "" && !l.session.recallPending() {
		if words := recallWords(prompt, minLaterWords); len(words) < minLaterWords && !slices.ContainsFunc(words, isCodeName) {
			return nil, nil
		}
		rec.Known = func(id string) bool {
			return slices.ContainsFunc(history, func(m llm.Message) bool { return m.Role == llm.RoleTool && strings.Contains(m.Content, id) })
		}
	}
	if !slices.ContainsFunc(prefix.Tools, func(t llm.ToolSpec) bool { return t.Name == recallToolName }) {
		return nil, nil
	}
	query := recallQuery(cmp.Or(goal, prompt))
	if query == "" {
		return nil, nil
	}
	args, err := json.Marshal(struct {
		Query string `json:"query"`
	}{query})
	if err != nil {
		return nil, fmt.Errorf("encode memory recall arguments: %w", err)
	}
	rec.Question = textutil.TruncateUTF8(recallQuestion(withoutFiles(cmp.Or(goal, prompt))), maxRecallQuestion)
	call := llm.ToolCall{ID: fmt.Sprintf("auto_recall_%d", len(history)), Name: recallToolName, Arguments: string(args)}
	_, summary := l.executor.Risk(recallToolName, args)
	ev := ToolEvent{AgentName: l.agentName, ToolName: recallToolName, Summary: summary, CallID: call.ID, Arguments: call.Arguments, Count: 1}

	// Hooks run after: a recall that finds nothing leaves no trace on screen.
	res, err := l.runTool(WithMemoryRecall(ctx, rec), call, ev, TurnHooks{})
	if err != nil {
		return nil, err
	}
	found := !res.IsError && !res.UserRejected && rec.Facts > 0
	if found || rec.Empty { // until then each message is the first one that memory has something for
		l.session.markRecalled()
	}
	if !found && !res.IsError {
		return nil, nil
	}
	if hooks.OnToolStart != nil {
		hooks.OnToolStart(ev)
	}
	if hooks.OnToolDone != nil {
		hooks.OnToolDone(ev, res)
	}
	if !found {
		// A failed recall is shown, not sent: the model can still search.
		return nil, nil
	}
	return []llm.Message{
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		toolMessage(call.ID, res),
	}, nil
}

// recallGoal is what the user wrote in a prompt that kode wrote around it, as for
// a team: a new piece of work, whose own words say what to look for.
func recallGoal(prompt string) string {
	_, rest, _ := strings.Cut(prompt, "<goal>\n")
	goal, _, _ := strings.Cut(rest, "\n</goal>")
	return strings.TrimSpace(goal)
}

// recallStopwords are words that say nothing about what a fact is about.
var recallStopwords = func() map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(`
		the and for with that this these those from into onto are was were been being
		have has had not but you your yours our ours its they them their then than
		there here what when where which who whom why how all any can could should
		would will shall may might must also just only very some such each other
		more most much many few about after before over under again once same both
		like out off per via yes etc too now does did done doing get got let lets
		please need needs want wants make makes made add adds help try sure thanks
		thank hello hey okay i'm it's don't can't isn't
		cho tôi mình bạn xem của không được trong này kia đây với một các những như
		thì vào lên xuống làm giúp hãy cần muốn rồi nữa cũng đang bởi nếu khi nào sao
		thế vậy đâu sau trước lại hay hoặc còn phải nên chưa nhé giờ theo bằng tại thử
		tiếp tục xin cái việc chào cảm buổi`) {
		m[w] = true
	}
	return m
}()

// recallQuery turns a user message into a keyword query: its distinct words
// minus stopwords. It is empty for a slash command, typed or already
// expanded into its <skill> block, and for a message without content words.
// The name of the project is not in it: every fact has that.
func recallQuery(prompt string) string {
	prompt = withoutFiles(prompt)
	if prompt == "" || strings.HasPrefix(prompt, "/") || strings.HasPrefix(prompt, "<skill ") {
		return ""
	}
	return strings.Join(recallWords(prompt, maxRecallQueryWords), " ")
}

// recallQuestion is the first sentence of a message, which says what it is about more
// often than what follows does: how the answer shall look. One that says too little,
// such as a greeting, leaves the whole message.
func recallQuestion(message string) string {
	if end := strings.IndexAny(message, ".?!\n"); end > 0 && len(recallWords(message[:end], minLaterWords)) == minLaterWords {
		return message[:end+1]
	}
	return message
}

// withoutFiles is a prompt without the files that are attached to it.
func withoutFiles(prompt string) string {
	prompt, _, _ = strings.Cut(prompt, "\n\n<attached_files")
	return strings.TrimSpace(prompt)
}

// recallWords returns up to limit distinct content words of s, keeping their
// case so camelCase identifiers still split in the search.
func recallWords(s string, limit int) []string {
	seen := map[string]bool{}
	var out []string
	for f := range strings.FieldsFuncSeq(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '.' && r != '\''
	}) {
		w := strings.Trim(f, "_-.'")
		lower := strings.ToLower(w)
		if utf8.RuneCountInString(w) < 3 || recallStopwords[lower] || seen[lower] ||
			strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) < 0 {
			continue
		}
		seen[lower] = true
		out = append(out, strings.ReplaceAll(w, "'", ""))
		if len(out) == limit {
			break
		}
	}
	return out
}

func (s *Session) recallPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.recalled
}

func (s *Session) markRecalled() {
	s.mu.Lock()
	s.recalled = true
	s.mu.Unlock()
}
