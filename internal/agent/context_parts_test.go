package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestContextUseNamesWhatFillsIt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("Use tabs. ", 400)), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewSession(SessionOptions{Prefix: PrefixOptions{WorktreeRoot: root, Tools: []llm.ToolSpec{{Name: "bash", Description: strings.Repeat("d", 800)}}}})
	if err != nil {
		t.Fatal(err)
	}
	s.setHistory([]llm.Message{
		{Role: llm.RoleUser, Content: strings.Repeat("q", 400)},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "bash", Arguments: "{}"}}},
		{Role: llm.RoleTool, ToolCallID: "1", Content: strings.Repeat("r", 8000)},
		{Role: llm.RoleAssistant, Content: "done"},
	})
	parts, total := s.ContextUse()
	got, sum := map[string]int{}, 0
	for _, p := range parts {
		got[p.Name] = p.Tokens
		sum += p.Tokens
	}
	if sum > total || sum < total-len(parts) {
		t.Errorf("the parts are %d tokens, all is %d", sum, total)
	}
	for name, about := range map[string]int{"rules (AGENTS.md)": 1000, "tools": 200, "conversation": 120, "results of tools": 2000} {
		if n := got[name]; n < about*8/10 || n > about*12/10 {
			t.Errorf("%s: %d tokens, want about %d", name, n, about)
		}
	}
	if got["instructions"] == 0 || got["skills"] != 0 {
		t.Errorf("parts: %v", parts)
	}
	s.budget.RecordTurnUsage(4, llm.TokenUsage{InputTokens: 2 * total}, true)
	if _, counted := s.ContextUse(); counted != 2*total {
		t.Errorf("the provider counted %d, shown are %d", 2*total, counted)
	}
}
