package agent

import (
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	userMemoryTag  = "user_memory_news"
	userMemoryNew  = "The user wants this in every project from now on:"
	userMemoryGone = "The user took this back, so it no longer counts:"
)

// UserMemoryNews is what the model has to hear before its next turn about the rules and the
// memory of every project, or "". The prompt says what they were when the session began, which
// may be weeks ago, and history what the conversation has heard since. rules and now are the
// texts of them: it may read neither of the files itself.
func UserMemoryNews(prompt PrefixSnapshot, history []llm.Message, rules, now string) string {
	known := userMemoryLines(prompt.globalRules() + "\n" + prompt.UserMemory())
	for _, m := range history {
		if m.Role == llm.RoleUser {
			known = afterNews(known, m.Content)
		}
	}
	now, _ = capPinnedMemory(now) // as the prompt has it
	rules, _, _ = strings.Cut(rules, globalRulesClose)
	lines := userMemoryLines(rules + "\n" + now)
	var parts []string
	if came := without(lines, known); len(came) > 0 {
		parts = append(parts, userMemoryNew+"\n"+strings.Join(came, "\n"))
	}
	if gone := without(known, lines); len(gone) > 0 {
		parts = append(parts, userMemoryGone+"\n"+strings.Join(gone, "\n"))
	}
	if len(parts) == 0 {
		return ""
	}
	return ui.ContextBlock(userMemoryTag, strings.Join(parts, "\n"))
}

// afterNews is known after the news that text holds.
func afterNews(known []string, text string) []string {
	for {
		_, rest, found := strings.Cut(text, "<"+userMemoryTag+">")
		if !found {
			return known
		}
		block, after, _ := strings.Cut(rest, "</"+userMemoryTag+">")
		text = after
		came := true
		for _, line := range userMemoryLines(block) {
			switch {
			case line == userMemoryNew:
				came = true
			case line == userMemoryGone:
				came = false
			case came:
				known = append(known, line)
			default:
				known = without(known, []string{line})
			}
		}
	}
}

func without(lines, others []string) []string {
	return slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return slices.Contains(others, l) })
}

// userMemoryLines are the lines of text as they stand in the history: one that names a
// tag of kode is written another way there.
func userMemoryLines(text string) (lines []string) {
	for l := range strings.SplitSeq(ui.EscapeContext(text), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}
