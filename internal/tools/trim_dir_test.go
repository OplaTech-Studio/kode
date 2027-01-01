package tools_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// The oldest logs go when there are too many, the parts of conversations after all others.
// What is young stays, as a model may just have been told of it, until the disk is in danger.
func TestTheLogsOfAProjectHaveALimit(t *testing.T) {
	t.Parallel()
	now := time.Now()
	type logs map[string]time.Duration // how old each is; all have 100 MiB
	young := logs{"conversation-a": 30 * 24 * time.Hour}
	for _, name := range strings.Split("abcdefghijklmnopqrstu", "") { // 2100 MiB
		young["bash-"+name] = time.Minute
	}
	few := logs{"bash-a": time.Minute, "bash-b": time.Minute, "bash-c": time.Minute, "bash-d": time.Minute, "bash-e": time.Minute, "conversation-a": time.Hour}
	for name, tc := range map[string]struct {
		logs logs
		gone []string
	}{
		"there is room":       {logs{"bash-a": time.Hour, "bash-b": 2 * time.Hour}, nil},
		"the oldest go":       {logs{"bash-a": 5 * time.Hour, "bash-b": 4 * time.Hour, "bash-c": 3 * time.Hour, "bash-d": time.Hour, "conversation-a": 9 * time.Hour, "web_fetch-a": time.Minute}, []string{"bash-a", "bash-b", "bash-c"}},
		"all are young":       {few, nil},
		"only the rest is":    {logs{"conversation-a": 9 * time.Hour, "conversation-b": 8 * time.Hour, "conversation-c": 7 * time.Hour, "conversation-d": 6 * time.Hour, "conversation-e": 5 * time.Hour, "conversation-f": 4 * time.Hour}, []string{"conversation-a", "conversation-b", "conversation-c"}},
		"the disk fills fast": {young, nil},
	} {
		dir := t.TempDir()
		for file, age := range tc.logs {
			path := filepath.Join(dir, file)
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, 100<<20); err != nil { // without the disk for it
				t.Fatal(err)
			}
			if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
		tools.TrimLogs(dir, now)
		var gone []string
		for file := range tc.logs {
			if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
				gone = append(gone, file)
			}
		}
		slices.Sort(gone)
		if name == "the disk fills fast" {
			if len(gone) != 2 || slices.Contains(gone, "conversation-a") {
				t.Errorf("%s: %q went", name, gone)
			}
		} else if !slices.Equal(gone, tc.gone) {
			t.Errorf("%s: %q went, want %q", name, gone, tc.gone)
		}
	}
	tools.TrimLogs(filepath.Join(t.TempDir(), "nothing"), now)
}

// A log that is written makes room for itself, and who reads one that went is told why.
func TestALogThatWentIsNoRiddle(t *testing.T) {
	t.Parallel()
	env := newSearchEnv(t, nil, nil)
	old := filepath.Join(env.ws.TmpDir, "bash-old.log")
	if err := os.MkdirAll(env.ws.TmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-time.Hour)
	if err := os.Truncate(old, 512<<20); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, then, then); err != nil {
		t.Fatal(err)
	}
	store := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: t.TempDir(), LogDir: env.ws.TmpDir})
	// As much as makes kode look for certain; less does so now and then.
	saved := store.SaveConversation("one", strings.Repeat("x", 64<<20))
	if text, err := store.Conversation(saved); err != nil || len(text) != 64<<20 {
		t.Errorf("the new one has %d bytes, %v", len(text), err)
	}
	out := env.run(t.Context(), t, "read_file", map[string]any{"path": old})
	if !out.IsError || !strings.Contains(out.Content, "the log was removed: kode keeps the logs of a project for 30 days") || !strings.Contains(out.Content, "Run the command again") {
		t.Errorf("read_file says %q", out.Content)
	}
	if _, err := store.Conversation(filepath.Join(env.ws.TmpDir, "conversation-one-1.log")); err == nil || !strings.Contains(err.Error(), "the log was removed") {
		t.Errorf("the conversation says %v", err)
	}
}
