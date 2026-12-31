package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestEveryQueuedMessageHasARowInANarrowTerminal(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 28, 16)
	r.typeKeys(t, "one\rtwo\r")
	r.settle(t)
	rows := strings.Join(r.waitScreen(t, "the last message", shows("queued: two")), "\n")
	if !strings.Contains(rows, "queued: one") {
		t.Errorf("the box shows\n%s", rows)
	}
}

// The box is empty once the mark of a paste is deleted, and enter in an empty box
// sends nothing.
func TestEnterAfterAPasteWasDeletedSendsNothing(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 16)
	ch := r.readLine()
	r.waitPrompt(t)
	r.typeKeys(t, pasteStartSeq+strings.Repeat("line\n", 40)+pasteEndSeq)
	r.settle(t)
	r.typeKeys(t, "\x15")
	r.settle(t)
	r.typeKeys(t, "\r")
	r.settle(t)
	r.typeKeys(t, "hello\r")
	select {
	case line := <-ch:
		if line != "hello" {
			t.Errorf("it sent %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was sent")
	}
}

// Line ends of Windows are no text of the line, but a change of them is shown.
func TestADiffShowsLineEndsOnlyWhereTheyChange(t *testing.T) {
	t.Parallel()
	for text, shown := range map[string]bool{
		"@@ -1,2 +1,2 @@\n func main() {\r\n-\told()\r\n+\tnew()\r\n": false,
		"@@ -1 +1 @@\n-old\n+old\r\n":                                 true,
	} {
		rows, _, _ := layoutDiff(NewStyles(true), text, 60)
		if got := strings.Contains(strings.Join(rows, "\n"), `\x0d`); got != shown {
			t.Errorf("%q shows line ends: %v, want %v", text, got, shown)
		}
	}
}

// The message that stands for a summarized conversation was not typed by the user.
func TestAResumedConversationShowsNoSummaryAsAPrompt(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	r := NewRenderer(&out, NewStyles(true))
	r.SetInteractive(func() int { return 80 })
	r.Transcript([]llm.Message{
		{Role: llm.RoleUser, Content: CheckpointHeader + "\n<checkpoint>\n## Goal\n- fix the parser\n</checkpoint>"}, {Role: llm.RoleAssistant, Content: "Checkpoint loaded."},
		{Role: llm.RoleUser, Content: "deploy it"}, {Role: llm.RoleAssistant, Content: "I will"},
		{Role: llm.RoleUser, Content: SentOnHeader + "was cut off] Go on"}, {Role: llm.RoleAssistant, Content: "done"},
	}, nil)
	if got := out.String(); strings.Contains(got, "heckpoint") || strings.Contains(got, "cut off") || !strings.Contains(got, "what came before was summarized") || !strings.Contains(got, "> deploy it") {
		t.Errorf("it shows\n%s", got)
	}
}

// What a command takes is never cut in the menu: it is there whole, or not at all.
func TestTheMenuShowsWhatACommandTakesWholeOrNotAtAll(t *testing.T) {
	t.Parallel()
	const takes = "[id|name|latest|search <words>|delete]"
	for cols, whole := range map[int]bool{100: true, 60: false} {
		r := newFullscreenRig(t, cols, 20)
		r.ed.mu.Lock()
		r.ed.commands = func() []SlashItem {
			return []SlashItem{{Name: "resume", ArgHint: takes, Description: "continue a saved session, or find or delete one"}}
		}
		r.ed.mu.Unlock()
		r.typeKeys(t, "/resume")
		text := strings.Join(r.waitScreen(t, "the menu", shows("❯ /resume ")), "\n")
		if strings.Contains(text, takes) != whole || !whole && strings.Contains(text, "[id") {
			t.Errorf("%d columns:\n%s", cols, text)
		}
	}
}
