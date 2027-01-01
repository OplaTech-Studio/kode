package agent_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// A repository can hold a link to a file of the user, as deep as it likes. What a command reads
// through it is outside of the workspace, whether the command names it, a pattern does, or the
// command follows links by itself.
func TestALinkDeepInTheProjectLeadsOut(t *testing.T) {
	t.Parallel()
	off := false
	for name, perm := range map[string]config.PermissionsConfig{
		"in the sandbox":      {DefaultMode: "auto"},
		"without the sandbox": {DefaultMode: "auto", Sandbox: &off},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := withoutLinks(t, newFixture(t, perm, true))
			private := filepath.Join(filepath.Dir(f.worktree), "outside", "private.txt")
			mustWrite(t, private, "x\n")
			mustMkdir(t, filepath.Join(f.worktree, "docs", "a", "b", "c"))
			mustMkdir(t, filepath.Join(f.worktree, "src"))
			mustWrite(t, filepath.Join(f.worktree, "docs", "a", "b", "c", "x.md"), "x\n")
			mustWrite(t, filepath.Join(f.worktree, "src", "x.go"), "package x\n")
			mustSymlink(t, private, filepath.Join(f.worktree, "docs", "a", "b", "c", "notes.txt"))
			mustSymlink(t, filepath.Dir(private), filepath.Join(f.worktree, "docs", "a", "b", "far"))
			mustMkdir(t, filepath.Join(f.worktree, "near"))
			mustSymlink(t, filepath.Join(f.worktree, "docs", "a", "b"), filepath.Join(f.worktree, "near", "way"))
			mustSymlink(t, f.worktree, filepath.Join(f.worktree, "src", "loop"))
			runShellCases(t, f, ask(
				"cat **/notes.txt", "cat docs/**/notes.txt", "cat docs/a/**/notes.txt", "head -n 3 **/*.txt", "grep x **/*.txt", "cat **/far/private.txt", "cat **/way/c/notes.txt", "wc -l docs/**/*",
				"grep -R x .", "grep -Rn x", "grep -R x docs", "grep --dereference-recursive x docs", "grep -rS x docs", "grep -R x near", "grep -R x d*",
				"rg -L x", "rg --follow x docs", "find -L . -name '*.txt'", "find -L docs -type f -exec cat {} +", "find docs -follow -name x",
				"diff -r docs src", "ls -RL docs", "du -L docs", "tar chf - docs", "tar -chf out.tar docs", "cp -RL docs copy", "cp -RL -t copy docs", "wc -l **/*.txt", "cd docs && grep -R x .", "grep -R x src",
			))
			if runtime.GOOS == "darwin" {
				runShellCases(t, f, ask("cp -r docs copy", "cp -R docs copy"))
			}
			runShellCases(t, f, allow(
				"cat **/*.md", "cat docs/**/x.md", "cat src/**/*.go", "grep -rn x .", "grep -r x docs", "rg x", "rg x docs", "find . -name '*.txt'", "find docs -type f",
				"ls -R docs", "du -sh docs", "tar cf - docs", "diff docs/a/b/c/x.md src/x.go", "diff -r --no-dereference docs src", "cp -a docs copy", "cp -RP docs copy", "cp -RL src/x.go docs", "cp -r src/x.go docs", "cp -r src/x.go copy",
			))
		})
	}
}

// What leads to software of the computer or to a place inside is no reason to ask.
func TestLinksThatLeadNowhereElse(t *testing.T) {
	t.Parallel()
	f := withoutLinks(t, newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true))
	python := filepath.Join(filepath.Dir(f.worktree), "outside", "python3")
	mustWrite(t, python, "x\n")
	if err := os.Chmod(python, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"venv/bin", ".venv/bin", "pkg/a", "pkg/b"} {
		mustMkdir(t, filepath.Join(f.worktree, filepath.FromSlash(dir)))
	}
	mustSymlink(t, python, filepath.Join(f.worktree, "venv", "bin", "python"))
	mustSymlink(t, python, filepath.Join(f.worktree, ".venv", "bin", "python"))
	mustSymlink(t, "/usr/share", filepath.Join(f.worktree, "pkg", "share"))
	mustSymlink(t, filepath.Join("..", "a"), filepath.Join(f.worktree, "pkg", "b", "a"))
	mustSymlink(t, filepath.Join("..", "b"), filepath.Join(f.worktree, "pkg", "a", "b"))
	mustSymlink(t, filepath.Join(f.worktree, "gone"), filepath.Join(f.worktree, "pkg", "broken"))
	runShellCases(t, f, allow("grep -R x .", "rg -L x", "find -L . -name x", "wc -l **/*", "grep x pkg/**/*", "diff -r pkg/a pkg/b"))
}

// withoutLinks is f without those that stand at the top of its workspace.
func withoutLinks(t *testing.T, f fixture) fixture {
	t.Helper()
	for _, name := range []string{"g", "k", "-", "o"} {
		if err := os.Remove(filepath.Join(f.worktree, name)); err != nil {
			t.Fatal(err)
		}
	}
	return f
}
