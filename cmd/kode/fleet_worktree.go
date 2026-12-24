package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
)

func sessionWorktreeName(sessionID string) string { return "session-" + sessionID }

// sessionWorktree returns the worktree of a background session, which it makes
// from the current commit when there is none. Its name comes from the session, so
// that every process of the session finds the same place, and it is next to the
// other worktrees of kode, never inside a checkout.
func (a *app) sessionWorktree(ctx context.Context, sessionID string) (taskWorktree, error) {
	name := sessionWorktreeName(sessionID)
	base, err := a.worktreesDir()
	if err != nil {
		return taskWorktree{}, err
	}
	dir := filepath.Join(base, name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		wt, err := a.addWorktree(ctx, name, "HEAD")
		return wt, err
	}
	wt, err := a.openTaskWorktree(ctx, dir)
	wt.branch = "worktree-" + name
	return wt, err
}

// cwdFor is the directory in wt that stands for the one the user is in.
func (wt taskWorktree) cwdFor(ws config.WorkspacePaths) string {
	rel, err := filepath.Rel(ws.WorktreeRoot, ws.CWD)
	if err != nil {
		return wt.dir
	}
	dir := filepath.Join(wt.dir, rel)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return wt.dir // it holds nothing that is committed
	}
	return dir
}

// changesIn returns the branch that wt is on, and counts the files with changes
// that are not committed there and the commits that only it has.
func (a *app) changesIn(ctx context.Context, wt taskWorktree) (branch string, open, commits int, err error) {
	ctx, cancel := context.WithTimeout(ctx, cwdGitTimeout)
	defer cancel()
	if branch, err = a.runGitIn(ctx, wt, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
		return "", 0, 0, err
	}
	if open, _, err = a.openFilesIn(ctx, wt); err != nil {
		return "", 0, 0, err
	}
	commits, err = a.commitsOnlyIn(ctx, wt)
	return branch, open, commits, err
}

// holdTranscript keeps a background session from being resumed while its own
// process may write the transcript, and keeps such a process from starting while
// this one does. Every other transcript is free.
func (a *app) holdTranscript(ctx context.Context, transcriptID string) error {
	store := a.fleet
	if store == nil || store.Empty() {
		return nil
	}
	row, ok, err := store.OfTranscript(ctx, transcriptID)
	if err != nil || !ok || row.ID == a.ownFleetID() {
		return err
	}
	if row.Starting(time.Now()) {
		return errHeld{row}
	}
	release, err := store.Hold(ctx, row.ID)
	if errors.Is(err, config.ErrLocked) {
		return errHeld{row}
	}
	if err != nil {
		return err
	}
	a.releaseTranscript()
	a.heldTranscript = release
	// A message that a dead process took and did not save waits for the next one.
	// Once this kode saves, nothing would tell it from one that arrived.
	saved, err := a.Sessions.Revision(ctx, transcriptID)
	if err != nil {
		return err
	}
	return store.Recover(ctx, row.ID, saved)
}

// releaseTranscript gives back what holdTranscript took.
func (a *app) releaseTranscript() {
	if a.heldTranscript != nil {
		a.heldTranscript()
		a.heldTranscript = nil
	}
}

func (a *app) ownFleetID() string {
	if a.background == nil {
		return ""
	}
	return a.background.id
}

// errHeld is why a session cannot be resumed here.
type errHeld struct{ row fleet.Session }

func (e errHeld) Error() string {
	if openElsewhere(e.row) {
		return "this session is open in another terminal"
	}
	return "this session runs in the background; kode attach " + e.row.ID + " opens it"
}
