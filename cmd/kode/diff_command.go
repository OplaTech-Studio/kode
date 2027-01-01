package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// diff is /diff: the uncommitted changes of the checkout, or with "session"
// what the file tools changed in this session. The user can comment on them.
func (u *changesUI) diff(ctx context.Context, args string) (string, error) {
	var name, none string
	var changes gitChanges
	var err error
	switch args {
	case "":
		name, none = "uncommitted changes", "no uncommitted changes"
		changes, err = u.app.uncommittedChanges(ctx)
	case "session":
		name, none = "changes of this session", "kode's file tools changed nothing in this session (/diff also has what shell commands changed)"
		changes, err = u.app.sessionChanges(u.active.currentID())
	default:
		err = errors.New("usage: /diff [session]")
	}
	if err != nil {
		return "", err
	}
	if len(changes.files) == 0 {
		return none + changes.leftOut(), nil
	}
	return u.show(ctx, name, changes, "")
}

// checkGitRepository returns an error when the workspace is not a checkout of
// git.
func (a *app) checkGitRepository() error {
	if _, err := os.Lstat(filepath.Join(a.Workspace.WorktreeRoot, ".git")); err != nil {
		return errors.New("this is not a git repository")
	}
	return nil
}

func (a *app) uncommittedChanges(ctx context.Context) (gitChanges, error) {
	if err := a.checkGitRepository(); err != nil {
		return gitChanges{}, fmt.Errorf("%w; /diff session shows what kode changed", err)
	}
	gitDir, err := a.runGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return gitChanges{}, err
	}
	base, err := a.runGit(ctx, "rev-parse", "--quiet", "--verify", "HEAD^{commit}")
	if err != nil { // no commit yet: everything is new
		if base, err = a.runGit(ctx, "hash-object", "-t", "tree", "--stdin"); err != nil {
			return gitChanges{}, err
		}
	}
	wt := taskWorktree{dir: a.Workspace.WorktreeRoot, gitDir: gitDir}
	c, err := a.changesSince(ctx, wt, base)
	if err != nil {
		return c, err
	}
	c.submodules, err = a.filledSubmodules(ctx, wt)
	return c, err
}

func (a *app) sessionChanges(sessionID string) (gitChanges, error) {
	files, err := a.Tools.SessionFiles(sessionID)
	if err != nil {
		return gitChanges{}, err
	}
	d := diffLayout{limit: maxShownDiffBytes}
	for _, f := range files {
		var notes []string
		switch {
		case f.Created:
			notes = append(notes, "new file")
		case f.Deleted:
			notes = append(notes, "deleted")
		}
		if f.OthersToo {
			notes = append(notes, "not only by kode's file tools")
		}
		shown := changedFile{path: f.Path}
		var hunks string
		if f.Unknown != "" {
			notes = append(notes, f.Unknown)
		} else {
			hunks, shown.added, shown.deleted = ui.DiffText(f.Before, f.After)
		}
		d.add(shown, notes, hunks)
	}
	return d.changes(), nil
}
