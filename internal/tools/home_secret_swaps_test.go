package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// A notebook that is still being written is waited for, and what lies there then may be a link
// to a key.
func TestAFileThatBecomesALinkToASecretIsNotRead(t *testing.T) {
	var home string
	env, reg, asked := secretHome(t, "auto", "", func(o *tools.CoreOptions) {
		o.Sleep = func(time.Duration) {
			at := filepath.Join(home, "notes", "lab.ipynb")
			_ = os.Remove(at)
			if err := os.Symlink("../.ssh/config", at); err != nil {
				t.Error(err)
			}
		}
	})
	home = env.ws.WorktreeRoot
	writeWorktreeFile(t, home, "notes/lab.ipynb", `{"cells": [`)
	out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": "notes/lab.ipynb"}))
	if err != nil || !out.IsError || strings.Contains(out.Content, homeSecret) || !strings.Contains(out.Content, "took its place") || len(*asked) != 0 {
		t.Errorf("%q, %v, asked %+v", out.Content, err, *asked)
	}
}

// A command left running can change what lies at a path all the time, between the look at it
// and the read.
func TestWhatIsSwappedAllTheTimeShowsNoSecret(t *testing.T) {
	env, reg, asked := secretHome(t, "acceptEdits", "", nil)
	notes := filepath.Join(env.ws.WorktreeRoot, "notes")
	writeWorktreeFile(t, notes, "real/config", "plain\n")
	if err := os.Symlink("../.ssh", filepath.Join(notes, "keys")); err != nil {
		t.Fatal(err)
	}
	over, done := make(chan bool), make(chan bool)
	go func() {
		defer close(done)
		at := func(name string) string { return filepath.Join(notes, name) }
		for {
			select {
			case <-over:
				return
			default:
			}
			_ = os.Symlink("../.ssh/config", at("l"))
			_ = os.Rename(at("l"), at("x"))
			_ = os.Rename(at("keys"), at("d"))
			_ = os.Rename(at("d"), at("keys"))
			_ = os.WriteFile(at("p"), []byte("plain\n"), 0o600)
			_ = os.Rename(at("p"), at("x"))
			_ = os.WriteFile(at("real/config"), []byte("plain\n"), 0o600) // it may have been moved
			_ = os.Rename(at("real"), at("d"))
			_ = os.Rename(at("d"), at("real"))
		}
	}()
	defer func() { close(over); <-done }()
	for end := time.Now().Add(1500 * time.Millisecond); time.Now().Before(end) && !t.Failed(); {
		for tool, args := range map[string]map[string]any{
			"read_file": {"path": "notes/x"}, "grep": {"pattern": "SECRET", "path": "notes"}, "write_file": {"path": "notes/d/config", "content": "y"},
			"edit_file": {"path": "notes/d/config", "old_text": homeSecret[:5], "new_text": "y"}, "move_file": {"path": "notes/d/config", "new_path": "moved"},
		} {
			out, err := reg.Execute(t.Context(), tool, mustJSON(t, args))
			out.Content += reg.ExpandMentions(t.Context(), "see @notes/x").Prompt
			moved, _ := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "moved"))
			_ = os.Remove(filepath.Join(env.ws.WorktreeRoot, "moved"))
			if err != nil || strings.Contains(out.Content+string(moved), homeSecret) {
				t.Errorf("%s: %q, %v, moved %q, asked %d times", tool, out.Content, err, moved, len(*asked))
			}
		}
	}
}
