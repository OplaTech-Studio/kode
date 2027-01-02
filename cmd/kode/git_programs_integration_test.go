//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// programLog makes programs that write their name to a file when they run.
type programLog struct {
	t   *testing.T
	dir string
}

func (l programLog) program(name, body string) string {
	l.t.Helper()
	path := filepath.Join(l.dir, name)
	put(l.t, l.dir, name, "#!/bin/sh\necho "+name+" >> '"+filepath.Join(l.dir, "ran")+"'\n"+body+"\n", 0o755)
	return path
}

// ran returns the names of the programs that ran since the last call.
func (l programLog) ran() string {
	l.t.Helper()
	path := filepath.Join(l.dir, "ran")
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		l.t.Fatal(err)
	}
	return string(raw)
}

// The config of a repository that came as an archive or on a shared drive can
// name programs. Kode runs git outside the sandbox and without asking.
func TestIntegrationGitRunsNoProgramOfTheRepository(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	log := programLog{t, t.TempDir()}
	put(t, r.repo, ".gitattributes", "*.txt filter=a=b merge=own\n*.bin filter=daemon\n", 0o644)
	for _, name := range []string{"a.txt", "b.bin"} {
		put(t, r.repo, name, "1\n", 0o644)
	}
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "files")
	for key, program := range map[string]string{
		"filter.a=b.clean": log.program("clean", "cat"), "filter.a=b.smudge": log.program("smudge", "cat"), "filter.daemon.process": log.program("process", "exit 1"),
		"merge.own.driver": log.program("merge", ""), "gpg.program": log.program("gpg", "exit 1"), "gpg.ssh.program": log.program("gpg-ssh", "exit 1"),
	} {
		r.git(r.repo, "config", key, program)
	}
	r.git(r.repo, "config", "filter.a=b.required", "true")
	r.git(r.repo, "config", "filter.daemon.required", "true")

	name, dir := r.task()
	put(t, dir, "a.txt", "2\n", 0o644)
	put(t, dir, "b.bin", "2\n", 0o644)
	if _, err := r.worktrees(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	r.run("apply " + name)
	if shown := r.showDiff(""); !strings.Contains(shown, "-1\n+2\n") {
		t.Errorf("the diff:\n%s", shown)
	}
	if st, ok, err := r.app.gitStatus(t.Context()); err != nil || !ok || st.Changed != 2 {
		t.Errorf("status = %+v, %v, %v", st, ok, err)
	}
	if ran := log.ran(); ran != "" {
		t.Errorf("programs of the repository ran:\n%s", ran)
	}
	r.git(r.repo, "diff", "HEAD", "--", "a.txt") // they do run for the user
	if ran := log.ran(); !strings.Contains(ran, "clean") {
		t.Fatalf("the programs are not set up: %q ran", ran)
	}
}

