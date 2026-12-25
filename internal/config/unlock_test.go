package config_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// A child that is just being started has a copy of every open file. It must not
// keep a lock that kode has given back.
func TestALockIsFreeAlthoughACopyOfTheFileIsOpen(t *testing.T) {
	t.Parallel()
	f, err := os.Create(filepath.Join(t.TempDir(), "x"))
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	child, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(child) }()
	if !config.IsLocked(path) {
		t.Fatal("the lock is not seen")
	}
	config.Unlock(f)
	if config.IsLocked(path) {
		t.Error("the copy keeps the lock")
	}
}
