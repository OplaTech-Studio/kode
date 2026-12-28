//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// git checks a whole patch first, but then writes file after file and stops at
// one it cannot write.
func TestIntegrationWorktreesApplyGoesBackWhenAFileCannotBeWritten(t *testing.T) {
	r := newChangesRig(t)
	tail := strings.Repeat("line\n", 20)
	for name, text := range map[string]string{
		"a.txt": "a\n", "gone.txt": "g\n", "zz/b.txt": "b\n", "only/one.txt": "1\n", "swap": "a file\n", "was.txt": tail + "old name\n", "z.txt": tail,
	} {
		put(t, r.repo, name, text, 0o644)
	}
	put(t, r.repo, "run.sh", "#!/bin/sh\n", 0o755)
	if err := os.Symlink("a.txt", filepath.Join(r.repo, "link")); err != nil {
		t.Fatal(err)
	}
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "files")
	name, dir := r.task()
	for name, text := range map[string]string{
		"a.txt": "changed\n", "zz/b.txt": "changed\n", "made/deep/new.txt": "n\n", "z.txt": tail + "from the task\n", "run.sh": "#!/bin/sh\necho\n",
	} {
		put(t, dir, name, text, 0o644)
	}
	r.git(dir, "mv", "was.txt", "now.txt")
	r.git(dir, "rm", "-q", "gone.txt", "only/one.txt", "swap", "link")
	put(t, dir, "swap/inner.txt", "a directory now\n", 0o644)
	if err := os.Symlink("z.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	put(t, r.repo, "z.txt", "the user's own edit\n"+tail, 0o600)
	before := filesOf(t, r.repo)
	locked := filepath.Join(r.repo, "zz") // git comes to it last
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	r.refused("apply "+name, "could not all be written, so the files are as they were")
	sameFiles(t, filesOf(t, r.repo), before)
	if status := r.git(r.repo, "status", "--porcelain"); status != " M z.txt\n" {
		t.Errorf("the checkout has changed:\n%s", status)
	}
	if info, err := os.Stat(filepath.Join(r.repo, "z.txt")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("z.txt is %v, %v", info, err)
	}
	for _, gone := range []string{"made", "now.txt"} {
		if _, err := os.Lstat(filepath.Join(r.repo, gone)); err == nil {
			t.Errorf("%s was left behind", gone)
		}
	}

	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	r.run("apply " + name)
	if got, want := filesOf(t, r.repo), filesOf(t, dir); got["swap/inner.txt"] != want["swap/inner.txt"] || got["link"] != want["link"] || len(got) != len(want) {
		t.Errorf("then applied:\n%v\nwant\n%v", got, want)
	}
}

func TestIntegrationWorktreesTakeAllCommitsOrNone(t *testing.T) {
	commit := func(r *changesRig, dir, name string) {
		put(t, dir, name, "from the task\n", 0o644)
		r.git(dir, "add", "-f", name)
		r.git(dir, "commit", "-m", name)
	}
	for name, tc := range map[string]struct {
		work func(r *changesRig, dir string)
		mine string // a file of the user that is not in git
		want string
	}{
		"a merge": {want: "a merge among the commits", work: func(r *changesRig, dir string) {
			commit(r, dir, "first.txt")
			r.git(dir, "checkout", "-q", "-b", "side", "HEAD~1")
			commit(r, dir, "side.txt")
			r.git(dir, "checkout", "-q", "-")
			r.git(dir, "merge", "--no-edit", "side")
		}},
		"a file in the way": {want: "would overwrite second.txt", mine: "second.txt", work: func(r *changesRig, dir string) {
			commit(r, dir, "first.txt")
			commit(r, dir, "second.txt")
		}},
		"an ignored file in the way": {want: "would overwrite local.env", mine: "local.env", work: func(r *changesRig, dir string) {
			commit(r, dir, "first.txt")
			commit(r, dir, "local.env")
			r.git(dir, "rm", "-q", "local.env")
			r.git(dir, "commit", "-m", "not there in the end")
		}},
		"an ignored file where a directory goes": {want: "would overwrite out", mine: "out", work: func(r *changesRig, dir string) {
			commit(r, dir, "out/first.txt")
		}},
		"an ignored directory where a file goes": {want: "would overwrite out", mine: "out/mine.txt", work: func(r *changesRig, dir string) {
			commit(r, dir, "out")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChangesRig(t)
			put(t, r.repo, ".gitignore", "local.env\nout\n", 0o644)
			r.git(r.repo, "add", "-A")
			r.git(r.repo, "commit", "-m", "ignore")
			wt, dir := r.task()
			tc.work(r, dir)
			// A commit of the user, so that git cannot just move the branch forward.
			put(t, r.repo, "user.txt", "u\n", 0o644)
			r.git(r.repo, "add", "-A")
			r.git(r.repo, "commit", "-m", "user")
			if tc.mine != "" {
				put(t, r.repo, tc.mine, "MINE\n", 0o644)
			}
			head, files, status := r.git(r.repo, "rev-parse", "HEAD"), filesOf(t, r.repo), r.git(r.repo, "status")

			r.refused("commits "+wt, tc.want)
			if now := r.git(r.repo, "rev-parse", "HEAD"); now != head {
				t.Errorf("HEAD moved from %s to %s", head, now)
			}
			if now := r.git(r.repo, "status"); now != status {
				t.Errorf("git status:\n%s\nwas\n%s", now, status)
			}
			sameFiles(t, filesOf(t, r.repo), files)
		})
	}
}

