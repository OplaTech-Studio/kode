//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestIntegrationDiffWithoutChangesOrCommits(t *testing.T) {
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
	r := newChangesRig(t)
	put(t, r.repo, "by-hand.txt", "h\n", 0o644)
	if out, err := r.diff(t.Context(), "session"); err != nil || !strings.Contains(out, "changed nothing in this session") {
		t.Errorf("/diff session = %q, %v", out, err)
	}
	done := r.active.beginTurn(r.app, r.session)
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
