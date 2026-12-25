package codeindex

import (
	"os"
	"testing"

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
