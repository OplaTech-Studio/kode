package codeindex

import (
	"os"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestAChangeDuringAScanIsNotForgotten(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	f := NewFileList(FileListOptions{Workspace: config.WorkspacePaths{WorktreeRoot: dir}, WorkspaceRoot: root})
	t.Cleanup(func() { _ = f.Close() })
	for _, during := range []bool{true, false} {
		f.mu.Lock() // the scan cannot end before it is let go
		done := f.startScanLocked()
		if during {
			f.invalidateLocked()
		}
		f.mu.Unlock()
		<-done
		f.mu.Lock()
		if !f.hasSnapshot || f.invalidated != during {
			t.Errorf("changed during the scan %t: has a list %t, stale %t", during, f.hasSnapshot, f.invalidated)
		}
		f.mu.Unlock()
	}
}

// A caller waiting for a cold scan lets go as soon as the list is stopped,
// instead of being held for the rest of the budget.
func TestAStoppedListLetsItsWaiterGo(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	f := NewFileList(FileListOptions{
		Workspace:     config.WorkspacePaths{WorktreeRoot: dir},
		WorkspaceRoot: root,
		WaitBudget:    30 * time.Second,
	})
	// A scan that has not reported yet, with the stop signal going off under it.
	f.mu.Lock()
	f.scanning, f.scanDone = true, make(chan struct{})
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		f.closed, f.scanning, f.scanDone = true, false, nil
		f.mu.Unlock()
	})
	go func() {
		f.mu.Lock()
		close(f.stop)
		f.mu.Unlock()
	}()

	start := time.Now()
	if got := f.Entries(); len(got) != 0 {
		t.Errorf("Entries() = %q, want nothing before a scan reports", got)
	}
	// Far below the 30 s budget, and far above the time closing a channel can take.
	if waited := time.Since(start); waited > 10*time.Second {
		t.Errorf("Entries() held its caller for %v after the list was stopped", waited)
	}
}
