package main

import (
	"os"
	"regexp"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// goLeftover is a work directory of the go command, which removes it itself
// unless it was killed. A team that stops many tests leaves gigabytes of them.
var goLeftover = regexp.MustCompile(`^go-build\d+$`)

const (
	goLeftoverAge = 24 * time.Hour
	tmpAge        = 7 * 24 * time.Hour
	logAge        = 30 * 24 * time.Hour // as long as sessions, which name the logs, are kept
)

// sweepTmp clears what is older than most in the project's TMPDIR, where commands
// leave it, or in its log directory. The cache of the go command is there too,
// which keeps itself small.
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
		if err != nil || e.Name() == "go-build" {
			continue
		}
		age := most
		if goLeftover.MatchString(e.Name()) {
			age = goLeftoverAge
		}
		if now.Sub(info.ModTime()) > age {
			_ = root.RemoveAll(e.Name())
		}
	}
}