// What git would do with a merge driver is a conflict without it, not a merge
// that leaves one side out.
func TestIntegrationCommitsAreNotMergedByAProgramOfTheRepository(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	log := programLog{t, t.TempDir()}
	put(t, r.repo, ".gitattributes", "*.txt merge=own\n", 0o644)
	put(t, r.repo, "a.txt", "1\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "files")
	r.git(r.repo, "config", "merge.own.driver", log.program("merge", ""))
	name, dir := r.task()
	for where, text := range map[string]string{dir: "task\n", r.repo: "user\n"} {
		put(t, where, "a.txt", text, 0o644)
		r.git(where, "commit", "-am", text)
	}
	r.refused("commits "+name, "could not put the commits on the branch of "+r.repo+", which is as it was")
	if got := filesOf(t, r.repo)["a.txt"]; !strings.Contains(got, "user") {
		t.Errorf("a.txt is %q", got)
	}
	if ran := log.ran(); ran != "" {
		t.Errorf("programs of the repository ran:\n%s", ran)
	}
}

func TestIntegrationCommitsAreNotSignedByAProgramOfTheRepository(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	log := programLog{t, t.TempDir()}
	name, dir := r.task()
	for where, file := range map[string]string{dir: "task.txt", r.repo: "user.txt"} {
		put(t, where, file, "1\n", 0o644)
		r.git(where, "add", "-A")
		r.git(where, "commit", "-m", file)
	}
	r.git(r.repo, "config", "commit.gpgSign", "true")
	r.git(r.repo, "config", "gpg.program", log.program("gpg", "exit 1"))
	r.refused("commits "+name, "failed to sign")
	if ran := log.ran(); ran != "" {
		t.Errorf("programs of the repository ran:\n%s", ran)
	}
}

// The filters in the user's own settings, such as those of Git LFS, do run.
func TestIntegrationGitRunsTheFiltersOfTheUser(t *testing.T) {
	log := programLog{t, t.TempDir()}
	put(t, log.dir, "gitconfig", "[filter \"mine\"]\n\tclean = \""+log.program("clean", "sed s/secret/hidden/")+"\"\n", 0o644)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(log.dir, "gitconfig"))
	r := newChangesRig(t)
	put(t, r.repo, ".gitattributes", "*.txt filter=mine\n", 0o644)
	put(t, r.repo, "a.txt", "1\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "files")
	put(t, r.repo, "a.txt", "a secret\n", 0o644)
	if shown := r.showDiff(""); !strings.Contains(shown, "+a hidden\n") {
		t.Errorf("the diff:\n%s", shown)
	}
}

// Git looks for changes in a submodule by running itself there, where the
// submodule's own config counts.
func TestIntegrationGitRunsNothingInSubmodules(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	log := programLog{t, t.TempDir()}
	clean := log.program("clean", "cat")
	sub := filepath.Join(r.repo, "sub")
	git := initWorktreeTestRepo(t, sub)
	put(t, sub, ".gitattributes", "* filter=x\n", 0o644)
	git(sub, "add", "-A")
	git(sub, "commit", "-m", "s")
	git(sub, "config", "filter.x.clean", clean)
	put(t, r.repo, ".gitmodules", "[submodule \"sub\"]\n\tpath = sub\n\turl = ./sub\n\tignore = none\n", 0o644)
	r.git(r.repo, "-c", "advice.addEmbeddedRepo=false", "add", "-A")
	r.git(r.repo, "commit", "-m", "submodule")
	put(t, sub, "README.md", "dirty\n", 0o644)
	log.ran()

	if out, err := r.diff(t.Context(), ""); err != nil || out != "no uncommitted changes · kode does not look into 1 submodule" {
		t.Errorf("/diff = %q, %v", out, err)
	}
	if st, _, err := r.app.gitStatus(t.Context()); err != nil || st.Changed != 0 {
		t.Errorf("status = %+v, %v", st, err)
	}
	if err := r.app.pickCommits(t.Context(), "HEAD..HEAD"); err != nil && strings.Contains(err.Error(), "uncommitted") {
		t.Error(err)
	}

	factory := r.app.newGitWorktreeFactory(nil)
	for name, fill := range map[string]bool{"empty": false, "filled": true} {
		_, dir, cleanup, err := factory(t.Context(), name, r.app.Authorizer, "")
		if err != nil {
			t.Fatal(err)
		}
		if fill {
			own := filepath.Join(dir, "sub")
			git(dir, "clone", "--quiet", sub, own)
			git(own, "config", "filter.x.clean", clean)
			put(t, own, "README.md", "work\n", 0o644)
			log.ran()
		}
		err = cleanup(nil)
		if _, statErr := os.Stat(dir); (statErr == nil) != fill || (err != nil) != fill {
			t.Errorf("%s: clean-up says %v; the worktree: %v", name, err, statErr)
		}
	}
	if ran := log.ran(); ran != "" {
		t.Errorf("programs of the submodule ran:\n%s", ran)
	}
}

// Git fetches an object it misses from the remote, with a program that the
// config of the repository names.
func TestIntegrationGitFetchesNothing(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	log := programLog{t, t.TempDir()}
	blob := strings.TrimSpace(r.git(r.repo, "rev-parse", "HEAD:README.md"))
	gitDir := strings.TrimSpace(r.git(r.repo, "rev-parse", "--absolute-git-dir"))
	if err := os.Rename(filepath.Join(gitDir, "objects", blob[:2], blob[2:]), filepath.Join(log.dir, "gone")); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"remote.origin.url": "ssh://example.invalid/x", "remote.origin.promisor": "true", "core.sshCommand": log.program("ssh", "exit 1"),
	} {
		r.git(r.repo, "config", key, value)
	}
	before, err := os.ReadFile(filepath.Join(gitDir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, r.repo, "README.md", "changed\n", 0o644)
	if out, err := r.diff(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "unable to read "+blob) {
		t.Errorf("/diff = %q, %v", out, err)
	}
	if ran := log.ran(); ran != "" {
		t.Errorf("git tried to fetch:\n%s", ran)
	}
	if after, err := os.ReadFile(filepath.Join(gitDir, "config")); err != nil || string(after) != string(before) {
		t.Errorf("the git config is now, %v:\n%s", err, after)
	}
}
