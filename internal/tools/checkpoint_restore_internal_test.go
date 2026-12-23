package tools

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The restore write opens its parent directories without following
// symlinks, so a parent swapped for a link after the safety checks cannot
// redirect the restored bytes.
func TestOpenRestoreParentRefusesSymlinkedParents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, d := range []string{"real/sub", "elsewhere"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("elsewhere", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere", filepath.Join(dir, "real", "sublink")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	parent, err := openRestoreParent(root, "real/sub", false)
	if err != nil {
		t.Fatalf("real parent: %v", err)
	}
	if err := atomicWriteViaRoot(parent, "f.txt", []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = parent.Close()
	if got, _ := os.ReadFile(filepath.Join(dir, "real", "sub", "f.txt")); string(got) != "ok" {
		t.Fatalf("write through the opened parent landed elsewhere: %q", got)
	}

	for _, rel := range []string{"link", "real/sublink", "link/new"} {
		for _, create := range []bool{false, true} {
			if p, err := openRestoreParent(root, rel, create); err == nil {
				_ = p.Close()
				t.Fatalf("openRestoreParent(%q, create=%v) followed a symlink", rel, create)
			}
		}
	}

	created, err := openRestoreParent(root, "real/new/deeper", true)
	if err != nil {
		t.Fatalf("create missing parents: %v", err)
	}
	_ = created.Close()
	if info, err := os.Lstat(filepath.Join(dir, "real", "new", "deeper")); err != nil || !info.IsDir() {
		t.Fatalf("missing parents not created: %v", err)
	}
}

// Agents that move files both ways at once wait for each other, not forever.
func TestLocksOfTwoFilesAreTakenInOneOrder(t *testing.T) {
	t.Parallel()

	var st sharedFSState
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, keys := range [][]string{{"a", "b"}, {"b", "a"}, {"a", "a"}} {
		wg.Go(func() {
			for range 5000 {
				unlock, err := st.lockForChange(ctx, keys...)
				if err != nil {
					t.Error(err)
					return
				}
				unlock()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the locks of a and b were never free again")
	}
}
