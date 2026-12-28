package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// gitSafetyArgs go before every git command kode runs outside the sandbox. A
// repository's hooks and fsmonitor must not run, and git must not adopt a bare
// repository it discovers from the working directory: a directory shaped like
// one can set core.worktree and programs of its own. It stays out of submodules,
// where the programs in their own config count. Names of files come as they are,
// not in escapes, unless they hold control characters.
var gitSafetyArgs = []string{
	"-c", "safe.bareRepository=explicit",
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=false",
	"-c", "core.quotePath=false",
	"-c", "submodule.recurse=false",
}

// ignoreSubmoduleFiles is for commands that look for changes. They would run git
// in each submodule, where the programs in that one's own config count.
const ignoreSubmoduleFiles = "--ignore-submodules=dirty"

// The variables that --config-env takes the values from. Unlike -c it can set a
// key with an equals sign in it.
const (
	gitEmptyEnv = "KODE_GIT_EMPTY"
	gitFalseEnv = "KODE_GIT_FALSE"
)

// gitSafetyEnv keeps git from the network too: it fetches an object that it
// misses with a program that the repository can name. And a command that only
// looks writes nothing: a sandboxed one can put a link in the place of an index,
// and git status would bring up to date whatever file that leads to.
var gitSafetyEnv = []string{
	"GIT_OPTIONAL_LOCKS=0",
	"GIT_NO_LAZY_FETCH=1", // git 2.45 and later; the next one does for the others
	"GIT_ALLOW_PROTOCOL=none",
	gitEmptyEnv + "=",
	gitFalseEnv + "=false",
}

// gitProgramKeys are the settings with programs that the commands kode uses may
// run, apart from those that gitSafetyArgs turns off.
const gitProgramKeys = `^(filter\..*\.(clean|smudge|process|required)|merge\..*\.driver|gpg\.(.*\.)?program|gpg\.ssh\.defaultkeycommand)$`

// ownProgramsOff returns the arguments that turn off the programs which the
// config of a repository names. A clone has none, but an unpacked archive or a
// shared drive can. Those in the user's own settings, such as the filters of Git
// LFS, stay. where holds the options of git that say which repository it is.
func (a *app) ownProgramsOff(ctx context.Context, dir string, where []string) ([]string, error) {
	res, err := a.spawnGit(ctx, dir, append(slices.Clone(where), "config", "--show-scope", "--name-only", "-z", "--get-regexp", gitProgramKeys), nil)
	if err != nil {
		return nil, err
	}
	switch {
	case res.ExitCode == 1: // no such key
		return nil, nil
	case res.ExitCode == 129: // it does not know an option
		return nil, errors.New("kode needs git 2.31 or later to tell the settings of a repository from yours")
	case res.ExitCode != 0:
		return nil, fmt.Errorf("git config exited %d: %s", res.ExitCode, strings.TrimSpace(string(res.Stderr)))
	case res.Truncated:
		return nil, errors.New("the config of the repository names too many programs")
	}
	var off []string
	fields := strings.Split(string(res.Stdout), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		scope, key := fields[i], fields[i+1]
		if scope != "local" && scope != "worktree" {
			continue
		}
		// Without its programs a filter does nothing, unless it is required. An
		// empty merge driver would take one side for the result and an empty
		// signing program is none, so those become one that fails.
		value := gitFalseEnv
		if strings.HasPrefix(key, "filter.") && !strings.HasSuffix(key, ".required") {
			value = gitEmptyEnv
		}
		off = append(off, "--config-env="+key+"="+value)
	}
	return off, nil
}

func (a *app) spawnGit(ctx context.Context, dir string, args []string, stdin []byte, env ...string) (procgroup.Result, error) {
	return procgroup.Run(ctx, procgroup.Spec{
		Path:  "git",
		Args:  slices.Concat(gitSafetyArgs, args),
		Dir:   dir,
		Env:   slices.Concat(config.ChildEnv(a.Config), gitSafetyEnv, env),
		Stdin: stdin,
	})
}

// initRepo makes the worktree a repository. Without a template it gets no hooks.
func (a *app) initRepo(ctx context.Context, branch string) error {
	args := []string{"init", "-q", "--template="}
	if branch != "" {
		args = append(args, "--initial-branch="+branch)
	}
	_, err := a.runGit(ctx, args...)
	return err
}

// rawGit runs git with stdin and more environment, and returns its output as
// it is. args may begin with options of git itself, each one argument.
func (a *app) rawGit(ctx context.Context, dir string, args []string, stdin []byte, env ...string) (procgroup.Result, error) {
	sub := max(slices.IndexFunc(args, func(arg string) bool { return !strings.HasPrefix(arg, "-") }), 0)
	off, err := a.ownProgramsOff(ctx, dir, args[:sub])
	if err != nil {
		return procgroup.Result{}, err
	}
	res, err := a.spawnGit(ctx, dir, slices.Concat(off, args), stdin, env...)
	if err != nil {
		return procgroup.Result{}, err
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stdout))
		}
		return procgroup.Result{}, fmt.Errorf("git %s exited %d: %s", args[sub], res.ExitCode, msg)
	}
	return res, nil
}

// filledSubmodules counts the submodules of wt that have files. Kode does not
// let git look for changes in them, so any may hold work.
func (a *app) filledSubmodules(ctx context.Context, wt taskWorktree) (int, error) {
	if _, err := os.Lstat(filepath.Join(wt.dir, ".gitmodules")); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	list, err := a.runGitIn(ctx, wt, "config", "--file", ".gitmodules", "-z", "--list")
	if err != nil {
		return 0, err
	}
	filled := 0
	for entry := range strings.SplitSeq(list, "\x00") {
		key, path, _ := strings.Cut(entry, "\n")
		if !strings.HasPrefix(key, "submodule.") || !strings.HasSuffix(key, ".path") || !filepath.IsLocal(path) {
			continue
		}
		if files, err := os.ReadDir(filepath.Join(wt.dir, path)); err == nil && len(files) > 0 {
			filled++
		}
	}
	return filled, nil
}
