package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func openLockFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create directory of %s: %w", path, err)
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock of %s: %w", path, err)
	}
	return f, nil
}

func lockExclusive(f *os.File, what string) (func(), error) {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", what, err)
	}
	return func() { Unlock(f) }, nil
}

// LockFile takes the lock that guards path against other kode processes and
// other goroutines, creating its directory (0700) when missing. Hold it from
// reading path until the edited content is written, or one of two edits made at
// the same time is lost.
func LockFile(path string) (unlock func(), err error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	return lockExclusive(f, path)
}

// LockFileContext takes the exclusive flock that guards path, waiting until it
// is free or ctx ends.
func LockFileContext(ctx context.Context, path string) (unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := waitExclusive(ctx, f, nil); err != nil {
		_ = f.Close()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { Unlock(f) }, nil
}

// lockDirBlocking takes an exclusive flock on dir, waiting until it is free.
func lockDirBlocking(dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open directory %s: %w", dir, err)
	}
	return lockExclusive(f, "directory "+dir)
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
	l, err := LockDir(dir)
	if err != nil {
		return nil, err
	}
	return l.Unlock, nil
}

// TryReadDir is TryLockDir for who only reads in dir. Several can at the same time, and so they
// can while the owner of a DirLock lets them.
func TryReadDir(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f, syscall.LOCK_SH); err != nil {
		return nil, err
	}
	return func() { Unlock(f) }, nil
}

// DirLock is the lock of TryLockDir for an owner that keeps a directory for long and does not
// work in it all the time.
type DirLock struct{ f *os.File }

// LockDir is TryLockDir for such an owner.
func LockDir(dir string) (*DirLock, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f, syscall.LOCK_EX); err != nil {
		return nil, err
	}
	return &DirLock{f}, nil
}

// Unlock gives the directory back.
func (l *DirLock) Unlock() { Unlock(l.f) }

// LetRead lets others read in the directory with TryReadDir. It stays locked for everybody else.
func (l *DirLock) LetRead() error {
	return syscall.Flock(int(l.f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
}

// readerPause is how long Retake waits before it looks again whether somebody reads.
const readerPause = 20 * time.Millisecond

// Retake has the directory for the owner alone again, once those that read there are done.
func (l *DirLock) Retake(ctx context.Context) error {
	return waitExclusive(ctx, l.f, func() { _ = l.LetRead() })
}

func waitExclusive(ctx context.Context, f *os.File, onWait func()) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if onWait != nil {
			onWait() // the kernel may have taken a shared lock away with the attempt
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readerPause):
		}
	}
}

// tryLock locks f in one of the two ways, or closes it.
func tryLock(f *os.File, how int) error {
	err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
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
		if err := tryLock(f, syscall.LOCK_EX); err != nil {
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
