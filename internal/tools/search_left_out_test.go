package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// noRead takes the read permission from rel until the test ends.
func (e searchEnv) noRead(t *testing.T, rel string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads files of any mode")
	}
	p := filepath.Join(e.ws.WorktreeRoot, filepath.FromSlash(rel))
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
}

// A search that could not look everywhere says where it did not look, so that
// an empty result is not taken to mean the text does not exist.
func TestSearchToolsSayWhatTheyDidNotSearch(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("-- filler line\n", (4<<20)/15+10) + "needle\n"
	bigFile := func(t *testing.T, e searchEnv) { e.write(t, "big.sql", big) }
	lockedFile := func(t *testing.T, e searchEnv) {
		e.write(t, "locked.txt", "needle\n")
		e.noRead(t, "locked.txt")
	}
	lockedDir := func(t *testing.T, e searchEnv) {
		e.write(t, "locked/in.txt", "needle\n")
		e.noRead(t, "locked")
	}
	binaryFile := func(t *testing.T, e searchEnv) { e.write(t, "data.bin", "needle\x00\x01") }
	pipe := func(t *testing.T, e searchEnv) {
		if err := syscall.Mkfifo(filepath.Join(e.ws.WorktreeRoot, "pipe"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	grep := map[string]any{"pattern": "needle"}
	grepPath := func(p string) map[string]any { return map[string]any{"pattern": "needle", "path": p} }

	for _, tc := range []struct {
		name  string
		setup func(*testing.T, searchEnv)
		tool  string
		args  map[string]any
		want  []string
		not   string
	}{
		{"large file in the walk", bigFile, "grep", grep, []string{"not searched", "big.sql (over 4 MiB)"}, ""},
		{"large file named", bigFile, "grep", grepPath("big.sql"), []string{"big.sql (over 4 MiB)"}, ""},
		{"unreadable file", lockedFile, "grep", grep, []string{"locked.txt (unreadable)"}, ""},
		{"unreadable directory", lockedDir, "grep", grep, []string{"locked/ (unreadable)"}, ""},
		{"unreadable directory in glob", lockedDir, "glob", map[string]any{"pattern": "**/*"}, []string{"locked/ (unreadable)"}, ""},
		{"pipe named", pipe, "grep", grepPath("pipe"), []string{"pipe (not a regular file)"}, ""},
		{"binary file named", binaryFile, "grep", grepPath("data.bin"), []string{"data.bin (binary)"}, ""},
		{"binary file in the walk", binaryFile, "grep", grep, []string{"no matches found"}, "not searched"},
		{"many files", func(t *testing.T, e searchEnv) {
			for _, n := range []string{"a", "b", "c", "d", "e", "f", "g"} {
				e.write(t, n+".sql", big)
			}
		}, "grep", grep, []string{"e.sql (over 4 MiB) and 2 more)"}, "f.sql"},
		{"include that names no file", func(t *testing.T, e searchEnv) { e.write(t, "a.ts", "needle\n") },
			"grep", map[string]any{"pattern": "needle", "include": "*.ts,*.tsx"},
			[]string{"no files to search matching include *.ts,*.tsx"}, "no matches found"},
		{"nothing left out", func(t *testing.T, e searchEnv) { e.write(t, "empty.txt", "") },
			"grep", grep, []string{"no matches found"}, "not searched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newSearchEnv(t, nil, nil)
			tc.setup(t, e)
			out := e.run(context.Background(), t, tc.tool, tc.args)
			for _, want := range tc.want {
				if !strings.Contains(out.Content, want) {
					t.Errorf("%s %v: %q, want %q in it", tc.tool, tc.args, out.Content, want)
				}
			}
			if tc.not != "" && strings.Contains(out.Content, tc.not) {
				t.Errorf("%s %v: %q, want no %q in it", tc.tool, tc.args, out.Content, tc.not)
			}
		})
	}
}
