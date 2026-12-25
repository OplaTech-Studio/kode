package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// LockFile takes the lock that guards path against other kode processes and
// other goroutines, creating its directory (0700) when missing. Hold it from
// reading path until the edited content is written, or one of two edits made at
// the same time is lost.
func LockFile(path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create directory of %s: %w", path, err)
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock of %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { Unlock(f) }, nil
}

// Unlock gives the flock on f back and closes f. Closing alone is not enough: a
// process that kode starts at that moment has a copy of f until it runs its
// program, and holds the lock as long.
func Unlock(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// ErrLocked is returned for what is locked already.
var ErrLocked = errors.New("another kode session is using it")

// IsLocked reports whether somebody has the lock of TryLockDir or TryLockFile on
// path. Any number of processes can ask at the same time, and none of them looks
// like a holder to another; only taking the lock can fail for that moment.
func IsLocked(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer Unlock(f)
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// TryLockDir locks a directory itself, without waiting and without a file in
// it. The end of the process drops the lock too.
func TryLockDir(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f); err != nil {
		return nil, err
	}
	return func() { Unlock(f) }, nil
}

// tryLock locks f, or closes it.
func tryLock(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return nil
	}
	_ = f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrLocked
	}
	return fmt.Errorf("lock %s: %w", f.Name(), err)
}

// TryLockFile is TryLockDir with a file of its own, which it makes, together with
// its directory, and unlock removes. One that a crash leaves is empty and locked
// by nobody.
func TryLockFile(path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	for range 10 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		if err := tryLock(f); err != nil {
			return nil, err
		}
		// The one before may have removed the file in between: then nobody else
		// would see this lock.
		mine, err := f.Stat()
		if now, statErr := os.Lstat(path); err == nil && statErr == nil && os.SameFile(mine, now) {
			return func() {
				_ = os.Remove(path)
				Unlock(f)
			}, nil
		}
		Unlock(f)
	}
	return nil, ErrLocked
}
