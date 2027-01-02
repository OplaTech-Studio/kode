package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// shown is path as the user should read it.
func (a *app) shown(path string) string {
	return ui.ShortenPath(path, a.Workspace.UserHomeDir, 0)
}

// databaseKept tells that the database of the project was damaged and where it is now.
func (a *app) databaseKept(kept string) {
	a.warnLines("The saved sessions and the memory of this project cannot be read: their file is damaged.\n" +
		"Nothing of it was deleted: it is now " + filepath.Base(kept) + " in\n" +
		"  " + a.shown(filepath.Dir(kept)) + "\n" +
		"and kode goes on with a new one. If you have a backup, leave kode and put it back there as " + filepath.Base(a.Workspace.StateDBPath) + ".")
}

// checkStorage says before the first message that this session cannot be saved, or that
// those before it are lost, instead of after it. It opens nothing while all is well.
func (a *app) checkStorage(ctx context.Context) {
	if trouble := a.unwritable(); trouble != "" {
		a.warnLines(trouble)
		return
	}
	if a.StateDB != nil && a.StateDB.LooksDamaged() {
		if _, err := a.StateDB.DB(ctx); err != nil {
			a.warnLines(a.notSaved(err))
		}
	}
}

// notSaved says why the session could not be saved, and what helps.
func (a *app) notSaved(err error) string {
	if trouble := a.unwritable(); trouble != "" {
		return trouble
	}
	if sqlite.IsDamaged(err) {
		return "session not saved: the file of the saved sessions is damaged.\nLeave kode, move it away, and start kode again to begin a new one:\n  " + a.shown(a.Workspace.StateDBPath)
	}
	if sqlite.IsFull(err) {
		return "session not saved: the disk is full. Make room, and the next message saves all of it."
	}
	return "session not saved: " + strings.ReplaceAll(err.Error(), a.Workspace.StateDBPath, a.shown(a.Workspace.StateDBPath))
}

// writeAccess is W_OK of access(2).
const writeAccess = 2

// unwritable says that kode may not write where the sessions of the project belong, and
// what the user can do, or is "" when it may.
func (a *app) unwritable() string {
	ws := a.Workspace
	for _, path := range []string{ws.StateDBPath, ws.ProjectStateDir, filepath.Dir(ws.ProjectStateDir), ws.HomeDir} {
		err := syscall.Access(path, writeAccess)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // it is made in the folder above
		case err != nil:
			return "kode cannot save this session: it may not write to " + a.shown(path) + " (" + err.Error() + ").\n" + a.writeRemedy(path, err)
		case path != ws.StateDBPath:
			return ""
		}
	}
	return ""
}

// writeRemedy is the way out of a refusal to write at path.
func (a *app) writeRemedy(path string, refusal error) string {
	const elsewhere = "start kode with KODE_HOME set to a folder that you can write to"
	home := a.shown(a.Workspace.HomeDir)
	info, err := os.Stat(path)
	if err != nil || !errors.Is(refusal, fs.ErrPermission) {
		return "To keep what you do here, " + elsewhere + "."
	}
	fix := "chmod -R u+w " + home
	if owner, ok := info.Sys().(*syscall.Stat_t); ok && int(owner.Uid) != os.Getuid() {
		fix = `sudo chown -R "$(id -un)" ` + home
	}
	return "To keep what you do here, run this in another terminal:\n  " + fix + "\nor " + elsewhere + "."
}
