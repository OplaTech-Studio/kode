package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// The most that a folder may hold for kode to make it a repository: the first commit
// copies all of it.
const (
	maxNewRepoFiles = 5000
	maxNewRepoBytes = 200 << 20
)

// keptOutOfGit are the files and directories that the first commit of a folder leaves
// out, and git from then on where kode has made the repository: keys, passwords and
// litter.
var keptOutOfGit = []string{
	".env", ".env.*", ".envrc",
	"*.pem", "*.key", "*.p8", "*.p12", "*.pfx", "*.jks", "*.keystore", "*.kdbx",
	"id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*",
	".ssh", ".aws", ".azure", ".gnupg", ".kube", "**/.docker/config.json",
	".netrc", ".git-credentials", ".npmrc", ".pypirc", ".pgpass", ".my.cnf", ".vault-token",
	"credentials.json", "service-account*.json", "service_account*.json",
	".DS_Store",
	"!.env.example", "!.env.sample", "!.env.template", "!.env.dist", // what is to be filled in
}

var (
	// errStaysPlain is why a folder stays without a repository.
	errStaysPlain = errors.New("this folder has no git history")
	// errNotWanted is the answer of the user, who is not asked again.
	errNotWanted = fmt.Errorf("%w, and the user wants none", errStaysPlain)
)

// gitForTeam makes the folder of the session a git repository with a first commit when
// it is none. Everyone in a team works in a worktree of it, and people who write texts
// or tables have none. The user is asked, but in auto mode. note says what was done, and
// err why the members cannot change files here.
func (a *app) gitForTeam(ctx context.Context) (note string, err error) {
	if a.hasHistory(ctx) {
		return "", nil
	}
	files, err := a.fitsNewRepo()
	if err != nil {
		return "", err
	}
	question, does, done := "Make the first commit of this folder?", "a first commit", "made the first commit of this repository"
	if a.isPlainFolder() {
		question, does, done = "Make this folder a git repository?", "git init, and a first commit", "made this folder a git repository with a first commit"
	}
	if !a.autoMode() {
		if a.confirmHere == nil {
			return "", errStaysPlain
		}
		ok, err := a.confirmHere(ctx, "A team needs git", question, []string{
			fmt.Sprintf("%s of its %d %s", does, files, textutil.Plural(files, "file", "files")),
		}, "Each member works in a copy of its own, and the result comes back here. Nothing leaves this machine.")
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errNotWanted
		}
	}
	made, err := a.startHistory(ctx)
	if err != nil || !made {
		return "", err
	}
	return done + ", so that everyone in the team has a copy to work in" + a.leftOut(ctx), nil
}

// startHistory makes the first commit, and the repository where there is none. made is
// false when another session has done it in the meantime.
func (a *app) startHistory(ctx context.Context) (made bool, err error) {
	unlock, err := a.lockNewRepo()
	if err != nil {
		return false, err
	}
	defer unlock()
	if a.hasHistory(ctx) {
		return false, nil
	}
	fresh := a.isPlainFolder()
	if fresh {
		if err := a.initRepo(ctx, ""); err != nil {
			return false, fmt.Errorf("%w, and git init failed: %w", errStaysPlain, err)
		}
	}
	if err := a.firstCommit(ctx); err != nil {
		if fresh {
			_ = a.WorkspaceRoot.RemoveAll(".git") // it was made just now, and holds nothing
		}
		return false, fmt.Errorf("%w, and its first commit failed: %w", errStaysPlain, err)
	}
	return true, nil
}

