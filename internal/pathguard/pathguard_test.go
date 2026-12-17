package pathguard_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

func evalTemp(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

// caseInsensitive reports whether dir lives on a case-insensitive filesystem.
func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "case-probe")
	mkdir(t, probe)
	_, err := os.Stat(filepath.Join(dir, "CASE-PROBE"))
	return err == nil
}

func TestLocate(t *testing.T) {
	t.Parallel()

	base := evalTemp(t)
	home := filepath.Join(base, "home")
	kode := filepath.Join(home, ".kode")
	mkdir(t, kode)
	mkdir(t, filepath.Join(home, ".git", "hooks"))
	mkdir(t, filepath.Join(home, "src", "-"))
	mkdir(t, filepath.Join(base, "outside"))
	if err := os.Symlink(".git", filepath.Join(home, "g")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "outside"), filepath.Join(home, "out")); err != nil {
		t.Fatal(err)
	}

	// The workspace is $HOME itself, the case where ~/.kode sits inside it.
	g, err := pathguard.New(home, kode)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	type want struct{ inWorktree, inKode, inGit bool }
	cases := map[string]want{
		"src/main.go":                  {true, false, false},
		"new/dir/file.go":              {true, false, false},
		".kode/.env":                   {true, true, false},
		".git/hooks/pre-commit":        {true, false, true},
		"g/hooks/pre-commit":           {true, false, true},
		"out/secret":                   {false, false, false},
		"out/../home/src/x":            {true, false, false},
		"src/-/../../../outside/x":     {false, false, false},
		filepath.Join(kode, "x"):       {true, true, false},
		filepath.Join(base, "outside"): {false, false, false},
		filepath.Join(home, "src", "..", ".kode", "permissions.yaml"): {true, true, false},
	}
	if caseInsensitive(t, base) {
		cases[".KODE/.env"] = want{true, true, false}
		cases[".Kode/permissions.yaml"] = want{true, true, false}
		cases[".GIT/hooks/pre-commit"] = want{true, false, true}
	}
	for p, w := range cases {
		loc, err := g.Locate(p)
		if err != nil {
			t.Errorf("Locate(%q): %v", p, err)
			continue
		}
		got := want{loc.InWorktree, loc.InKodeHome, loc.InGitMetadata}
		if got != w {
			t.Errorf("Locate(%q) = %+v (abs %s), want %+v", p, got, loc.Abs, w)
		}
	}
}

func TestLocateRejectsSymlinkLoopsAndNUL(t *testing.T) {
	t.Parallel()

	wt := evalTemp(t)
	if err := os.Symlink("b", filepath.Join(wt, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(wt, "b")); err != nil {
		t.Fatal(err)
	}
	g, err := pathguard.New(wt, filepath.Join(wt, "no-kode-home"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Locate("a/x"); err == nil {
		t.Error("Locate through a symlink loop succeeded")
	}
	if _, err := g.Locate("x\x00y"); err == nil {
		t.Error("Locate accepted a NUL byte")
	}
}

func TestCheckWrite(t *testing.T) {
	t.Parallel()

	wt := evalTemp(t)
	mkdir(t, filepath.Join(wt, ".git"))
	kode := filepath.Join(wt, ".kode")
	mkdir(t, kode)
	g, err := pathguard.New(wt, kode)
	if err != nil {
		t.Fatal(err)
	}
	for p, wantErr := range map[string]error{
		"main.go":         nil,
		".git/config":     pathguard.ErrGitMetadata,
		".kode/x":         pathguard.ErrKodeHome,
		"../elsewhere.go": pathguard.ErrOutsideWorktree,
	} {
		if err := g.CheckWrite(p); !errors.Is(err, wantErr) {
			t.Errorf("CheckWrite(%q) = %v, want %v", p, err, wantErr)
		}
	}
}

func TestLocateCatchesHardLinksIntoKodeHome(t *testing.T) {
	t.Parallel()

	// A hard link is a second name for the same file, so no directory walk sees
	// ~/.kode in its path; the file's own identity has to be compared.
	base := evalTemp(t)
	wt := filepath.Join(base, "repo")
	kode := filepath.Join(base, "home", ".kode")
	mkdir(t, wt)
	mkdir(t, filepath.Join(kode, "projects", "-repo"))
	secret := filepath.Join(kode, ".env")
	if err := os.WriteFile(secret, []byte("KODE_API_KEY=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(kode, "projects", "-repo", "permissions.yaml")
	if err := os.WriteFile(nested, []byte("allow_commands: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(wt, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(nested, filepath.Join(wt, "perm.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "plain.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	g, err := pathguard.New(wt, kode)
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"notes.txt": true, "perm.yaml": true, "plain.txt": false} {
		loc, err := g.Locate(p)
		if err != nil || loc.InKodeHome != want {
			t.Errorf("Locate(%q).InKodeHome = %v (err %v), want %v", p, loc.InKodeHome, err, want)
		}
	}
	if err := g.CheckRead("notes.txt"); !errors.Is(err, pathguard.ErrKodeHome) {
		t.Errorf("CheckRead(hard link to .env) = %v, want ErrKodeHome", err)
	}
}

// Task sub-agents work in ~/.kode/projects/<repo-id>/worktrees/<name>. Their
// own files are the worktree, not kode's configuration, while everything else
// in kode home (and links into it from the worktree) stays blocked.
func TestWorktreeInsideKodeHomeIsAWorktreeNotKodeHome(t *testing.T) {
	t.Parallel()

	base := evalTemp(t)
	kodeHome := filepath.Join(base, ".kode")
	wt := filepath.Join(kodeHome, "projects", "r1", "worktrees", "task-1")
	mkdir(t, filepath.Join(wt, "src"))
	if err := os.WriteFile(filepath.Join(kodeHome, ".env"), []byte("KODE_API_KEY=x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "src", "a.go"), []byte("package a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(kodeHome, ".env"), filepath.Join(wt, "env-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(kodeHome, ".env"), filepath.Join(wt, "env-hardlink")); err != nil {
		t.Fatal(err)
	}
	g, err := pathguard.New(wt, kodeHome)
	if err != nil {
		t.Fatal(err)
	}

	if err := g.CheckWrite("src/a.go"); err != nil {
		t.Errorf("CheckWrite inside the task worktree = %v, want nil", err)
	}
	if err := g.CheckRead(filepath.Join(wt, "src", "new.go")); err != nil {
		t.Errorf("CheckRead of a new file in the task worktree = %v, want nil", err)
	}
	for _, p := range []string{
		filepath.Join(kodeHome, ".env"),
		"env-link",
		"env-hardlink",
		"../../state.db",
		filepath.Join(kodeHome, "projects", "r1", "worktrees", "task-2", "x"),
	} {
		if err := g.CheckRead(p); !errors.Is(err, pathguard.ErrKodeHome) {
			t.Errorf("CheckRead(%s) = %v, want ErrKodeHome", p, err)
		}
	}
}
