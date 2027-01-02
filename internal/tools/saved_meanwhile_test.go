package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// The user types in an editor that saves by itself while kode edits the same file. What is
// saved while kode is writing must not vanish under its version.
func TestWhatAnEditorSavesDuringAnEditStays(t *testing.T) {
	t.Parallel()
	big := "one\n" + strings.Repeat("filler\n", 1<<20)
	t.Run("while the file is recorded", func(t *testing.T) {
		t.Parallel()
		save := func() {}
		env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{MaxFileBytes: 5, OnWarning: func(string) { save() }})
		path := filepath.Join(env.ws.WorktreeRoot, "f")
		writeWorktreeFile(t, env.ws.WorktreeRoot, "f", "one\ntwo\n")
		save = func() { writeWorktreeFile(t, env.ws.WorktreeRoot, "f", "one\ntwo\nof the user\n") }
		reg.BeginTurn("sess", 1)
		execToolOK(t, reg, "read_file", map[string]any{"path": "f"})
		out, err := reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{"path": "f", "old_text": "one", "new_text": "1"}))
		if err != nil || !out.IsError || !strings.Contains(out.Content, "changed since it was read") {
			t.Errorf("%+v, %v", out, err)
		}
		if got, _ := os.ReadFile(path); string(got) != "one\ntwo\nof the user\n" {
			t.Errorf("the file holds %q", got)
		}
	})
	t.Run("while it is written", func(t *testing.T) {
		t.Parallel()
		env, reg := newEdgeRegistry(t)
		root := env.ws.WorktreeRoot
		writeWorktreeFile(t, root, "f", big)
		execToolOK(t, reg, "read_file", map[string]any{"path": "f"})
		saved := make(chan error, 1)
		go func() {
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
				if tmp, _ := filepath.Glob(filepath.Join(root, "f.kode-tmp-*")); len(tmp) > 0 {
					saved <- os.WriteFile(filepath.Join(root, "f"), []byte("of the user\n"), 0o600)
					return
				}
			}
			saved <- os.ErrDeadlineExceeded
		}()
		_, err := reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{"path": "f", "old_text": "one", "new_text": "1"}))
		if err != nil {
			t.Fatal(err)
		}
		if err := <-saved; err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(filepath.Join(root, "f")); string(got) != "of the user\n" {
			t.Errorf("the file holds %d bytes, beginning with %.20q", len(got), got)
		}
	})
}
