package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// recallToolName is the tool the loop calls by itself on the first message of
// a session, so remembered project facts reach the model without it having to
// think of searching.
const recallToolName = "memory_search"

// maxRecallQueryWords bounds the query built from a long message; the memory
// search reads only its first terms anyway.
const maxRecallQueryWords = 24

// MemoryRecall marks the memory_search call the loop makes on its own at the
// start of a session. The tool keeps only facts that share a word with the
// query, bounds and scrubs its output, and sets Facts to how many it returned;
// with none the loop adds nothing to history.
type MemoryRecall struct {
	Facts int
}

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

// recallMemory runs memory_search with the user's message as the query before
// the first model request of a session, and returns the call and its result
// to append right after the user message: the frozen prefix never changes and
// the history reads as if the model had searched. at is the history index the
// call lands on, which makes its tool_call_id unique and replayable. It
// returns nothing when the session already recalled and prompt begins no team,
// the message is not a request (a slash command), memory_search is not offered, or nothing matched.
func (l *Loop) recallMemory(ctx context.Context, prefix PrefixSnapshot, prompt string, at int, hooks TurnHooks) ([]llm.Message, error) {
	goal := recallGoal(prompt)
	if !l.autoRecall || l.executor == nil || goal == "" && !l.session.recallPending() {
		return nil, nil
	}
	if !slices.ContainsFunc(prefix.Tools, func(t llm.ToolSpec) bool { return t.Name == recallToolName }) {
		return nil, nil
	}
	query := recallQuery(cmp.Or(goal, prompt), l.session.worktreeName())
	if query == "" {
		return nil, nil
	}
	args, err := json.Marshal(struct {
		Query string `json:"query"`
	}{query})
	if err != nil {
		return nil, fmt.Errorf("encode memory recall arguments: %w", err)
	}
	call := llm.ToolCall{ID: fmt.Sprintf("auto_recall_%d", at), Name: recallToolName, Arguments: string(args)}
	_, summary := l.executor.Risk(recallToolName, args)
	ev := ToolEvent{AgentName: l.agentName, ToolName: recallToolName, Summary: summary, CallID: call.ID, Arguments: call.Arguments, Count: 1}

	rec := &MemoryRecall{}
	// Hooks run after: a recall that finds nothing leaves no trace on screen.
	res, err := l.runTool(WithMemoryRecall(ctx, rec), call, ev, TurnHooks{})
	if err != nil {
		return nil, err
	}
	l.session.markRecalled()
	found := !res.IsError && !res.UserRejected && rec.Facts > 0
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
		thank hello okay i'm it's don't can't isn't`) {
		m[w] = true
	}
	return m
}()

// recallQuery turns a user message into a keyword query: the worktree name
// first (facts often name the project), then the message's distinct words
// minus stopwords. It is empty for a slash command, typed or already
// expanded into its <skill> block, and for a message without content words.
func recallQuery(prompt, worktree string) string {
	if idx := strings.Index(prompt, "\n\n<attached_files"); idx >= 0 {
		prompt = prompt[:idx]
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" || strings.HasPrefix(prompt, "/") || strings.HasPrefix(prompt, "<skill ") {
		return ""
	}
	words := recallWords(prompt, maxRecallQueryWords)
	if len(words) == 0 {
		return ""
	}
	if name := recallWords(worktree, 1); len(name) == 1 &&
		!slices.ContainsFunc(words, func(w string) bool { return strings.EqualFold(w, name[0]) }) {
		words = append(name, words...)
	}
	return strings.Join(words, " ")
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

// worktreeName is the base name of the session's worktree, or "".
func (s *Session) worktreeName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasPrefixOpts || strings.TrimSpace(s.prefixOpts.WorktreeRoot) == "" {
		return ""
	}
	return filepath.Base(s.prefixOpts.WorktreeRoot)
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
