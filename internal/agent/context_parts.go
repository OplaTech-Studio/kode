package agent

import (
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// ContextPart is one of the things that are sent with every request.
type ContextPart struct {
	Name   string
	Tokens int
}

// ContextUse is what fills the context now, about as the provider counts it: the parts
// are measured by their length and add up to total.
func (s *Session) ContextUse() (parts []ContextPart, total int) {
	prefix, history := s.Prefix(), s.History()
	system := prefix.SystemMessage.Content
	add := func(name string, tokens int) {
		if tokens > 0 {
			parts = append(parts, ContextPart{name, tokens})
			total += tokens
		}
	}
	take := func(tags ...string) (tokens int) {
		for _, tag := range tags {
			from, to := strings.Index(system, "<"+tag), strings.LastIndex(system, "</"+tag+">")
			if from >= 0 && to > from {
				tokens += (to - from) / 4
				system = system[:from] + system[to:]
			}
		}
		return tokens
	}
	rules, memory, skills := take("global_rules", "workspace_rules"), take("user_memory", "pinned_memory"), take("available_skills")
	add("instructions", len(system)/4)
	add("tools", llm.EstimateToolsTokens(prefix.Tools))
	add("rules (AGENTS.md)", rules)
	add("memory (MEMORY.md)", memory)
	add("skills", skills)
	if isCheckpoint(history) {
		add("summary of what was before", llm.EstimateMessagesTokens(history[:1]))
		history = history[1:]
	}
	var said, results []llm.Message
	for _, m := range history {
		if m.Role == llm.RoleTool {
			results = append(results, m)
		} else {
			said = append(said, m)
		}
	}
	add("conversation", llm.EstimateMessagesTokens(said))
	add("results of tools", llm.EstimateMessagesTokens(results))
	counted := s.budget.EstimateTokens(prefix, s.History())
	for i := range parts {
		parts[i].Tokens = parts[i].Tokens * counted / total
	}
	return parts, counted
}
