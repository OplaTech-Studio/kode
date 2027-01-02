package main

import (
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// The list leaves the open session out, and /resume 1 is its first row.
func TestResumeTakesTheNumbersOfItsList(t *testing.T) {
	t.Parallel()
	db := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), memory.Migrations())
	t.Cleanup(func() { _ = db.Close() })
	store := memory.NewSessionStore(db)
	const older, open = "01a29c98-0b56-7000-86be-d5c02f1f635e", "01a29c98-9b56-7000-8e90-6a22a25224e9"
	for _, id := range []string{older, open} {
		if _, err := store.Save(t.Context(), memory.SaveSessionInput{ID: id, CWD: "/w", WorktreeRoot: "/w", History: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}); err != nil {
			t.Fatal(err)
		}
	}
	r := &appSessionResumer{app: &app{Workspace: config.WorkspacePaths{CWD: "/w"}, Sessions: store}, active: &activeSession{id: open}}
	if got, err := r.Find(t.Context(), "1"); err != nil || got.ID != older {
		t.Errorf("/resume 1 is %q, %v", got.ID, err)
	}
	if got, err := r.Find(t.Context(), open); err != nil || got.ID != open {
		t.Errorf("by its id: %q, %v", got.ID, err)
	}
}

// Of several conversations about the same the user looks for the one that runs.
func TestResumeSaysWhichConversationRuns(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	r.waitState(r.start("WRITE the file"), fleet.NeedsInput)
	s := r.open()
	s.send("/resume\r")
	waitForPlain(t, s.out, "WRITE the file needs you ↑/↓ to navigate") // the line at the start and the footer say it too
	s.send("\x1b")
	s.send("\x04")
	s.ends()
}
