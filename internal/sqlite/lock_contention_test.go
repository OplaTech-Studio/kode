package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLockFileGivesUpWhenAnotherProcessHoldsTheLock(t *testing.T) {
	t.Parallel()

	lockPath := filepath.Join(t.TempDir(), "state.db.lock")
	holder, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	unlock, err := lockFile(ctx, lockPath)
	if err == nil {
		unlock()
		t.Fatal("lockFile succeeded while another handle held the lock")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lockFile error = %v, want deadline exceeded", err)
	}
}

func TestDBReturnsContextErrorWhileAnotherOpenRuns(t *testing.T) {
	t.Parallel()

	lazy := NewLazy(filepath.Join(t.TempDir(), "state.db"), nil)
	lazy.sem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := lazy.DB(ctx)
	<-lazy.sem
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DB error = %v, want context canceled", err)
	}
	if err := lazy.Close(); err != nil {
		t.Fatal(err)
	}
}