// hasHistory reports whether the folder is a repository with a commit.
func (a *app) hasHistory(ctx context.Context) bool {
	if a.isPlainFolder() {
		return false
	}
	_, err := a.runGit(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
	return err == nil
}

// isPlainFolder reports whether git knows nothing of the folder of the session. An
// empty .git is none: the sandbox puts one there on Linux.
func (a *app) isPlainFolder() bool {
	path := filepath.Join(a.Workspace.WorktreeRoot, ".git")
	if _, err := os.Lstat(path); err != nil {
		return true
	}
	held, err := os.ReadDir(path)
	return err == nil && len(held) == 0
}

// lockNewRepo keeps two sessions from making the same repository at a time.
func (a *app) lockNewRepo() (unlock func(), err error) {
	return config.LockFile(filepath.Join(a.Workspace.ProjectStateDir, "new-repository"))
}

// repoForCommand makes the repository that a command could not make in the sandbox.
func (a *app) repoForCommand(ctx context.Context, branch string) error {
	if err := a.mayBeRepo(); err != nil {
		return err
	}
	unlock, err := a.lockNewRepo()
	if err != nil {
		return err
	}
	defer unlock()
	return a.initRepo(ctx, branch)
}

// initRepo makes the worktree a repository. Without a template it gets no hooks.
func (a *app) initRepo(ctx context.Context, branch string) error {
	args := []string{"init", "-q", "--template="}
	if branch != "" {
		args = append(args, "--initial-branch="+branch)
	}
	if _, err := a.runGit(ctx, args...); err != nil {
		return err
	}
	return a.keepKeysOut()
}

const (
	gitExclude     = ".git/info/exclude"
	gitExcludeHead = "# kode keeps these out of git, as they may hold keys\n"
)

// keepKeysOut has git leave the files of keptOutOfGit alone, in this repository only.
func (a *app) keepKeysOut() error {
	held, err := a.WorkspaceRoot.ReadFile(gitExclude)
	if err == nil && strings.Contains(string(held), gitExcludeHead) {
		return nil
	}
	if len(held) > 0 && !strings.HasSuffix(string(held), "\n") {
		held = append(held, '\n')
	}
	held = append(held, gitExcludeHead+strings.Join(keptOutOfGit, "\n")+"\n"...)
	return errors.Join(a.WorkspaceRoot.MkdirAll(".git/info", 0o755), a.WorkspaceRoot.WriteFile(gitExclude, held, 0o644))
}

// excluded lists the files that keepKeysOut names, with -c those in the index and with
// -o the others.
func (a *app) excluded(ctx context.Context, which string) ([]byte, error) {
	res, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"ls-files", "-z", which, "-i", "--directory", "-X", gitExclude}, nil)
	return res.Stdout, err
}

// leftOut names the files that are not in the first commit, "" for none.
func (a *app) leftOut(ctx context.Context) string {
	list, _ := a.excluded(ctx, "-o")
	var names []string
	for name := range strings.SplitSeq(strings.TrimSuffix(string(list), "\x00"), "\x00") {
		if name != "" && filepath.Base(name) != ".DS_Store" {
			names = append(names, ui.TermSafe(name))
		}
	}
	if len(names) == 0 {
		return ""
	}
	if more := len(names) - maxNamedFiles; more > 0 {
		names = append(names[:maxNamedFiles], fmt.Sprintf("%d more", more))
	}
	return "; left out, as they may hold keys: " + strings.Join(names, ", ")
}

// firstCommit commits what is in the folder.
func (a *app) firstCommit(ctx context.Context) error {
	if err := a.keepKeysOut(); err != nil {
		return err
	}
	if _, err := a.runGit(ctx, "add", "-A"); err != nil {
		return err
	}
	// Whoever has run git add before has the keys in the index.
	added, err := a.excluded(ctx, "-c")
	if err == nil && len(added) > 0 {
		_, err = a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"--literal-pathspecs", "rm", "-q", "-f", "--cached", "--pathspec-from-file=-", "--pathspec-file-nul"}, added)
	}
	if err != nil {
		return err
	}
	var as []string
	for _, key := range []string{"user.name", "user.email"} { // whoever never used git has none
		if set, err := a.runGit(ctx, "config", "--get", key); err != nil || strings.TrimSpace(set) == "" {
			as = []string{"GIT_AUTHOR_NAME=kode", "GIT_AUTHOR_EMAIL=kode@localhost", "GIT_COMMITTER_NAME=kode", "GIT_COMMITTER_EMAIL=kode@localhost"}
		}
	}
	_, err = a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "Start"}, nil, as...)
	return err
}

// mayBeRepo says why the folder is no project: a repository in the home directory would
// have everything of the user in it.
func (a *app) mayBeRepo() error {
	if ws := a.Workspace; ws.WorktreeRoot == string(filepath.Separator) || ws.WorktreeRoot == ws.UserHomeDir {
		return fmt.Errorf("%w, and the home directory should not become one: start kode in the folder of the work", errStaysPlain)
	}
	return nil
}

// fitsNewRepo counts the files of the folder, or says why kode does not commit them.
func (a *app) fitsNewRepo() (files int, err error) {
	if err := a.mayBeRepo(); err != nil {
		return 0, err
	}
	var size int64
	err = fs.WalkDir(a.WorkspaceRoot.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case path == ".git" && d.IsDir():
			return fs.SkipDir
		case path == ".git":
			return nil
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
