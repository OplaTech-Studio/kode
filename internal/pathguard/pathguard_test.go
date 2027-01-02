package pathguard_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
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

func TestCheckAll(t *testing.T) {
	t.Parallel()

	base := evalTemp(t)
	wt := filepath.Join(base, "wt")
	mkdir(t, filepath.Join(wt, ".git"))
	mkdir(t, filepath.Join(base, "outside"))
	kode := filepath.Join(base, "kode")
	mkdir(t, kode)
	// A second kode home inside the worktree, as when the repository is $HOME.
	userKode := filepath.Join(wt, ".kode")
	mkdir(t, userKode)
	for link, target := range map[string]string{
		"out": filepath.Join(base, "outside"),
		"g":   ".git",
		"k":   ".kode",
	} {
		if err := os.Symlink(target, filepath.Join(wt, link)); err != nil {
			t.Fatal(err)
		}
	}
	primary, err := pathguard.New(wt, kode)
	if err != nil {
		t.Fatal(err)
	}
	second, err := pathguard.New(wt, userKode)
	if err != nil {
		t.Fatal(err)
	}
	guards := []*pathguard.Guard{primary, second}

	cases := []struct {
		name, path string
		want       error
	}{
		{"inside", "main.go", nil},
		{"symlink escaping the worktree", "out/x", pathguard.ErrOutsideWorktree},
		{"dot-dot escaping the worktree", "../outside/x", pathguard.ErrOutsideWorktree},
		{"git metadata", ".git/config", pathguard.ErrGitMetadata},
		{"symlink into git metadata", "g/config", pathguard.ErrGitMetadata},
		{"second guard's kode home", "k/secret", pathguard.ErrKodeHome},
		{"kode home wins over outside the worktree", "../kode/x", pathguard.ErrKodeHome},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := pathguard.CheckAll(guards, tc.path); !errors.Is(err, tc.want) {
				t.Errorf("CheckAll(%q) = %v, want %v", tc.path, err, tc.want)
			}
		})
	}

	t.Run("only the first guard confines to the worktree", func(t *testing.T) {
		// second does not guard base/kode, and as the first guard it reports
		// the escape before primary would report kode home.
		if err := pathguard.CheckAll([]*pathguard.Guard{second, primary}, "../kode/x"); !errors.Is(err, pathguard.ErrOutsideWorktree) {
			t.Fatalf("got %v, want ErrOutsideWorktree", err)
		}
	})
	t.Run("Locate error is returned as is", func(t *testing.T) {
		err := pathguard.CheckAll(guards, "bad\x00path")
		if err == nil || errors.Is(err, pathguard.ErrOutsideWorktree) || errors.Is(err, pathguard.ErrKodeHome) {
			t.Fatalf("got %v, want the Locate error", err)
		}
	})
	t.Run("no guards passes", func(t *testing.T) {
		if err := pathguard.CheckAll(nil, "../outside/x"); err != nil {
			t.Fatalf("got %v", err)
		}
	})
}

func TestNewGuards(t *testing.T) {
	t.Parallel()

	base := evalTemp(t)
	wt := filepath.Join(base, "wt")
	mkdir(t, wt)
	custom := filepath.Join(base, "custom-kode")
	mkdir(t, custom)
	withKode := filepath.Join(base, "home-with-kode")
	mkdir(t, filepath.Join(withKode, ".kode"))
	withFile := filepath.Join(base, "home-with-file")
	mkdir(t, withFile)
	if err := os.WriteFile(filepath.Join(withFile, ".kode"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, kodeHome, userHome string
		want                     int
	}{
		{"no user home", custom, "", 1},
		{"user ~/.kode is the kode home", filepath.Join(withKode, ".kode"), withKode, 1},
		{"user ~/.kode is another directory", custom, withKode, 2},
		{"user ~/.kode does not exist", custom, filepath.Join(base, "missing"), 1},
		{"user ~/.kode is a file", custom, withFile, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guards, err := pathguard.NewGuards(wt, tc.kodeHome, tc.userHome)
			if err != nil {
				t.Fatal(err)
			}
			if len(guards) != tc.want {
				t.Fatalf("got %d guards, want %d", len(guards), tc.want)
			}
			if err := guards[0].CheckRead(filepath.Join(tc.kodeHome, "x")); !errors.Is(err, pathguard.ErrKodeHome) {
				t.Errorf("kode home: got %v, want ErrKodeHome", err)
			}
		})
	}

	t.Run("second guard blocks the default kode home", func(t *testing.T) {
		guards, err := pathguard.NewGuards(wt, custom, withKode)
		if err != nil {
			t.Fatal(err)
		}
		if err := guards[1].CheckRead(filepath.Join(withKode, ".kode", "config.yaml")); !errors.Is(err, pathguard.ErrKodeHome) {
			t.Fatalf("got %v, want ErrKodeHome", err)
		}
	})
	t.Run("missing worktree fails", func(t *testing.T) {
		if _, err := pathguard.NewGuards(filepath.Join(base, "no-such-wt"), custom, withKode); err == nil {
			t.Fatal("want an error for a missing worktree")
		}
	})
}

