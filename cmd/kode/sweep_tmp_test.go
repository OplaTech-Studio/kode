package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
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
		for _, p := range []string{filepath.Join(path, "b001"), path} {
			if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
	}
	day := 24 * time.Hour
	put(filepath.Join(dir, "go-build"), 90*day) // the cache, which trims itself
	put(filepath.Join(dir, "go-build123"), 2*day)
	put(filepath.Join(dir, "go-build456"), time.Hour) // of a test that runs
	put(filepath.Join(dir, "notes"), 2*day)
	put(filepath.Join(dir, "old"), 8*day)
	// The go command closes the directories of modules for writing.
	modules := filepath.Join(dir, "go")
	put(modules, 8*day)
	if err := os.WriteFile(filepath.Join(modules, "b001", "go.mod"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(modules, "b001"), 0o500); err != nil {
		t.Fatal(err)
	}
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

// The cache of the go command keeps what was used last, and one in which nobody
// works any more is emptied.
func TestTheGoCacheHasALimit(t *testing.T) {
	t.Parallel()
	now := time.Now()
	home := t.TempDir()
	put := func(project string, ages map[string]time.Duration) (dir string) {
		dir = filepath.Join(home, "t", project, "s", "go-build")
		if before, ok := strings.CutPrefix(project, "before-"); ok { // where it was in earlier versions
			dir = filepath.Join(home, "projects", before, "tmp", "sandbox", "go-build")
		}
		for name, age := range ages {
			path := filepath.Join(dir, name[:2], name)
			if name == "trim.txt" {
				path = filepath.Join(dir, name)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, make([]byte, 100), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	left := func(dir string) (out []string) {
		files, _ := filepath.Glob(filepath.Join(dir, "*", "*"))
		for _, f := range files {
			out = append(out, filepath.Base(f))
		}
		return out
	}
	day := 24 * time.Hour
	busy := put("busy", map[string]time.Duration{"aa-old": 4 * day, "bb-older": 5 * day, "cc-used": 3 * time.Hour, "dd-now": time.Minute, "ee-now": time.Second})
	trimGoCache(busy, 500, now)
	if got := left(busy); len(got) != 5 {
		t.Errorf("under the limit %q is left", got)
	}
	trimGoCache(busy, 400, now)
	if got := left(busy); !slices.Equal(got, []string{"cc-used", "dd-now", "ee-now"}) {
		t.Errorf("over the limit %q is left", got)
	}
	trimGoCache(busy, 100, now)
	if got := left(busy); !slices.Equal(got, []string{"dd-now", "ee-now"}) {
		t.Errorf("a build may use what is new, and %q is left", got)
	}

	abandoned := put("abandoned", map[string]time.Duration{"aa-x": 20 * day, "trim.txt": 20 * day})
	resting := put("resting", map[string]time.Duration{"aa-x": 9 * day, "trim.txt": 9 * day})
	moved := put("before-busy", map[string]time.Duration{"aa-x": day, "bb-now": time.Minute})
	old := put("before-abandoned", map[string]time.Duration{"aa-x": 20 * day, "trim.txt": 20 * day})
	a := &app{Workspace: config.WorkspacePaths{
		HomeDir: home, ProjectStateDir: filepath.Join(home, "projects", "busy"), TmpDir: filepath.Join(home, "projects", "busy", "tmp", "logs"),
		SandboxTmpDir: filepath.Join(home, "t", "busy", "s"),
	}}
	profiles := filepath.Join(home, "projects", "busy", "tmp", "browser")
	for name, age := range map[string]time.Duration{"profile-killed": 8 * day, "profile-open": day} {
		if err := errors.Join(os.MkdirAll(filepath.Join(profiles, name), 0o700), os.Chtimes(filepath.Join(profiles, name), now.Add(-age), now.Add(-age))); err != nil {
			t.Fatal(err)
		}
	}
	a.sweep(now)
	if got := names(t, profiles); !slices.Equal(got, []string{"profile-open"}) {
		t.Errorf("of the browsers %q is left", got)
	}
	if got, rests := left(abandoned), left(resting); len(got) != 0 || len(rests) != 1 {
		t.Errorf("abandoned: %q, resting: %q", got, rests)
	}
	if got, gone := left(moved), left(old); !slices.Equal(got, []string{"bb-now"}) || len(gone) != 0 {
		t.Errorf("of the place in earlier versions %q and %q are left", got, gone)
	}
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

// A command that works for days writes into directories that it made on the first day.
func TestTheSweepLeavesWhatIsWrittenInto(t *testing.T) {
	t.Parallel()
	now, dir := time.Now(), t.TempDir()
	for _, name := range []string{"live", "dead", "go-build123"} {
		out := filepath.Join(dir, name, "out")
		if err := os.MkdirAll(out, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, "run.log"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if name == "dead" {
			if err := os.Chtimes(filepath.Join(out, "run.log"), now.Add(-9*24*time.Hour), now.Add(-9*24*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		for _, d := range []string{out, filepath.Dir(out)} {
			if err := os.Chtimes(d, now.Add(-9*24*time.Hour), now.Add(-9*24*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
	}
	sweepTmp(dir, tmpAge, now)
	for name, want := range map[string]bool{"live": true, "dead": false, "go-build123": true} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("%s is there: %v, want %v", name, err == nil, want)
		}
	}
}

// npm, Maven and Gradle keep a cache in every project, and only a kode that works there
// clears it. In one in which nobody works any more another kode has to.
func TestTheCachesOfAnAbandonedProjectGo(t *testing.T) {
	t.Parallel()
	home, now := t.TempDir(), time.Now()
	for project, age := range map[string]time.Duration{"abandoned": 20 * 24 * time.Hour, "resting": 9 * 24 * time.Hour} {
		dir := filepath.Join(home, "t", project, "s", "npm")
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.Chtimes(dir, now.Add(-age), now.Add(-age))); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{Workspace: config.WorkspacePaths{
		HomeDir: home, ProjectStateDir: filepath.Join(home, "projects", "busy"), TmpDir: filepath.Join(home, "projects", "busy", "tmp", "logs"),
		SandboxTmpDir: filepath.Join(home, "t", "busy", "s"),
	}}
	a.sweep(now)
	if gone, rests := names(t, filepath.Join(home, "t", "abandoned", "s")), names(t, filepath.Join(home, "t", "resting", "s")); len(gone) != 0 || !slices.Equal(rests, []string{"npm"}) {
		t.Errorf("abandoned: %q, resting: %q", gone, rests)
	}
}
