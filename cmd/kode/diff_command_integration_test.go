//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// showDiff runs /diff with a terminal and returns what the viewer showed.
func (r *changesRig) showDiff(args string) string {
	r.t.Helper()
	r.term.shown = ""
	if out, err := r.diff(r.t.Context(), args); err != nil {
		r.t.Fatalf("/diff %s = %q, %v", args, out, err)
	}
	return r.term.shown
}

func TestIntegrationDiffShowsEverythingUncommitted(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	put(t, r.repo, "staged.txt", "s\n", 0o644)
	put(t, r.repo, ".gitignore", "ignored.txt\n", 0o644)
	r.git(r.repo, "add", "staged.txt")
	put(t, r.repo, "README.md", "base\nmore\n", 0o644)
	put(t, r.repo, "-new\nname.txt", "n\n", 0o644)
	put(t, r.repo, "ignored.txt", "i\n", 0o644)
	before := r.git(r.repo, "status", "--porcelain")

	r.term.commentOn = "+more"
	shown := r.showDiff("")
	for _, want := range []string{"staged.txt · new file · +1 -0", "README.md · +1 -0", "+more", "name.txt", "+n"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the diff lacks %q:\n%s", want, shown)
		}
	}
	if strings.Contains(shown, "+i\n") {
		t.Errorf("the diff has an ignored file:\n%s", shown)
	}
	if after := r.git(r.repo, "status", "--porcelain"); after != before {
		t.Errorf("status was\n%s\nand is now\n%s", before, after)
	}
	if told := lastUserMessage(r.session); !strings.Contains(told, "diff of uncommitted changes:\n- README.md\n  > +more\n  why this?") {
		t.Errorf("the agent reads %q", told)
	}
}

// A file can change within the second it was committed in, and keep its size.
// Git finds such a change only by the time of its index.
func TestIntegrationDiffSeesAChangeRightAfterTheCommit(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	for i := range 9 {
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		start := time.Now().Unix()
		put(t, r.repo, "README.md", fmt.Sprintf("timeout = %d\n", i), 0o644)
		r.git(r.repo, "commit", "-am", "timeout")
		put(t, r.repo, "README.md", "timeout = 9\n", 0o644)
		if time.Now().Unix() != start {
			continue // too slow to show it
		}
		time.Sleep(time.Second) // or git looks closely because everything is new
		if shown := r.showDiff(""); !strings.Contains(shown, "+timeout = 9") {
			t.Errorf("the diff:\n%s", shown)
		}
		return
	}
	t.Fatal("no commit and change fit into one second")
}

// Data that nobody can read must not push out what comes after it.
func TestIntegrationDiffNamesEveryFile(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	read := func() string {
		c, err := r.app.uncommittedChanges(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return c.summary() + "\n" + c.text
	}
	noise := make([]byte, 11<<20)
	_, _ = rand.NewChaCha8([32]byte{}).Read(noise)
	put(t, r.repo, "README.md", "base\nmore\n", 0o644)
	put(t, r.repo, "app.bin", string(noise), 0o644)
	put(t, r.repo, "z.txt", "last\n", 0o644)
	shown := read()
	for _, want := range []string{"3 files · +2 -0", "README.md · +1 -0", "app.bin · new file · binary", "z.txt · new file · +1 -0", "+last"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the diff lacks %q:\n%.2000s", want, shown)
		}
	}

	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "files")
	put(t, r.repo, "README.md", "base\n", 0o644)
	put(t, r.repo, "big.txt", strings.Repeat("a line of the big file\n", 600_000), 0o644)
	put(t, r.repo, "new\tname", "n\n", 0o644)
	r.git(r.repo, "mv", "z.txt", "zz.txt")
	put(t, r.repo, "zzz.bin", "\x00", 0o644)
	shown = read()
	for _, want := range []string{"5 files · +600001 -1 · 4 not shown", "README.md · +0 -1", "big.txt · +600000 -0", "\"new\\tname\" · +1 -0", "zz.txt · renamed from z.txt\n", "zzz.bin · binary"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the diff lacks %q:\n%.2000s", want, shown)
		}
	}
	name, dir := r.task()
	put(t, dir, "big.txt", strings.Repeat("a line of the big file\n", 600_000), 0o644)
	r.refused("apply "+name, "too large to apply as one patch")
}

