package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestPromptHistoryKeepsPromptsAcrossSessions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	h := newPromptHistory(filepath.Join(dir, "projects", "repo"))
	if got := h.Load(); len(got) != 0 {
		t.Fatalf("a new project has history %v", got)
	}
	h.Append(ui.HistoryEntry{Text: "fix the login bug"})
	h.Append(ui.HistoryEntry{Text: "[Pasted text #1 +3 lines] explain", Pastes: map[string]string{"[Pasted text #1 +3 lines]": "a\nb\nc"}})
	h.Append(ui.HistoryEntry{Text: strings.Repeat("x", historyMaxEntryBytes+1)})

	got := newPromptHistory(filepath.Join(dir, "projects", "repo")).Load()
	if len(got) != 2 || got[0].Text != "fix the login bug" || got[1].Pastes["[Pasted text #1 +3 lines]"] != "a\nb\nc" {
		t.Fatalf("reloaded history = %+v, want the two prompts with their paste and without the oversized one", got)
	}
	info, err := os.Stat(h.path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("history file: %v %v, want mode 0600", info, err)
	}
}

func TestPromptHistoryTrimsAndSkipsDamagedLines(t *testing.T) {
	t.Parallel()

	h := newPromptHistory(t.TempDir())
	var lines []string
	for i := range 2 * historyKeep {
		lines = append(lines, fmt.Sprintf(`{"text":"prompt %d"}`, i))
	}
	lines = append(lines, `{"text":`, "not json")
	if err := os.WriteFile(h.path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := h.Load()
	if len(got) != historyKeep || got[len(got)-1].Text != fmt.Sprintf("prompt %d", 2*historyKeep-1) {
		t.Fatalf("Load = %d entries ending %q, want the newest %d", len(got), got[len(got)-1].Text, historyKeep)
	}
	raw, _ := os.ReadFile(h.path)
	if n := strings.Count(string(raw), "\n"); n != historyKeep {
		t.Fatalf("file holds %d lines after trimming, want %d", n, historyKeep)
	}
}

func TestPromptHistoryStaysBoundedWithLargeEntries(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	big := strings.Repeat("y", 20<<10)
	for session := range 20 {
		h := newPromptHistory(dir)
		h.Load()
		for i := range 25 {
			h.Append(ui.HistoryEntry{Text: fmt.Sprintf("s%d p%d %s", session, i, big)})
		}
	}
	h := newPromptHistory(dir)
	got := h.Load()
	info, err := os.Stat(h.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > historyMaxFileBytes || info.Mode().Perm() != 0o600 {
		t.Fatalf("history file is %d bytes (mode %v), want at most %d and 0600", info.Size(), info.Mode().Perm(), historyMaxFileBytes)
	}
	if len(got) == 0 || !strings.HasPrefix(got[len(got)-1].Text, "s19 p24 ") {
		t.Fatalf("Load kept %d entries, want the newest prompt last", len(got))
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("temp files left behind: %v", leftovers)
	}
}
