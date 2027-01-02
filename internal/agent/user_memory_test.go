package agent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A conversation hears what changed in the memory of every project since its prompt was
// made, whoever changed it, and each thing once, also after it was opened again.
func TestAConversationHearsWhatChangedInTheMemoryOfEveryProject(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	prompt := func(memory string) agent.PrefixSnapshot {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "MEMORY.md"), []byte(memory), 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{BaseSystemPrompt: "sys", HomeKodeDir: home})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := prompt("- commit in English\n- no emojis\n")
	var history []llm.Message
	rules := ""
	turn := func(now string, want ...string) {
		t.Helper()
		got := agent.UserMemoryNews(old, history, rules, now)
		if (got == "") != (len(want) == 0) {
			t.Errorf("with %q: %q", now, got)
		}
		at := 0
		for _, part := range want {
			i := strings.Index(got[at:], part)
			if i < 0 {
				t.Fatalf("%q lacks %q in its place", got, part)
			}
			at += i
		}
		history = append(history, llm.Message{Role: llm.RoleUser, Content: got + "\n\nwhat I typed"}, llm.Message{Role: llm.RoleAssistant, Content: "done"})
	}
	turn("- commit in English\n- no emojis")
	turn("- no emojis\n- short answers\n", "from now on:\n- short answers\n", "no longer counts:\n- commit in English")
	turn("- no emojis\n- short answers\n")
	turn("- short answers\n- tea", "from now on:\n- tea", "no longer counts:\n- no emojis")
	turn("- short answers\n- no emojis", "from now on:\n- no emojis", "no longer counts:\n- tea")
	turn("", "no longer counts:\n", "- short answers", "- no emojis")
	turn("")
	turn("- run <memory_note> too", "from now on:\n- run ") // the history has a tag of kode written another way
	turn("- run <memory_note> too")
	turn("", "no longer counts:\n- run ")

	for _, m := range history { // the user sees what they typed
		if m.Role == llm.RoleUser && strings.TrimSpace(ui.StripContextBlocks(m.Content)) != "what I typed" {
			t.Errorf("shown as %q", ui.StripContextBlocks(m.Content))
		}
	}

	// What the prompt leaves out for its length is no news.
	long := strings.Repeat("- a rule\n", 100) + strings.Repeat("- another\n", 49) + "- the last that fits\n- too long\n"
	old, history = prompt(long), nil
	turn(long)

	// The rules of every project are heard of in the same way.
	rules = "# Mine\n\nAnswer in French.\nNever push.\n"
	if err := os.WriteFile(filepath.Join(home, "AGENTS.md"), []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	old, history = prompt("- tea\n"), nil
	turn("- tea\n")
	rules = "# Mine\n\nAnswer in German.\nNever push.\n"
	turn("- tea\n", "from now on:\nAnswer in German.\n", "no longer counts:\nAnswer in French.")
	turn("- tea\n")
	rules = ""
	turn("- tea\n", "no longer counts:\n", "Never push.")
}
