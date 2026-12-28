package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// The most that a folder may hold for kode to make it a repository: the first commit
// copies all of it.
const (
	maxNewRepoFiles = 5000
	maxNewRepoBytes = 200 << 20
)

// keptOutOfGit are the files that the first commit of a folder leaves out, and git from
// then on where kode has made the repository: keys, passwords and litter.
var keptOutOfGit = []string{".env", ".env.*", "*.pem", "*.key", "id_rsa*", "id_ed25519*", ".DS_Store"}

// errStaysPlain is why a folder stays without a repository.
var errStaysPlain = errors.New("this folder is no git repository")

// gitForTeam makes the folder of the session a git repository with a first commit when
// it is none. Everyone in a team works in a worktree of it, and people who write texts
// or tables have none. The user is asked, but in auto mode. note says what was done, and
// err why the members cannot change files here.
func (a *app) gitForTeam(ctx context.Context) (note string, err error) {
	plain := a.isPlainFolder()
	if !plain {
		if _, err := a.runGit(ctx, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
			return "", nil
		}
	}
	files, err := a.fitsNewRepo()
	if err != nil {
		return "", err
	}
	if !a.autoMode() {
		if a.confirmHere == nil {
			return "", errStaysPlain
		}
		ok, err := a.confirmHere(ctx, "A team needs git", "Make this folder a git repository?", []string{
			fmt.Sprintf("git init, and a first commit of its %d %s", files, plural(files, "file", "files")),
		}, "Each member works in a copy of its own, and the result comes back here. Nothing leaves this machine.")
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errStaysPlain
		}
	}
	if plain {
		if err := a.initRepo(ctx, ""); err != nil {
			return "", fmt.Errorf("%w, and git init failed: %w", errStaysPlain, err)
		}
	}
	if err := a.firstCommit(ctx, plain); err != nil {
		if plain {
			_ = a.WorkspaceRoot.RemoveAll(".git") // it was made just now, and holds nothing
		}
		return "", fmt.Errorf("%w, and its first commit failed: %w", errStaysPlain, err)
	}
	return "made this folder a git repository with a first commit, so that everyone in the team has a copy to work in", nil
}

// isPlainFolder reports whether git knows nothing of the folder of the session.
func (a *app) isPlainFolder() bool {
	_, err := os.Lstat(filepath.Join(a.Workspace.WorktreeRoot, ".git"))
	return err != nil
}

// firstCommit commits what is in the folder. fresh says that kode made the repository.
func (a *app) firstCommit(ctx context.Context, fresh bool) error {
	if fresh {
		if err := errors.Join(a.WorkspaceRoot.MkdirAll(".git/info", 0o755), a.WorkspaceRoot.WriteFile(".git/info/exclude", []byte("# kode made this repository and keeps these out of it\n"+strings.Join(keptOutOfGit, "\n")+"\n"), 0o644)); err != nil {
			return err
		}
	}
	add := []string{"add", "-A", "--", "."}
	for _, name := range keptOutOfGit {
		add = append(add, ":(exclude,glob)**/"+name)
	}
	if _, err := a.runGit(ctx, add...); err != nil {
		return err
	}
	var as []string
	if _, err := a.runGit(ctx, "config", "--get", "user.email"); err != nil { // whoever never used git has no name there
		as = []string{"GIT_AUTHOR_NAME=kode", "GIT_AUTHOR_EMAIL=kode@localhost", "GIT_COMMITTER_NAME=kode", "GIT_COMMITTER_EMAIL=kode@localhost"}
	}
	_, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "Start"}, nil, as...)
	return err
}

// fitsNewRepo counts the files of the folder, or says why kode does not make it a
// repository: the home directory and one with everything in it are no project.
func (a *app) fitsNewRepo() (files int, err error) {
	ws := a.Workspace
	if ws.WorktreeRoot == string(filepath.Separator) || ws.WorktreeRoot == ws.UserHomeDir {
		return 0, fmt.Errorf("%w, and the home directory should not become one: start kode in the folder of the work", errStaysPlain)
	}
	var size int64
	err = fs.WalkDir(a.WorkspaceRoot.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.Name() == ".git" && path == ".git":
			return fs.SkipDir
		case d.Name() == ".git":
			return fmt.Errorf("%w, and %s in it is one of its own", errStaysPlain, ui.TermSafe(filepath.Dir(path)))
		case !d.Type().IsRegular():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files, size = files+1, size+info.Size()
		if files > maxNewRepoFiles || size > maxNewRepoBytes {
			return fmt.Errorf("%w, and too much is in it for kode to make it one: more than %d files or %d MB", errStaysPlain, maxNewRepoFiles, maxNewRepoBytes>>20)
		}
		return nil
	})
	return files, err
}