func TestLexicalRel(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, dir, target string
		wantRel           string
		wantOK            bool
	}{
		{"same directory", "/a/b", "/a/b", ".", true},
		{"child", "/a/b", "/a/b/c/d.go", filepath.Join("c", "d.go"), true},
		{"cleaned before comparing", "/a/b/", "/a/b/./c/../d", "d", true},
		{"parent", "/a/b", "/a", "", false},
		{"sibling sharing a prefix", "/a/b", "/a/bc", "", false},
		{"dot-dot escape", "/a/b", "/a/b/../c", "", false},
		{"name starting with dots stays inside", "/a/b", "/a/b/..c", "..c", true},
		{"filesystem root", "/", "/x", "x", true},
		{"relative paths", "src", filepath.Join("src", "x"), "x", true},
		{"absolute against relative", "/a", "a/b", "", false},
		{"empty dir", "", "/a", "", false},
		{"empty target", "/a", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel, ok := pathguard.LexicalRel(tc.dir, tc.target)
			if rel != tc.wantRel || ok != tc.wantOK {
				t.Errorf("LexicalRel(%q, %q) = (%q, %v), want (%q, %v)", tc.dir, tc.target, rel, ok, tc.wantRel, tc.wantOK)
			}
			if got := pathguard.LexicallyWithin(tc.dir, tc.target); got != tc.wantOK {
				t.Errorf("LexicallyWithin(%q, %q) = %v, want %v", tc.dir, tc.target, got, tc.wantOK)
			}
		})
	}

	// The comparison is by spelling only: a symlink inside the directory that
	// points out of it still counts as inside. Callers must pass canonical
	// paths, and trust decisions go through Guard, which follows the link.
	t.Run("does not follow symlinks", func(t *testing.T) {
		base := evalTemp(t)
		wt := filepath.Join(base, "wt")
		mkdir(t, wt)
		mkdir(t, filepath.Join(base, "outside"))
		if err := os.Symlink(filepath.Join(base, "outside"), filepath.Join(wt, "out")); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(wt, "out", "x")
		if !pathguard.LexicallyWithin(wt, link) {
			t.Fatalf("LexicallyWithin(%q, %q) = false, want true by spelling", wt, link)
		}
		g, err := pathguard.New(wt, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := g.CheckRead(link); !errors.Is(err, pathguard.ErrOutsideWorktree) {
			t.Fatalf("Guard.CheckRead(%q) = %v, want ErrOutsideWorktree", link, err)
		}
	})
}

// A nested clone has its own git directory, which identity does not know: it is
// recognised by name where a path lands, and only below the worktree root.
func TestLocateRecognisesNestedGitDirectories(t *testing.T) {
	t.Parallel()
	base := evalTemp(t)
	// The worktree's own parent is named like a git directory.
	wt := filepath.Join(base, ".git", "wt")
	mkdir(t, filepath.Join(wt, "sub", "lib", ".git", "hooks"))
	if err := os.Symlink(filepath.Join("sub", "lib", ".git"), filepath.Join(wt, "g")); err != nil {
		t.Fatal(err)
	}
	g, err := pathguard.New(wt, filepath.Join(base, ".kode"))
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{
		"main.go":                       false,
		"sub/lib/main.go":               false,
		"sub/lib/.gitignore":            false,
		"sub/lib/.git/hooks/pre-commit": true,
		"g/hooks/pre-commit":            true,
		"sub/lib/.GIT/config":           true,
		"not-yet-cloned/.git/config":    true,
	} {
		loc, err := g.Locate(p)
		if err != nil {
			t.Fatalf("Locate(%q): %v", p, err)
		}
		if !loc.InWorktree || loc.InGitMetadata != want {
			t.Errorf("Locate(%q) = %+v, want in the worktree with InGitMetadata=%v", p, loc, want)
		}
	}
}

func TestHasParentStep(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]bool{"/usr/*/../../x": true, "..": true, "a/..": true, "/usr/lib": false, "a..b/c": false, "...": false, "": false} {
		if got := pathguard.HasParentStep(p); got != want {
			t.Errorf("%q: %t", p, got)
		}
	}
}

// Commands leave what they like in $TMPDIR: a virtual environment has thousands of files.
// They hold no secret of kode, and do not make every file with two names look like one.
func TestFilesOfCommandsDoNotCountAsKodeHome(t *testing.T) {
	t.Parallel()
	base := evalTemp(t)
	wt, kode := filepath.Join(base, "repo"), filepath.Join(base, "home", ".kode")
	left := filepath.Join(kode, config.SandboxTmpRoot, "project", "s", "venv")
	mkdir(t, wt)
	mkdir(t, left)
	for i := range 5100 {
		f, err := os.Create(filepath.Join(left, strconv.Itoa(i)))
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	program := filepath.Join(base, "program")
	if err := os.WriteFile(program, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(program, filepath.Join(base, "program again")); err != nil {
		t.Fatal(err)
	}
	g, err := pathguard.New(wt, kode)
	if err != nil {
		t.Fatal(err)
	}
	if loc, err := g.Locate(program); err != nil || loc.InKodeHome {
		t.Errorf("Locate = %+v, %v, want a file outside of kode home", loc, err)
	}
}

func TestLiesAt(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a/b/x", "other"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"a/link": "b/x", "l": "a", "a/b/up": "../../other"} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, tc := range []struct {
		opened, rel string
		want        bool
	}{
		{"other", "other", true}, {"a/b/x", "a/b/x", true},
		{"a/link", "a/b/x", true},   // opened by a link, and looked at where that leads
		{"a/link", "a/link", false}, // a link itself
		{"l/b/x", "l/b/x", false},   // behind one
		{"a/b/up", "a/b/up", false}, {"a/b/up", "a/b/x", false}, {"other", "a/b/x", false},
		{"other", "gone", false}, {"other", "other/x", false}, {"other", "", false}, {"other", ".", false},
	} {
		info, err := root.Stat(filepath.FromSlash(tc.opened))
		if err != nil {
			t.Fatal(err)
		}
		if got := pathguard.LiesAt(root, filepath.FromSlash(tc.rel), info); got != tc.want {
			t.Errorf("%s opened, at %q: %v", tc.opened, tc.rel, got)
		}
	}
}
