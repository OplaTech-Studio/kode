package pathguard_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

func TestNewEachSkipsEmptyDirsAndRejectsMissingOnes(t *testing.T) {
	t.Parallel()

	base := evalTemp(t)
	wt := filepath.Join(base, "wt")
	extra := filepath.Join(base, "extra")
	mkdir(t, wt)
	mkdir(t, extra)
	kode := filepath.Join(base, "kode")
	mkdir(t, kode)

	guards, err := pathguard.NewEach(kode, "", wt, extra)
	if err != nil {
		t.Fatalf("NewEach: %v", err)
	}
	if len(guards) != 2 {
		t.Fatalf("guards = %d, want 2", len(guards))
	}
	if err := guards[0].CheckWrite("file.go"); err != nil {
		t.Errorf("CheckWrite in first worktree = %v, want nil", err)
	}
	if err := guards[1].CheckWrite(filepath.Join(wt, "file.go")); !errors.Is(err, pathguard.ErrOutsideWorktree) {
		t.Errorf("CheckWrite across worktrees = %v, want ErrOutsideWorktree", err)
	}
	if got, err := guards[1].Locate("file.go"); err != nil || filepath.Dir(got.Abs) != extra {
		t.Errorf("second guard Locate = %+v (err %v), want it rooted at %s", got, err, extra)
	}

	if guards, err := pathguard.NewEach(kode, "", ""); err != nil || len(guards) != 0 {
		t.Errorf("NewEach with only empty dirs = %d guards, %v; want none", len(guards), err)
	}

	missing := filepath.Join(base, "missing")
	guards, err = pathguard.NewEach(kode, wt, missing)
	if err == nil {
		t.Fatalf("NewEach with missing dir = nil error, guards %d", len(guards))
	}
	if guards != nil {
		t.Errorf("NewEach returned %d guards alongside error %v, want none", len(guards), err)
	}
}

func TestCheckWriteAndReadReportInvalidPaths(t *testing.T) {
	t.Parallel()

	wt := evalTemp(t)
	g, err := pathguard.New(wt, filepath.Join(wt, ".kode"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"", "bad\x00name"} {
		if err := g.CheckWrite(p); err == nil {
			t.Errorf("CheckWrite(%q) = nil, want invalid path", p)
		}
		if err := g.CheckRead(p); err == nil {
			t.Errorf("CheckRead(%q) = nil, want invalid path", p)
		}
	}
}
