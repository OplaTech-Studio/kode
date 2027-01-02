package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// goLeftover is a work directory of the go command, which removes it itself
// unless it was killed. A team that stops many tests leaves gigabytes of them.
var goLeftover = regexp.MustCompile(`^go-build\d+$`)

const (
	goLeftoverAge = 24 * time.Hour
	tmpAge        = 7 * 24 * time.Hour
	logAge        = 30 * 24 * time.Hour // as long as sessions, which name the logs, are kept

	maxGoCache = 4 << 30             // what the cache of the go command may take in one project
	restingAge = 14 * 24 * time.Hour // how long the caches of a project stay in which nobody works
	sweepEvery = time.Hour

	goCacheName = "go-build"
)

// sweepOften keeps the files of commands small until ctx ends: a session may be
// open for days, and a team can fill gigabytes in one.
func (a *app) sweepOften(ctx context.Context) {
	defer crash.Recover()
	for {
		a.sweep(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(sweepEvery):
		}
	}
}

func (a *app) sweep(now time.Time) {
	defer crash.Recover()
	sweepTmp(a.Workspace.SandboxTmpDir, tmpAge, now)
	sweepTmp(a.Workspace.TmpDir, logAge, now)
	tools.TrimLogs(a.Workspace.TmpDir, now)
	// The profile of a browser goes with it, unless kode was killed.
	sweepTmp(filepath.Join(filepath.Dir(a.Workspace.TmpDir), "browser"), tmpAge, now)
	trimGoCache(filepath.Join(a.Workspace.SandboxTmpDir, goCacheName), maxGoCache, now)
	// Earlier versions had it here, and one may still run.
	before := filepath.Join(a.Workspace.ProjectStateDir, "tmp", "sandbox")
	sweepTmp(before, goLeftoverAge, now)
	trimGoCache(filepath.Join(before, goCacheName), 0, now)
	// Where nobody works any more nobody clears the caches: npm, Maven and Gradle leave a
	// gigabyte each.
	tmpDirs, _ := filepath.Glob(filepath.Join(a.Workspace.HomeDir, config.SandboxTmpRoot, "*", filepath.Base(a.Workspace.SandboxTmpDir)))
	old, _ := filepath.Glob(filepath.Join(filepath.Dir(a.Workspace.ProjectStateDir), "*", "tmp", "sandbox"))
	for _, dir := range slices.Concat(tmpDirs, old) {
		sweepTmp(dir, restingAge, now)
		goCache := filepath.Join(dir, goCacheName)
		if used, err := os.Stat(filepath.Join(goCache, "trim.txt")); err == nil && now.Sub(used.ModTime()) > restingAge {
			trimGoCache(goCache, 0, now)
		}
	}
}

// trimGoCache bounds a cache of the go command. That does it itself, but only after
// five days without use, and a busy project fills a disk in one. A build may be using
// what is young: go notes a use only when the last note is an hour old.
func trimGoCache(dir string, most int64, now time.Time) {
	tools.TrimDir(dir, tools.DirLimit{Most: most, Young: 3 * time.Hour}, now)
}

// sweepTmp clears what is older than most in the project's TMPDIR, where commands
// leave it, or in its log directory. The caches of tools are there too: one in use
// is young, and for that of the go command see trimGoCache.
func sweepTmp(dir string, most time.Duration, now time.Time) {
	defer crash.Recover()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return // no command has run here yet
	}
	defer func() { _ = root.Close() }()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.Name() == goCacheName {
			continue
		}
		age := most
		if goLeftover.MatchString(e.Name()) {
			age = goLeftoverAge
		}
		if end := now.Add(-age); info.ModTime().Before(end) && !youngInside(root, e.Name(), end) {
			removeTree(root, e.Name())
		}
	}
}

// youngInside reports whether something in the directory name was changed after end: a
// file that is written into makes none of the directories above it younger.
func youngInside(root *os.Root, name string, end time.Time) (young bool) {
	_ = fs.WalkDir(root.FS(), name, func(_ string, d fs.DirEntry, err error) error {
		if err == nil { // what cannot be read says nothing
			info, err := d.Info()
			young = err == nil && info.ModTime().After(end)
		}
		if young {
			return fs.SkipAll
		}
		return nil
	})
	return young
}

// removeTree removes name, also with directories that are closed for writing, as
// the go command leaves those of modules.
func removeTree(root *os.Root, name string) {
	if root.RemoveAll(name) == nil {
		return
	}
	_ = fs.WalkDir(root.FS(), name, func(dir string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			_ = root.Chmod(dir, 0o700)
		}
		return nil
	})
	_ = root.RemoveAll(name)
}
