package agent

import "strings"

const (
	workspaceRulesOpen  = "<workspace_rules source=\""
	workspaceRulesClose = "\n</workspace_rules>"
)

// PromptRules are the rules of the workspace as the prompt of a session has them.
type PromptRules struct {
	Source string // the file, "" when there were none
	Text   string
	Same   bool // the file still says so, or there still is none
}

// rootRules is the rule file of the workspace and its text as s was made, both "" for none.
func (s PrefixSnapshot) rootRules() (source, text string) {
	_, rest, _ := strings.Cut(s.SystemMessage.Content, workspaceRulesOpen)
	source, rest, _ = strings.Cut(rest, "\">\n")
	text, _, _ = strings.Cut(rest, workspaceRulesClose)
	return source, text
}

// RulesInPrompt returns them once for each stretch of the conversation: at its beginning, and
// again when it was made shorter and may have lost what it has heard of the file since.
func (s *Session) RulesInPrompt() (rules PromptRules, ok bool) {
	s.mu.Lock()
	prompt, opts, mayRead := s.prefix, s.prefixOpts, s.hasPrefixOpts && s.prefixOpts.WorktreeRoot != ""
	s.mu.Unlock()
	if !mayRead || len(s.rules.Claim([]string{"the rules in the prompt"})) == 0 {
		return PromptRules{}, false
	}
	now, source, err := readRootWorkspaceRules(opts)
	if err != nil {
		return PromptRules{}, false
	}
	now, _, _ = strings.Cut(now, workspaceRulesClose) // as rootRules reads it
	rules.Source, rules.Text = prompt.rootRules()
	rules.Same = rules.Source == source && rules.Text == now
	return rules, true
}
