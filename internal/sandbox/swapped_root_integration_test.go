//go:build integration

package sandbox_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// A directory a command may write in cannot be replaced by the command: the
// policy names it by path, so a link in its place would open whatever that
// leads to for the next command.
func TestSandboxedCommandCannotReplaceAWritableDirectory(t *testing.T) {
	t.Parallel()

	for _, root := range []string{"repo", "lib", "tmp", "cache", "objects"} {
		if root == "objects" && sandbox.Detect("").Backend != "seatbelt" {
			continue // only Seatbelt reads GitWritePaths
		}
		for name, swap := range map[string]string{
			"remove":           "rm -rf ROOT; ln -s VICTIM ROOT",
			"move away":        "mv ROOT OTHER/gone; ln -s VICTIM ROOT",
			"move a link over": "rm -rf ROOT/*; ln -s VICTIM OTHER/link; mv -fh OTHER/link ROOT || mv -fT OTHER/link ROOT",
			"remove for good":  "rm -rf ROOT/*; rmdir ROOT",
		} {
			t.Run(root+"/"+name, func(t *testing.T) {
				t.Parallel()
				testSwappedDirectory(t, root, swap)
			})
		}
	}
}

func testSwappedDirectory(t *testing.T, root, swap string) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := func(name string) string { return filepath.Join(base, name) }
	for _, name := range []string{"repo", "lib", "tmp", "cache", "objects", "victim"} {
		if err := os.Mkdir(dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Lstat(dir(root))
	if err != nil {
		t.Fatal(err)
	}
	policy := sandbox.Policy{
		WorktreeRoot: dir("repo"), AddedDirs: []string{dir("lib")}, ProjectTmpDir: dir("tmp"),
		ExtraWritePaths: []string{dir("cache")}, GitWritePaths: []string{dir("objects")},
	}
	other := map[bool]string{true: "cache", false: "repo"}[root == "repo"]
	words := strings.NewReplacer("ROOT", dir(root), "VICTIM", dir("victim"), "OTHER", dir(other))
	for _, cmd := range []string{swap, "echo x > ROOT/f"} { // whether they fail does not matter
		runInSandbox(t, policy, words.Replace(cmd))
	}

	if after, err := os.Lstat(dir(root)); err != nil || !os.SameFile(before, after) {
		t.Errorf("the command replaced the directory: %v, %v", after, err)
	}
	if entries, err := os.ReadDir(dir("victim")); err != nil || len(entries) > 0 {
		t.Errorf("the next command wrote %v outside, %v", entries, err)
	}
}

func runInSandbox(t *testing.T, policy sandbox.Policy, cmd string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec, err := sandbox.Wrap(t.Context(), self, procgroup.Spec{Path: "sh", Args: []string{"-c", cmd}, Dir: "/", Env: []string{"PATH=/usr/bin:/bin"}}, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := procgroup.Run(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
}
