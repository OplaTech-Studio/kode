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
	if err := collectAllowedReadPaths(dir, nil, &dirs, &files); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(files, []string{file, file}) || len(dirs) != 0 {
		t.Errorf("rules for the files %q and the directories %q", files, dirs)
	}
}
