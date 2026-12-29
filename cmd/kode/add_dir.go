package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// addedDirs returns what config.WorkspacePaths.AddedDirs says for the
// directories of --add-dir and permissions.add_dirs. One that cannot be added
// is an error on the command line, and a notice from the config, which every
// project shares.
func addedDirs(ws config.WorkspacePaths, flags, configured []string) (dirs, notices []string, err error) {
	for _, raw := range flags {
		dir, err := checkAddedDir(ws, raw)
		if err != nil {
			return nil, nil, fmt.Errorf("--add-dir %s: %w", raw, err)
		}
		dirs = append(dirs, dir)
	}
	for _, raw := range configured {
		dir, err := checkAddedDir(ws, raw)
		if err == nil && !filepath.IsAbs(raw) && !strings.HasPrefix(raw, "~") {
			err = errors.New("want an absolute path or one starting with ~/")
		}
		if err != nil {
			notices = append(notices, fmt.Sprintf("permissions.add_dirs: left out %s: %v", raw, err))
			continue
		}
		dirs = append(dirs, dir)
	}
	// A directory that another one or the worktree holds is there already.
	slices.SortFunc(dirs, func(a, b string) int { return cmp.Or(len(a)-len(b), strings.Compare(a, b)) })
	var kept []string
	for _, dir := range dirs {
		if !slices.ContainsFunc(append(kept, ws.WorktreeRoot), func(outer string) bool { return holds(outer, dir) }) {
			kept = append(kept, dir)
		}
	}
	return kept, notices, nil
}

func checkAddedDir(ws config.WorkspacePaths, raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return "", errors.New("must not be empty")
	}
	if rest, ok := strings.CutPrefix(dir, "~"); ok && (rest == "" || rest[0] == '/') {
		dir = ws.UserHomeDir + rest
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(ws.CWD, dir)
	}
	dir, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errors.New("there is no such directory")
	}
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "", errors.Join(err, errors.New("not a directory"))
	}
	if holds(dir, ws.WorktreeRoot) && !holds(ws.WorktreeRoot, dir) {
		return "", errors.New("it holds the workspace; start kode there instead")
	}
	// A background session works in a worktree elsewhere, to leave the checkout alone.
	if main := ws.ProjectRoot; main != "" && holds(dir, main) && !holds(main, dir) {
		return "", errors.New("it holds the checkout that this worktree belongs to")
	}
	for _, private := range sandbox.DefaultPolicy(ws, false).DenyReadPaths {
		if holds(dir, private) || holds(private, dir) {
			return "", fmt.Errorf("it overlaps %s, which commands may not read", private)
		}
	}
	for part := range strings.SplitSeq(dir, string(filepath.Separator)) {
		if strings.EqualFold(part, ".git") {
			return "", errors.New("it is git's own data")
		}
	}
	return dir, nil
}

// holds reports whether p is dir or lies below it, by file identity. It is true
// when that cannot be told.
func holds(dir, p string) bool {
	guard, err := pathguard.New(dir, "")
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	loc, err := guard.Locate(p)
	return err != nil || loc.InWorktree
}