// Whatever stops git half way, the branch goes back.
func TestIntegrationWorktreesPickGoesBackWithoutAPickToAbort(t *testing.T) {
	r := newChangesRig(t)
	put(t, r.repo, "locked/b.txt", "b\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "files")
	wt, dir := r.task()
	put(t, dir, "first.txt", "1\n", 0o644)
	r.git(dir, "add", "-A")
	r.git(dir, "commit", "-m", "first")
	put(t, dir, "locked/new.txt", "n\n", 0o644)
	r.git(dir, "add", "-A")
	r.git(dir, "commit", "-m", "second")
	head, files := r.git(r.repo, "rev-parse", "HEAD"), filesOf(t, r.repo)
	locked := filepath.Join(r.repo, "locked")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	r.refused("commits "+wt, "which is as it was")
	if now := r.git(r.repo, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved from %s to %s", head, now)
	}
	if status := r.git(r.repo, "status"); strings.Contains(status, "progress") || !strings.Contains(status, "nothing to commit") {
		t.Errorf("git status:\n%s", status)
	}
	sameFiles(t, filesOf(t, r.repo), files)
}

func TestIntegrationWorktreeWithWorkInItIsKept(t *testing.T) {
	home := t.TempDir()
	put(t, home, ".gitconfig", "[status]\n\tshowUntrackedFiles = no\n[diff]\n\tignoreSubmodules = all\n", 0o644)
	for name, tc := range map[string]struct {
		work    func(r *changesRig, dir string)
		changed []string
		why     string // "" when it is removed
		gone    string // what is told then
		listed  string
		applied string
	}{
		"an ignored file of its file tools": {
			work:    func(_ *changesRig, dir string) { put(t, dir, "out/report.txt", "r\n", 0o644) },
			changed: []string{"/elsewhere/x.txt", "README.md", "out/report.txt"},
			why:     "it has files that git ignores: out/report.txt",
			listed:  "0 commits · 0 uncommitted files · 1 ignored by git",
		},
		"ignored files of a shell command": {
			work:    func(_ *changesRig, dir string) { put(t, dir, "out/cache.bin", "c\n", 0o644) },
			changed: []string{"README.md"},
			gone:    "gone with the worktree, as git ignores it: out/",
		},
		"an ignored file that is gone again": {
			work:    func(*changesRig, string) {},
			changed: []string{"out/report.txt"},
		},
		"a new file that the user's settings hide": {
			work:    func(_ *changesRig, dir string) { put(t, dir, "new.go", "package p\n", 0o644) },
			why:     "uncommitted changes",
			listed:  "0 commits · 1 uncommitted file",
			applied: "new.go",
		},
		"a commit that is not checked out": {
			work: func(r *changesRig, dir string) {
				put(t, dir, "README.md", "work\n", 0o644)
				r.git(dir, "commit", "-qam", "work")
				r.git(dir, "checkout", "-q", "--detach", "HEAD~1")
			},
			why:    "new commits",
			listed: "0 commits · 0 uncommitted files · 1 on its branch only",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChangesRig(t)
			t.Setenv("HOME", home)
			put(t, r.repo, ".gitignore", "out/\n", 0o644)
			r.git(r.repo, "add", "-A")
			r.git(r.repo, "commit", "-m", "ignore")
			_, dir, cleanup, err := r.app.newGitWorktreeFactory(nil)(t.Context(), "task-1", nil, "")
			if err != nil {
				t.Fatal(err)
			}
			wt := filepath.Base(dir)
			tc.work(r, dir)
			err = cleanup(tc.changed)
			if tc.why == "" {
				if _, statErr := os.Stat(dir); (err != nil) != (tc.gone != "") || err != nil && err.Error() != tc.gone || statErr == nil {
					t.Errorf("clean-up = %v, and the worktree is still there: %v", err, statErr == nil)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("clean-up = %v, want the worktree kept with %q", err, tc.why)
			}
			r.app.sweepWorktree(t.Context(), taskWorktreeOf(t, r, dir))
			r.term.absent = true
			if out := r.run(""); !strings.Contains(out, wt+"  "+tc.listed) {
				t.Errorf("list = %q, want %q", out, tc.listed)
			}
			r.term.absent = false
			if tc.applied == "" {
				r.refused("apply "+wt, "changes nothing")
				return
			}
			put(t, dir, "out/report.txt", "r\n", 0o644)
			if out := r.run("apply " + wt); !strings.Contains(out, "not applied: 1 path that git ignores, in "+dir) {
				t.Errorf("apply = %q", out)
			}
			if _, err := os.Stat(filepath.Join(r.repo, tc.applied)); err != nil {
				t.Error(err)
			}
		})
	}
}

func taskWorktreeOf(t *testing.T, r *changesRig, dir string) taskWorktree {
	t.Helper()
	wt, err := r.app.reopenTaskWorktree(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

// A commit on a branch whose files are at another one is not silently left out.
func TestIntegrationWorktreesTakeCommitsNeedsTheBranch(t *testing.T) {
	r := newChangesRig(t)
	name, dir := r.task()
	for _, file := range []string{"one.txt", "two.txt"} {
		put(t, dir, file, "1\n", 0o644)
		r.git(dir, "add", "-A")
		r.git(dir, "commit", "-m", file)
	}
	r.git(dir, "checkout", "-q", "--detach", "HEAD~1")
	r.refused("commits "+name, "switch worktree-"+name)
	r.git(dir, "switch", "-q", "worktree-"+name)
	if out := r.run("commits " + name); !strings.Contains(out, "✓ took 2 commits") {
		t.Errorf("then: %q", out)
	}
}

// Another process has only the lock to tell that a task is at work.
func TestIntegrationWorktreeOfAnotherSessionIsLeftAlone(t *testing.T) {
	r := newChangesRig(t)
	factory := r.app.newGitWorktreeFactory(nil)
	_, dir, cleanup, err := factory(t.Context(), "task-1", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(dir)
	put(t, dir, "half.txt", "half\n", 0o644)
	const busy = "a task of another kode session is still working in it"
	for _, verb := range []string{"apply", "commits", "remove"} {
		r.refused(verb+" "+name, busy)
	}
	if out := r.run(name); !strings.Contains(out, busy) || len(r.term.asked) != 0 {
		t.Errorf("answered %q, asked %q", out, r.term.asked)
	}
	r.app.sweepWorktree(t.Context(), taskWorktreeOf(t, r, dir))
	if err := cleanup(nil); err == nil || !strings.Contains(err.Error(), "worktree kept") {
		t.Fatalf("clean-up = %v", err)
	}

	// The other way round: no task starts in one that is being removed.
	release, err := config.TryLockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := factory(t.Context(), "task-1", nil, dir); err == nil || !strings.Contains(err.Error(), "another kode session is using it") {
		t.Errorf("resumed while it is in use: %v", err)
	}
	release()
	r.run("remove " + name)
	if _, err := os.Stat(dir); err == nil {
		t.Error("the worktree is still there")
	}
}
