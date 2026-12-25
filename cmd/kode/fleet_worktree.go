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
	switch {
	case err != nil:
		return err
	case !ok, row.ID == a.ownFleetID():
		a.releaseTranscript() // of the one that was open before
		return nil
	case a.heldTranscript != nil && a.heldID == row.ID:
		return nil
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
	// A message that a dead process took and did not save waits for the next one.
	// Once this kode saves, nothing would tell it from one that arrived.
	saved, err := a.Sessions.Revision(ctx, transcriptID)
	if err == nil {
		err = store.Recover(ctx, row.ID, saved)
	}
	if err != nil {
		release() // the one that is open stays this kode's
		return err
	}
	a.releaseTranscript()
	a.heldTranscript, a.heldID = release, row.ID
	return nil
}

// openMark is the file that an interactive kode locks while it has a transcript
// open.
func (a *app) openMark(transcriptID string) string {
	return filepath.Join(a.Workspace.ProjectStateDir, "open", transcriptID)
}

// markOpen has the list of sessions see that this kode has the transcript open,
// "" for none, and warns when another one has. Whatever goes wrong with the mark
// is no reason not to work.
func (a *app) markOpen(transcriptID string) (warning string) {
	if a.marked == transcriptID {
		return ""
	}
	if a.unmark != nil {
		a.unmark()
	}
	a.marked, a.unmark = transcriptID, nil
	if transcriptID == "" {
		return ""
	}
	unmark, err := config.TryLockFile(a.openMark(transcriptID))
	if errors.Is(err, config.ErrLocked) {
		return "this conversation is open in another terminal, too: what you do here is saved as one of its own"
	}
	a.unmark = unmark
	return ""
}

// releaseTranscript gives back what holdTranscript took.
func (a *app) releaseTranscript() {
	if a.heldTranscript != nil {
		a.heldTranscript()
		a.heldTranscript, a.heldID = nil, ""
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
