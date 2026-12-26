package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestTheTmpDirOfAProjectIsSwept(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	now := time.Now()
	put := func(path string, age time.Duration) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(path, "b001"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	day := 24 * time.Hour
	put(filepath.Join(dir, "go-build"), 90*day) // the cache, which trims itself
	put(filepath.Join(dir, "go-build123"), 2*day)
	put(filepath.Join(dir, "go-build456"), time.Hour) // of a test that runs
	put(filepath.Join(dir, "notes"), 2*day)
	put(filepath.Join(dir, "old"), 8*day)
	put(outside, 90*day)
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	sweepTmp(dir, tmpAge, now.Add(8*day)) // the link is old then too
	if _, err := os.Stat(filepath.Join(outside, "b001")); err != nil {
		t.Errorf("what a link leads to was removed: %v", err)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"go-build"}) {
		t.Errorf("after eight more days there is %q", got)
	}

	put(filepath.Join(dir, "go-build123"), 2*day)
	put(filepath.Join(dir, "go-build456"), time.Hour)
	put(filepath.Join(dir, "notes"), 2*day)
	put(filepath.Join(dir, "old"), 8*day)
	sweepTmp(dir, tmpAge, now)
	if got := names(t, dir); !slices.Equal(got, []string{"go-build", "go-build456", "notes"}) {
		t.Errorf("there is %q left", got)
	}
	sweepTmp(filepath.Join(dir, "nothing"), tmpAge, now)
}

func names(t *testing.T, dir string) (out []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}