func TestIntegrationDiffSaysWhichFilesItCannotRead(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	put(t, r.repo, "closed.txt", "c\n", 0o000)
	if out, err := r.diff(t.Context(), ""); err != nil || out != "no uncommitted changes · 1 file that cannot be read" {
		t.Errorf("/diff = %q, %v", out, err)
	}
	put(t, r.repo, "README.md", "changed\n", 0o644)
	c, err := r.app.uncommittedChanges(t.Context())
	if err != nil || c.summary() != "1 file · +1 -1 · 1 file that cannot be read" || !strings.Contains(c.text, "+changed") {
		t.Errorf("the diff is %s, %v:\n%s", c.summary(), err, c.text)
	}
}

func TestIntegrationDiffLeavesNothingInTheGitDirectory(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	r.git(r.repo, "update-index", "--split-index")
	put(t, r.repo, "new.txt", "n\n", 0o644)
	gitDir := strings.TrimSpace(r.git(r.repo, "rev-parse", "--absolute-git-dir"))
	shared := func() []string {
		names, err := filepath.Glob(filepath.Join(gitDir, "sharedindex.*"))
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	before := shared()
	if shown := r.showDiff(""); len(before) != 1 || !strings.Contains(shown, "new.txt · new file · +1 -0") {
		t.Fatalf("shared parts %q, the diff:\n%s", before, shown)
	}
	if after := shared(); len(after) != len(before) {
		t.Errorf("shared parts of the index: %q, were %q", after, before)
	}
}

func TestIntegrationDiffWithoutChangesOrCommits(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	if out, err := r.diff(t.Context(), ""); err != nil || out != "no uncommitted changes" {
		t.Errorf("/diff = %q, %v", out, err)
	}
	if out, err := r.diff(t.Context(), "main"); err == nil || !strings.Contains(err.Error(), "usage: /diff") {
		t.Errorf("/diff main = %q, %v", out, err)
	}
	r.git(r.repo, "update-ref", "-d", "HEAD")
	if shown := r.showDiff(""); !strings.Contains(shown, "README.md · new file · +1 -0") {
		t.Errorf("before the first commit:\n%s", shown)
	}
}

func TestIntegrationDiffOfALinkedWorktree(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	put(t, r.repo, "README.md", "changed in the first checkout\n", 0o644)
	linked := filepath.Join(t.TempDir(), "linked")
	r.git(r.repo, "worktree", "add", "-b", "other", linked)
	put(t, linked, "here.txt", "h\n", 0o644)
	inst, err := newApp(cliOptions{CWD: linked, HomeDir: r.app.Workspace.HomeDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	c, err := inst.uncommittedChanges(t.Context())
	if err != nil || len(c.files) != 1 || c.files[0].path != "here.txt" {
		t.Errorf("changes = %+v, %v", c.files, err)
	}
}

func TestIntegrationDiffOfTheSession(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	put(t, r.repo, "by-hand.txt", "h\n", 0o644)
	if out, err := r.diff(t.Context(), "session"); err != nil || !strings.Contains(out, "changed nothing in this session") {
		t.Errorf("/diff session = %q, %v", out, err)
	}
	done := r.active.beginTurn(r.app, r.session, false)
	for _, call := range []struct{ name, args string }{
		{"read_file", `{"path":"README.md"}`},
		{"edit_file", `{"path":"README.md","old_text":"base","new_text":"edited"}`},
		{"write_file", `{"path":"made.txt","content":"m\n"}`},
		{"write_file", `{"path":"image.png","content":"p\n"}`},
	} {
		if err := r.app.Authorizer.SetMode("acceptEdits"); err != nil {
			t.Fatal(err)
		}
		if out, err := r.app.Tools.Execute(t.Context(), call.name, json.RawMessage(call.args)); err != nil || out.IsError {
			t.Fatalf("%s = %+v, %v", call.name, out, err)
		}
	}
	done()
	put(t, r.repo, "made.txt", "m\nby hand\n", 0o644)
	put(t, r.repo, "image.png", "p\x00", 0o644)
	want := "README.md · +1 -1\n@@ -1,1 +1,1 @@\n-base\n+edited\n\n" +
		"image.png · new file · not only by kode's file tools · binary\n\n" +
		"made.txt · new file · not only by kode's file tools · +2 -0\n@@ -0,0 +1,2 @@\n+m\n+by hand\n"
	if shown := r.showDiff("session"); shown != want {
		t.Errorf("shown:\n%s\nwant:\n%s", shown, want)
	}
	// The same without a repository, where only the session is known.
	if err := os.Rename(filepath.Join(r.repo, ".git"), filepath.Join(t.TempDir(), "away")); err != nil {
		t.Fatal(err)
	}
	if out, err := r.diff(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "/diff session") {
		t.Errorf("/diff outside a repository = %q, %v", out, err)
	}
	if shown := r.showDiff("session"); shown != want {
		t.Errorf("outside a repository:\n%s", shown)
	}
}
