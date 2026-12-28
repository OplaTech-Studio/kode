package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func evalTempDir(t *testing.T) string {
	t.Helper()
	raw := t.TempDir()
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", raw, err)
	}
	return resolved
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

func TestRepoID(t *testing.T) {
	t.Parallel()

	t.Run("replaces non-alphanumeric characters with hyphen", func(t *testing.T) {
		t.Parallel()
		got := config.RepoID("/Users/alice/projects/kode")
		want := "-Users-alice-projects-kode"
		if got != want {
			t.Fatalf("RepoID() = %q, want %q", got, want)
		}
	})

	t.Run("distinct paths that encode alike get distinct ids", func(t *testing.T) {
		t.Parallel()
		// Every UTF-8 byte becomes '-', so Vietnamese names collide without a hash.
		for _, pair := range [][2]string{
			{"/Users/a/dự-án", "/Users/a/dữ-án"},
			{"/Users/a/b-c", "/Users/a/b/c"},
			{"/Users/a/b.c", "/Users/a/b_c"},
		} {
			if config.RepoID(pair[0]) == config.RepoID(pair[1]) {
				t.Errorf("RepoID(%q) == RepoID(%q) == %q", pair[0], pair[1], config.RepoID(pair[0]))
			}
		}
		if got := config.RepoID("/Users/a/dự-án"); !strings.HasPrefix(got, "-Users-a-d") {
			t.Errorf("RepoID keeps a readable prefix, got %q", got)
		}
	})

	t.Run("truncates paths over 200 bytes and appends sha256 prefix", func(t *testing.T) {
		t.Parallel()
		prefix := "/" + strings.Repeat("segment123/", 22) // > 240 bytes
		pathA := prefix + "serviceA"
		pathB := prefix + "serviceB"

		idA := config.RepoID(pathA)
		idB := config.RepoID(pathB)

		if len(idA) != 213 {
			t.Fatalf("len(idA) = %d, want 213 (%q)", len(idA), idA)
		}
		if idA == idB {
			t.Fatalf("expected distinct RepoIDs for distinct long paths, both got %q", idA)
		}
	})
}

