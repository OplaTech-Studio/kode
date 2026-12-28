//go:build integration

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

// plainFolder is a session in a folder without git, which holds a text and a key.
type plainFolder struct {
	app *app
	dir string
}

func newPlainFolder(t *testing.T) *plainFolder {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull) // nobody has told git a name
	home, dir := t.TempDir(), t.TempDir()
	writeTestProviderConfig(t, home, "http://127.0.0.1:1/v1")
	for file, text := range map[string]string{"menu.md": "coffee", ".env": "KEY=secret"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := newApp(cliOptions{HomeDir: home, CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return &plainFolder{app: a, dir: dir}
}

// git returns what git prints in the folder, an error included.
func (f *plainFolder) git(args ...string) string {
	out, _ := exec.CommandContext(context.Background(), "git", append([]string{"-C", f.dir, "-c", "user.name=a", "-c", "user.email=a@b.c"}, args...)...).CombinedOutput()
	return string(out)
}

func answers(yes bool) func(context.Context, string, string, []string, string) (bool, error) {
	return func(context.Context, string, string, []string, string) (bool, error) { return yes, nil }
}

// A team in a folder without git gets a repository to work in, with what was there and
// without the keys.
func TestAFolderBecomesARepositoryForATeam(t *testing.T) {
	for name, tc := range map[string]struct {
		mode    agent.Mode
		answer  bool
		prepare func(f *plainFolder)
	}{
		"auto mode asks nobody": {agent.ModeAuto, false, func(*plainFolder) { /* no git at all */ }},
		"the user says yes":     {agent.ModeAcceptEdits, true, func(*plainFolder) { /* no git at all */ }},
		"without a commit yet":  {agent.ModeAuto, false, func(f *plainFolder) { f.git("init", "-q") }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlainFolder(t)
			tc.prepare(f)
			f.app.confirmHere = answers(tc.answer)
			if err := f.app.Authorizer.SetMode(tc.mode); err != nil {
				t.Fatal(err)
			}
			if note, err := f.app.gitForTeam(t.Context()); note == "" || err != nil {
				t.Fatalf("%q, %v", note, err)
			}
			if log := f.git("log", "--format=%s", "--name-only"); !strings.HasPrefix(log, "Start") || !strings.Contains(log, "menu.md") || strings.Contains(log, ".env") {
				t.Errorf("the history is\n%s", log)
			}
			if again, err := f.app.gitForTeam(t.Context()); again != "" || err != nil {
				t.Errorf("a second team: %q, %v", again, err)
			}
		})
	}
}

// The usual places of keys and passwords are in no commit, also deep in the folder.
func TestTheFirstCommitHoldsNoKeys(t *testing.T) {
	f := newPlainFolder(t)
	secret := []string{"id_ecdsa", ".ssh/id_work", "ops/.aws/credentials", ".npmrc", ".netrc", "ops/credentials.json", "cert.p12", ".envrc", "ops/.docker/config.json"}
	for _, file := range append([]string{"ops/run.md", "ops/.docker/Dockerfile"}, secret...) {
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(f.dir, file)), 0o700), os.WriteFile(filepath.Join(f.dir, file), []byte("x"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.app.Authorizer.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.gitForTeam(t.Context()); err != nil {
		t.Fatal(err)
	}
	held := strings.Fields(f.git("ls-files"))
	if want := []string{"menu.md", "ops/.docker/Dockerfile", "ops/run.md"}; !slices.Equal(held, want) {
		t.Errorf("the commit holds %q, want %q", held, want)
	}
	if left := f.git("status", "--short"); left != "" {
		t.Errorf("git still offers\n%s", left)
	}
}

// A repository without a commit may have the keys in its index already, and stays without
// them. What is to be filled in is no key, and the user hears what was left out.
func TestTheFirstCommitTakesKeysOutOfTheIndex(t *testing.T) {
	f := newPlainFolder(t)
	for _, file := range []string{".env.example", "id_rsa", "[a] note.pem"} {
		if err := os.WriteFile(filepath.Join(f.dir, file), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.git("init", "-q")
	f.git("add", "-A")
	if err := f.app.Authorizer.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	note, err := f.app.gitForTeam(t.Context())
	if err != nil || !strings.Contains(note, "left out, as they may hold keys: .env, [a] note.pem, id_rsa") {
		t.Fatalf("%q, %v", note, err)
	}
	if held := strings.Fields(f.git("ls-files")); !slices.Equal(held, []string{".env.example", "menu.md"}) {
		t.Errorf("the commit holds %q", held)
	}
	f.git("add", "-A")
	if left := f.git("status", "--short"); left != "" {
		t.Errorf("git still offers\n%s", left)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "id_rsa")); err != nil {
		t.Errorf("the key itself: %v", err)
	}
}

// Whatever is half there becomes a repository all the same: an empty .git, as the
// sandbox leaves one on Linux, and a user with an address and no name.
func TestAHalfMadeRepositoryIsFinished(t *testing.T) {
	f := newPlainFolder(t)
	names := filepath.Join(t.TempDir(), "gitconfig")
	if err := errors.Join(os.Mkdir(filepath.Join(f.dir, ".git"), 0o700), os.WriteFile(names, []byte("[user]\nemail = a@b.c\nuseConfigOnly = true\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", names)
	if err := f.app.Authorizer.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	if note, err := f.app.gitForTeam(t.Context()); note == "" || err != nil {
		t.Fatalf("%q, %v", note, err)
	}
	if log := f.git("log", "--format=%s"); !strings.HasPrefix(log, "Start") {
		t.Errorf("the history is %s", log)
	}
}

// Two sessions that begin a team at the same moment make one repository.
func TestTwoSessionsMakeOneRepository(t *testing.T) {
	f := newPlainFolder(t)
	other, err := newApp(cliOptions{HomeDir: f.app.Workspace.HomeDir, CWD: f.dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	errs := make(chan error, 2)
	for _, a := range []*app{f.app, other} {
		if err := a.Authorizer.SetMode(agent.ModeAuto); err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := a.gitForTeam(context.Background())
			errs <- err
		}()
	}
	if err := errors.Join(<-errs, <-errs); err != nil {
		t.Fatal(err)
	}
	if log := f.git("log", "--format=%s"); strings.TrimSpace(log) != "Start" {
		t.Errorf("the history is\n%s", log)
	}
}

// A command's git init becomes a repository without keys, and none in the home
// directory. Whoever said no to a team can still make one by hand.
func TestARepositoryThatACommandWants(t *testing.T) {
	f := newPlainFolder(t)
	home := f.app.Workspace.UserHomeDir
	f.app.Workspace.UserHomeDir = f.app.Workspace.WorktreeRoot
	if err := f.app.repoForCommand(t.Context(), "main"); err == nil || !f.app.isPlainFolder() {
		t.Fatalf("the home directory became a repository: %v", err)
	}
	f.app.Workspace.UserHomeDir = home

	host := &teamHost{app: f.app}
	f.app.confirmHere = answers(false)
	if err := host.needsGit(t.Context()); !errors.Is(err, errNotWanted) {
		t.Fatalf("after a no: %v", err)
	}
	f.app.confirmHere = nil // asked once
	if err := host.needsGit(t.Context()); !errors.Is(err, errNotWanted) {
		t.Fatalf("the second member: %v", err)
	}
	if err := f.app.repoForCommand(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}
	if status := f.git("status", "--short"); strings.Contains(status, ".env") || !strings.Contains(status, "menu.md") {
		t.Errorf("git offers\n%s", status)
	}
	f.git("add", "-A")
	f.git("commit", "-q", "-m", "mine")
	if err := host.needsGit(t.Context()); err != nil {
		t.Errorf("with a history: %v", err)
	}
}

// Nobody makes a repository without asking, of the home directory, around another one,
// or where there is one.
func TestAFolderStaysAsItIs(t *testing.T) {
	for name, tc := range map[string]struct {
		mode    agent.Mode
		prepare func(f *plainFolder)
		err     string
	}{
		"the user says no":     {agent.ModeAcceptEdits, func(f *plainFolder) { f.app.confirmHere = answers(false) }, "no git history"},
		"nobody can answer":    {agent.ModeAcceptEdits, func(f *plainFolder) { f.app.confirmHere = nil }, "no git history"},
		"the home directory":   {agent.ModeAuto, func(f *plainFolder) { f.app.Workspace.UserHomeDir = f.app.Workspace.WorktreeRoot }, "home directory"},
		"a folder of projects": {agent.ModeAuto, func(f *plainFolder) { f.git("init", "-q", "site") }, "site in it is one of its own"},
		"a repository of theirs": {agent.ModeAuto, func(f *plainFolder) {
			f.git("init", "-q")
			f.git("commit", "-q", "--allow-empty", "-m", "mine")
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlainFolder(t)
			f.app.confirmHere = answers(true)
			tc.prepare(f)
			if err := f.app.Authorizer.SetMode(tc.mode); err != nil {
				t.Fatal(err)
			}
			note, err := f.app.gitForTeam(t.Context())
			if note != "" || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q, %v; want an error with %q", note, err, tc.err)
			}
			if log := f.git("log", "--format=%s"); strings.Contains(log, "Start") {
				t.Errorf("it made a commit:\n%s", log)
			}
		})
	}
}
