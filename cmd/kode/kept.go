package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// What a conversation goes on with by itself is kept beside its project, a small file for each
// kind, so that a process that is killed and a computer that restarts do not end it for good.
const (
	keptGoal  = "goal"
	keptWake  = "wake"
	keptLoop  = "loop"
	keptTurn  = "turn"  // that broke off and goes on later, see goOn
	keptTeams = "teams" // that are at work beside a session in the background, see movingTeams
)

// maxKeptFile has room for the pictures that a loop sends with each run.
const maxKeptFile = 64 << 20

// keptFile is "" for a conversation that has no place on the disk.
func (a *app) keptFile(kind, sessionID string) string {
	if sessionID == "" || a.Workspace.ProjectStateDir == "" {
		return ""
	}
	return filepath.Join(a.Workspace.ProjectStateDir, kind+"-"+filepath.Base(sessionID)+".json")
}

// keep writes v down for the next process that opens the conversation.
func (a *app) keep(kind, sessionID string, v any) {
	path := a.keptFile(kind, sessionID)
	if path == "" {
		return
	}
	raw, err := json.Marshal(v)
	if err == nil {
		err = config.AtomicWriteFile(path, raw, 0o600)
	}
	if err != nil {
		a.warnOnce("the " + kind + " is not kept for when kode is started again: " + err.Error())
	}
}

// kept reads into v what keep has written, and reports whether there was something.
func (a *app) kept(kind, sessionID string, v any) bool {
	raw, err := config.ReadRegularFileMax(a.keptFile(kind, sessionID), maxKeptFile)
	return err == nil && json.Unmarshal(raw, v) == nil
}

func (a *app) forgetKept(kind, sessionID string) {
	path := a.keptFile(kind, sessionID)
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		a.warnOnce("the " + kind + " may begin again when kode is started again: " + err.Error())
	}
}