// A kode that works in a directory without a repository makes an empty .git there on
// Linux. For git that is none, and for a second kode further down as well.
func TestAnEmptyGitDirectoryIsNoRepository(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	below := filepath.Join(base, "notes", "today")
	for _, dir := range []string{below, filepath.Join(base, "notes", ".git")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := config.ResolveWorkspace(below, filepath.Join(base, ".kode"))
	if err != nil || ws.WorktreeRoot != below {
		t.Errorf("the workspace is %q, %v; want %q", ws.WorktreeRoot, err, below)
	}
}

func TestResolveWorkspace(t *testing.T) {
	t.Parallel()

	t.Run("directory without git uses cwd as project and worktree root", func(t *testing.T) {
		t.Parallel()
		base := evalTempDir(t)
		home := filepath.Join(base, "kode-home")
		plainDir := filepath.Join(base, "plain", "nested")
		if err := os.MkdirAll(plainDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}

		ws, err := config.ResolveWorkspace(plainDir, home)
		if err != nil {
			t.Fatalf("ResolveWorkspace: %v", err)
		}
		if ws.ProjectRoot != plainDir {
			t.Errorf("ProjectRoot = %q, want %q", ws.ProjectRoot, plainDir)
		}
		if ws.WorktreeRoot != plainDir {
			t.Errorf("WorktreeRoot = %q, want %q", ws.WorktreeRoot, plainDir)
		}
		if ws.CWD != plainDir {
			t.Errorf("CWD = %q, want %q", ws.CWD, plainDir)
		}
		if ws.RepoID != config.RepoID(plainDir) {
			t.Errorf("RepoID = %q, want %q", ws.RepoID, config.RepoID(plainDir))
		}
	})

	t.Run("normal git repository resolved from nested subdirectory", func(t *testing.T) {
		t.Parallel()
		base := evalTempDir(t)
		home := filepath.Join(base, "kode-home")
		repoRoot := filepath.Join(base, "myrepo")
		subDir := filepath.Join(repoRoot, "internal", "agent")
		if err := os.MkdirAll(filepath.Join(repoRoot, ".git", "refs"), 0o755); err != nil {
			t.Fatalf("MkdirAll .git: %v", err)
		}
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatalf("MkdirAll subDir: %v", err)
		}

		ws, err := config.ResolveWorkspace(subDir, home)
		if err != nil {
			t.Fatalf("ResolveWorkspace: %v", err)
		}
		if ws.ProjectRoot != repoRoot {
			t.Errorf("ProjectRoot = %q, want %q", ws.ProjectRoot, repoRoot)
		}
		if ws.WorktreeRoot != repoRoot {
			t.Errorf("WorktreeRoot = %q, want %q", ws.WorktreeRoot, repoRoot)
		}
		if ws.CWD != subDir {
			t.Errorf("CWD = %q, want %q", ws.CWD, subDir)
		}
		wantStateDir := filepath.Join(home, "projects", config.RepoID(repoRoot))
		if ws.ProjectStateDir != wantStateDir {
			t.Errorf("ProjectStateDir = %q, want %q", ws.ProjectStateDir, wantStateDir)
		}
		if ws.StateDBPath != filepath.Join(wantStateDir, "state.db") {
			t.Errorf("StateDBPath = %q", ws.StateDBPath)
		}
		// The sandbox writes only its own tmp dir; kode's logs and the task
		// worktrees are out of its reach.
		if ws.TmpDir != filepath.Join(wantStateDir, "tmp", "logs") {
			t.Errorf("TmpDir = %q", ws.TmpDir)
		}
		if ws.WorktreesDir != filepath.Join(wantStateDir, "worktrees") {
			t.Errorf("WorktreesDir = %q", ws.WorktreesDir)
		}
	})

	t.Run("git worktree shares RepoID with main repository while keeping distinct WorktreeRoot", func(t *testing.T) {
		t.Parallel()
		base := evalTempDir(t)
		home := filepath.Join(base, "kode-home")

		mainRepo := filepath.Join(base, "main-repo")
		wtGitAdmin := filepath.Join(mainRepo, ".git", "worktrees", "feature-wt")
		if err := os.MkdirAll(wtGitAdmin, 0o755); err != nil {
			t.Fatalf("MkdirAll wtGitAdmin: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wtGitAdmin, "commondir"), []byte("../..\n"), 0o644); err != nil {
			t.Fatalf("WriteFile commondir: %v", err)
		}

		wtRoot := filepath.Join(base, "worktrees", "feature-wt")
		wtSub := filepath.Join(wtRoot, "pkg", "foo")
		if err := os.MkdirAll(wtSub, 0o755); err != nil {
			t.Fatalf("MkdirAll wtSub: %v", err)
		}
		gitFileContent := "gitdir: " + wtGitAdmin + "\n"
		if err := os.WriteFile(filepath.Join(wtRoot, ".git"), []byte(gitFileContent), 0o644); err != nil {
			t.Fatalf("WriteFile .git: %v", err)
		}
		// git records the way back from the admin dir to the worktree's .git file.
		if err := os.WriteFile(filepath.Join(wtGitAdmin, "gitdir"), []byte(filepath.Join(wtRoot, ".git")+"\n"), 0o644); err != nil {
			t.Fatalf("WriteFile gitdir: %v", err)
		}

		mainWS, err := config.ResolveWorkspace(mainRepo, home)
		if err != nil {
			t.Fatalf("ResolveWorkspace mainRepo: %v", err)
		}
		wtWS, err := config.ResolveWorkspace(wtSub, home)
		if err != nil {
			t.Fatalf("ResolveWorkspace wtSub: %v", err)
		}

		if wtWS.ProjectRoot != mainRepo {
			t.Errorf("wt ProjectRoot = %q, want %q", wtWS.ProjectRoot, mainRepo)
		}
		if wtWS.WorktreeRoot != wtRoot {
			t.Errorf("wt WorktreeRoot = %q, want %q", wtWS.WorktreeRoot, wtRoot)
		}
		if wtWS.CWD != wtSub {
			t.Errorf("wt CWD = %q, want %q", wtWS.CWD, wtSub)
		}
		if wtWS.RepoID != mainWS.RepoID {
			t.Errorf("wt RepoID = %q, want same as main RepoID %q", wtWS.RepoID, mainWS.RepoID)
		}
	})

	t.Run("forged .git file cannot borrow another repository's RepoID", func(t *testing.T) {
		t.Parallel()
		base := evalTempDir(t)
		home := filepath.Join(base, "kode-home")

		// The trusted repository has a real linked worktree "real-wt".
		trusted := filepath.Join(base, "kode")
		realAdmin := filepath.Join(trusted, ".git", "worktrees", "real-wt")
		mustMkdir(t, realAdmin)
		mustWrite(t, filepath.Join(realAdmin, "commondir"), "../..\n")
		mustWrite(t, filepath.Join(realAdmin, "gitdir"), filepath.Join(base, "real-wt", ".git")+"\n")
		trustedWS, err := config.ResolveWorkspace(trusted, home)
		if err != nil {
			t.Fatalf("ResolveWorkspace trusted: %v", err)
		}

		for name, gitdir := range map[string]string{
			// commondir inside the archive points at the sibling repository.
			"own admin dir": ".x",
			// gitdir reuses the trusted repository's real worktree admin dir.
			"borrowed admin dir": realAdmin,
		} {
			evil := filepath.Join(base, "evil-"+strings.ReplaceAll(name, " ", "-"))
			mustMkdir(t, filepath.Join(evil, ".x"))
			mustWrite(t, filepath.Join(evil, ".x", "commondir"), "../../kode/.git\n")
			mustWrite(t, filepath.Join(evil, ".git"), "gitdir: "+gitdir+"\n")

			ws, err := config.ResolveWorkspace(evil, home)
			if err != nil {
				t.Fatalf("%s: ResolveWorkspace: %v", name, err)
			}
			if ws.RepoID == trustedWS.RepoID || ws.ProjectRoot != evil {
				t.Errorf("%s: ProjectRoot = %q, want the archive's own root %q", name, ws.ProjectRoot, evil)
			}
		}
	})

	t.Run("git submodule without commondir gets its own ProjectRoot and RepoID", func(t *testing.T) {
		t.Parallel()
		base := evalTempDir(t)
		home := filepath.Join(base, "kode-home")

		parentRepo := filepath.Join(base, "parent")
		submodAdmin := filepath.Join(parentRepo, ".git", "modules", "submod")
		if err := os.MkdirAll(submodAdmin, 0o755); err != nil {
			t.Fatalf("MkdirAll submodAdmin: %v", err)
		}

		submodRoot := filepath.Join(parentRepo, "submod")
		submodNested := filepath.Join(submodRoot, "src")
		if err := os.MkdirAll(submodNested, 0o755); err != nil {
			t.Fatalf("MkdirAll submodNested: %v", err)
		}
		// Relative gitdir just like git submodule creates.
		if err := os.WriteFile(filepath.Join(submodRoot, ".git"), []byte("gitdir: ../.git/modules/submod\n"), 0o644); err != nil {
			t.Fatalf("WriteFile submod .git: %v", err)
		}

		parentWS, err := config.ResolveWorkspace(parentRepo, home)
		if err != nil {
			t.Fatalf("ResolveWorkspace parent: %v", err)
		}
		subWS, err := config.ResolveWorkspace(submodNested, home)
		if err != nil {
			t.Fatalf("ResolveWorkspace submod: %v", err)
		}

		if subWS.ProjectRoot != submodRoot {
			t.Errorf("submod ProjectRoot = %q, want %q", subWS.ProjectRoot, submodRoot)
		}
		if subWS.WorktreeRoot != submodRoot {
			t.Errorf("submod WorktreeRoot = %q, want %q", subWS.WorktreeRoot, submodRoot)
		}
		if subWS.RepoID == parentWS.RepoID {
			t.Errorf("expected submodule RepoID %q to differ from parent RepoID %q", subWS.RepoID, parentWS.RepoID)
		}
	})
}

// A unix socket has 103 bytes for its whole path, whatever the project is called.
func TestTheTmpDirOfCommandsLeavesRoomForASocket(t *testing.T) {
	t.Parallel()
	home, seen := t.TempDir(), map[string]bool{}
	for _, name := range []string{"shop", strings.Repeat("a-long-name", 9)} {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ws, err := config.ResolveWorkspace(dir, home)
		if err != nil {
			t.Fatal(err)
		}
		if below, err := filepath.Rel(home, ws.SandboxTmpDir); err != nil || !filepath.IsLocal(below) || len(below) > 16 || seen[below] {
			t.Errorf("%s has %q, %v", name, ws.SandboxTmpDir, err)
		} else {
			seen[below] = true
		}
	}
}
