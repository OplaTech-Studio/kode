package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestALinkToAPipeGetsNoRule(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = r.Close(), w.Close() }()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"stderr": fmt.Sprintf("/proc/self/fd/%d", w.Fd()), "nowhere": filepath.Join(dir, "gone"), "link": file,
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	var dirs, files []string
	collectAllowedReadPaths(dir, nil, &dirs, &files)
	if !slices.Equal(files, []string{file}) || len(dirs) != 0 {
		t.Errorf("rules for the files %q and the directories %q", files, dirs)
	}
}

// A grant holds for the place that a link leads to, so one into a closed directory, or to
// the root around it, would open that.
func TestALinkOpensNoClosedPlace(t *testing.T) {
	t.Parallel()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keys, open := filepath.Join(home, ".ssh"), filepath.Join(home, "open")
	for _, dir := range []string{keys, open} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(keys, "id"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"key": filepath.Join(keys, "id"), "keys": keys, "root": "/", "back": home, "fine": open} {
		if err := os.Symlink(target, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	var dirs, files []string
	collectAllowedReadPaths(home, []string{keys}, &dirs, &files)
	if !slices.Equal(dirs, []string{open}) || len(files) != 0 {
		t.Errorf("rules for the directories %q and the files %q", dirs, files)
	}
	if !underAny(keys, []string{"/"}) || !underAny(keys, []string{home}) || underAny(home, []string{keys}) {
		t.Error("what lies below the root, or below the home, is not told")
	}
}
