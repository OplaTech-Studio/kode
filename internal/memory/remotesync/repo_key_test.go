package remotesync_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

func writeRepoFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// hexSHA names loose object n with a distinct 40-character hex name, so a
// commit chain can be written without hashing its contents.
func hexSHA(n int) string {
	return fmt.Sprintf("%040x", n+1)
}

// writeLooseObject stores raw, compressed, as the loose object called sha. The
// name is not checked against the content: the reader trusts the path.
func writeLooseObject(t *testing.T, gitDir, sha, raw string) {
	t.Helper()
	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	if _, err := zw.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, filepath.Join(gitDir, "objects", sha[:2], sha[2:]), compressed.String())
}

// looseCommitBody is the inflated body of a commit whose only parent is parent.
func looseCommitBody(parent string) string {
	body := "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n"
	if parent != "" {
		body += "parent " + parent + "\n"
	}
	body += "author Test <test@example.com> 1700000000 +0000\n" +
		"committer Test <test@example.com> 1700000000 +0000\n\ninit\n"
	return fmt.Sprintf("commit %d\x00%s", len(body), body)
}

func TestNormalizeOriginURLRejectsUnusableURLsAndKeepsNonDefaultPorts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", ""},
		{"blank", "   ", ""},
		{"scp url without a host", "git@:Org/Repo.git", ""},
		{"scp url without a repository path", "git@github.com:", ""},
		{"url that does not parse", "https://[::1", ""},
		{"url without an authority", "https://", ""},
		{"file url", "file:///tmp/repo", ""},
		{"url without a hostname", "https://:8080/team/repo.git", ""},
		{"host only", "https://example.com", "example.com"},
		{"host with an empty path", "https://example.com/", "example.com"},
		{"dot path", "https://example.com/.", "example.com"},
		{"ipv6 host on a custom port", "http://[::1]:8080/Team/Repo.git", "[::1]:8080/Team/Repo"},
		{"ipv6 host on the default ssh port", "ssh://git@[2001:db8::1]:22/Org/Repo.git", "2001:db8::1/Org/Repo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := remotesync.NormalizeOriginURL(tc.raw); got != tc.want {
				t.Fatalf("NormalizeOriginURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestOriginURLFromGitConfigHonoursQuotesCommentsAndSections(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		config string
		want   string // "" means the key cannot be resolved
	}{
		{
			name:   "quoted value keeps its spaces and drops a trailing comment",
			config: "[remote \"origin\"]\n\turl = \"https://git.example.com/Team/My Repo.git\" # mirror\n",
			want:   "git.example.com/Team/My Repo",
		},
		{
			name:   "unquoted comment ends the value",
			config: "[remote \"origin\"]\n\turl = https://github.com/Org/Repo.git ; preferred clone\n",
			want:   "github.com/org/repo",
		},
		{
			name:   "backslash escapes the next character",
			config: "[remote \"origin\"]\n\turl = \"https://git.example.com/Team/Re\\po.git\"\n",
			want:   "git.example.com/Team/Repo",
		},
		{
			name:   "section header without a closing bracket is no section",
			config: "[remote \"origin\"\n\turl = https://github.com/Org/Repo.git\n[core]\n\tbare = false\n",
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repoDir := t.TempDir()
			writeRepoFile(t, filepath.Join(repoDir, ".git", "config"), tc.config)
			key, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: repoDir}).Key(context.Background())
			if tc.want == "" {
				if !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
					t.Fatalf("Key = (%q, %v), want ErrNoRemoteRepoKey", key, err)
				}
				return
			}
			if err != nil || key != tc.want {
				t.Fatalf("Key = (%q, %v), want %q", key, err, tc.want)
			}
		})
	}
}

func TestRootCommitKeyWalkRefusesBrokenOrHostileHistory(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		build func(t *testing.T, gitDir string) (key string, wantErr bool)
	}{
		{
			name: "detached HEAD names a loose commit directly",
			build: func(t *testing.T, gitDir string) (string, bool) {
				sha := writeLooseGitCommit(t, gitDir, "", "init")
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), sha+"\n")
				return "commit:" + sha, false
			},
		},
		{
			name: "HEAD ref resolves through packed-refs",
			build: func(t *testing.T, gitDir string) (string, bool) {
				root := writeLooseGitCommit(t, gitDir, "", "init")
				other := strings.Repeat("b", 40)
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
				writeRepoFile(t, filepath.Join(gitDir, "packed-refs"),
					"# pack-refs with: peeled sorted\n\n^"+other+"\n"+
						other+" refs/heads/other\n"+
						strings.ToUpper(root)+" refs/heads/main\n")
				return "commit:" + root, false
			},
		},
		{
			name: "HEAD ref with neither a loose ref nor packed-refs",
			build: func(t *testing.T, gitDir string) (string, bool) {
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
				return "", true
			},
		},
		{
			name: "HEAD ref missing from packed-refs",
			build: func(t *testing.T, gitDir string) (string, bool) {
				other := strings.Repeat("b", 40)
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
				writeRepoFile(t, filepath.Join(gitDir, "packed-refs"), other+" refs/heads/other\n")
				return "", true
			},
		},
		{
			name: "loose object named by HEAD is missing",
			build: func(t *testing.T, gitDir string) (string, bool) {
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), strings.Repeat("a", 40)+"\n")
				return "", true
			},
		},
		{
			name: "loose object is not zlib",
			build: func(t *testing.T, gitDir string) (string, bool) {
				sha := strings.Repeat("a", 40)
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), sha+"\n")
				writeRepoFile(t, filepath.Join(gitDir, "objects", sha[:2], sha[2:]), "not zlib at all")
				return "", true
			},
		},
		{
			name: "loose object is a blob, not a commit",
			build: func(t *testing.T, gitDir string) (string, bool) {
				sha := strings.Repeat("c", 40)
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), sha+"\n")
				writeLooseObject(t, gitDir, sha, "blob 5\x00hello")
				return "", true
			},
		},
		{
			name: "commit parent line is not a commit hash",
			build: func(t *testing.T, gitDir string) (string, bool) {
				sha := strings.Repeat("d", 40)
				body := "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nparent not-a-commit-hash\n" +
					"author Test <test@example.com> 1700000000 +0000\n\ninit\n"
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), sha+"\n")
				writeLooseObject(t, gitDir, sha, fmt.Sprintf("commit %d\x00%s", len(body), body))
				return "", true
			},
		},
		{
			name: "commit names itself as its parent",
			build: func(t *testing.T, gitDir string) (string, bool) {
				sha := strings.Repeat("e", 40)
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), sha+"\n")
				writeLooseObject(t, gitDir, sha, looseCommitBody(sha))
				return "", true
			},
		},
		{
			name: "commit chain longer than the walk cap",
			build: func(t *testing.T, gitDir string) (string, bool) {
				const chain = 1001
				for i := range chain {
					parent := ""
					if i+1 < chain {
						parent = hexSHA(i + 1)
					}
					writeLooseObject(t, gitDir, hexSHA(i), looseCommitBody(parent))
				}
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), hexSHA(0)+"\n")
				return "", true
			},
		},
		{
			name: "HEAD holds a hash of the wrong length",
			build: func(t *testing.T, gitDir string) (string, bool) {
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), strings.Repeat("a", 39)+"\n")
				return "", true
			},
		},
		{
			name: "HEAD holds a 40-character hash with a non-hex character",
			build: func(t *testing.T, gitDir string) (string, bool) {
				writeRepoFile(t, filepath.Join(gitDir, "HEAD"), strings.Repeat("g", 40)+"\n")
				return "", true
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repoDir := t.TempDir()
			gitDir := filepath.Join(repoDir, ".git")
			wantKey, wantErr := tc.build(t, gitDir)
			key, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: repoDir}).Key(context.Background())
			if wantErr {
				if !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
					t.Fatalf("Key = (%q, %v), want ErrNoRemoteRepoKey", key, err)
				}
				return
			}
			if err != nil || key != wantKey {
				t.Fatalf("Key = (%q, %v), want %q", key, err, wantKey)
			}
		})
	}
}

func TestKeyResolutionRefusesGitDirectoriesItCannotTrust(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(t *testing.T) string
	}{
		{
			name:  "empty project root",
			setup: func(t *testing.T) string { return "" },
		},
		{
			name: "project root does not exist",
			setup: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing")
			},
		},
		{
			name:  "directory without a .git",
			setup: func(t *testing.T) string { return t.TempDir() },
		},
		{
			name: "symlinked .git",
			setup: func(t *testing.T) string {
				repoDir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeGitOriginConfig(t, repoDir, "https://github.com/Org/Repo.git")
				project := t.TempDir()
				if err := os.Symlink(filepath.Join(repoDir, ".git"), filepath.Join(project, ".git")); err != nil {
					t.Fatal(err)
				}
				return project
			},
		},
		{
			name: ".git file larger than the read cap",
			setup: func(t *testing.T) string {
				project := t.TempDir()
				writeRepoFile(t, filepath.Join(project, ".git"), strings.Repeat("x", 1<<20+1))
				return project
			},
		},
		{
			name: ".git file is not a gitdir pointer",
			setup: func(t *testing.T) string {
				project := t.TempDir()
				writeRepoFile(t, filepath.Join(project, ".git"), "not a pointer\n")
				return project
			},
		},
		{
			name: ".git file names an empty gitdir",
			setup: func(t *testing.T) string {
				project := t.TempDir()
				writeRepoFile(t, filepath.Join(project, ".git"), "gitdir:\n")
				return project
			},
		},
		{
			name: ".git file names a missing gitdir",
			setup: func(t *testing.T) string {
				project := t.TempDir()
				writeRepoFile(t, filepath.Join(project, ".git"), "gitdir: ../nowhere\n")
				return project
			},
		},
		{
			name: "submodule git dir without a core.worktree back-pointer",
			setup: func(t *testing.T) string {
				base, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				modDir := filepath.Join(base, ".git", "modules", "sub")
				subDir := filepath.Join(base, "sub")
				writeRepoFile(t, filepath.Join(modDir, "config"),
					"[remote \"origin\"]\n\turl = git@github.com:Org/SubLib.git\n")
				writeRepoFile(t, filepath.Join(subDir, ".git"), "gitdir: ../.git/modules/sub\n")
				return subDir
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := tc.setup(t)
			key, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: root}).Key(context.Background())
			if !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
				t.Fatalf("Key = (%q, %v), want ErrNoRemoteRepoKey", key, err)
			}
		})
	}
}

// linkedWorktree is a checkout at wt whose .git file points into the main
// repository's .git/worktrees/wt, with the back-pointers git writes there.
type linkedWorktree struct {
	root     string
	gitDir   string // <main>/.git/worktrees/wt
	entryDir string // <main>/.git
}

func newLinkedWorktree(t *testing.T) linkedWorktree {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(base, "main")
	l := linkedWorktree{root: filepath.Join(base, "wt"), entryDir: filepath.Join(mainDir, ".git")}
	l.gitDir = filepath.Join(l.entryDir, "worktrees", "wt")
	if err := os.MkdirAll(l.gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(l.root, 0o755); err != nil {
		t.Fatal(err)
	}
	writeGitOriginConfig(t, mainDir, "https://github.com/Org/Repo.git")
	writeRepoFile(t, filepath.Join(l.root, ".git"), "gitdir: "+l.gitDir+"\n")
	l.writeCommondir(t, "../..")
	l.writeBackPointer(t, filepath.Join(l.root, ".git"))
	return l
}

func (l linkedWorktree) writeCommondir(t *testing.T, dir string) {
	t.Helper()
	writeRepoFile(t, filepath.Join(l.gitDir, "commondir"), dir+"\n")
}

func (l linkedWorktree) writeBackPointer(t *testing.T, target string) {
	t.Helper()
	writeRepoFile(t, filepath.Join(l.gitDir, "gitdir"), target+"\n")
}

func TestLinkedWorktreeResolvesThroughTheMainRepository(t *testing.T) {
	t.Parallel()

	l := newLinkedWorktree(t)
	key, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: l.root}).Key(context.Background())
	if err != nil || key != "github.com/org/repo" {
		t.Fatalf("Key = (%q, %v), want github.com/org/repo through the main repository config", key, err)
	}
}

func TestLinkedWorktreeWithBrokenBackPointersIsRefused(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		breaks func(t *testing.T, l linkedWorktree)
	}{
		{
			name:   "commondir leaves the worktrees directory",
			breaks: func(t *testing.T, l linkedWorktree) { l.writeCommondir(t, "../../..") },
		},
		{
			name:   "commondir names a directory that does not exist",
			breaks: func(t *testing.T, l linkedWorktree) { l.writeCommondir(t, "missing") },
		},
		{
			name: "gitdir back-pointer is missing",
			breaks: func(t *testing.T, l linkedWorktree) {
				if err := os.Remove(filepath.Join(l.gitDir, "gitdir")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "gitdir back-pointer names another checkout",
			breaks: func(t *testing.T, l linkedWorktree) { l.writeBackPointer(t, l.entryDir) },
		},
		{
			name:   "gitdir back-pointer names a path that does not exist",
			breaks: func(t *testing.T, l linkedWorktree) { l.writeBackPointer(t, l.root+"-gone") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newLinkedWorktree(t)
			tc.breaks(t, l)
			key, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: l.root}).Key(context.Background())
			if !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
				t.Fatalf("Key = (%q, %v), want ErrNoRemoteRepoKey", key, err)
			}
		})
	}
}

func TestRemoteTrustRejectsFilesItCannotReadOrDecode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		prepare func(t *testing.T, dir string)
		wantErr string
	}{
		{
			name: "remote.yaml is a directory",
			prepare: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, "remote.yaml"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "read remote trust",
		},
		{
			name: "remote.yaml is larger than the read cap",
			prepare: func(t *testing.T, dir string) {
				writeRepoFile(t, filepath.Join(dir, "remote.yaml"), strings.Repeat("#", 1<<20+1))
			},
			wantErr: "read remote trust",
		},
		{
			name: "remote.yaml holds an unknown field",
			prepare: func(t *testing.T, dir string) {
				writeRepoFile(t, filepath.Join(dir, "remote.yaml"),
					"trusted: true\nremote_repo_key: github.com/org/repo\nsurprise: 1\n")
			},
			wantErr: "decode remote trust",
		},
		{
			name: "remote.yaml is not yaml",
			prepare: func(t *testing.T, dir string) {
				writeRepoFile(t, filepath.Join(dir, "remote.yaml"), "trusted: [unclosed\n")
			},
			wantErr: "decode remote trust",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tc.prepare(t, dir)

			if _, err := remotesync.LoadRemoteTrust(dir); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadRemoteTrust err = %v, want containing %q", err, tc.wantErr)
			}
			trusted, prev, server, err := remotesync.CheckRemoteTrust(filepath.Join(dir, "remote.yaml"), "github.com/org/repo")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CheckRemoteTrust err = %v, want containing %q", err, tc.wantErr)
			}
			if trusted || prev != "" || server != "" {
				t.Fatalf("CheckRemoteTrust = (%v, %q, %q) with an error, want nothing reported", trusted, prev, server)
			}
			if err := remotesync.RevokeRemoteTrust(dir); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("RevokeRemoteTrust err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestMissingOrEmptyRemoteTrustReadsAsUntrusted(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		content   string
		writeFile bool
	}{
		{name: "missing remote.yaml"},
		{name: "whitespace-only remote.yaml", content: " \n\t\n", writeFile: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			trustPath := filepath.Join(dir, "remote.yaml")
			if tc.writeFile {
				writeRepoFile(t, trustPath, tc.content)
			}

			rt, err := remotesync.LoadRemoteTrust(dir)
			if err != nil || rt != (remotesync.RemoteTrust{}) {
				t.Fatalf("LoadRemoteTrust = (%+v, %v), want the zero record", rt, err)
			}
			trusted, prev, server, err := remotesync.CheckRemoteTrust(trustPath, "github.com/org/repo")
			if err != nil || trusted || prev != "" || server != "" {
				t.Fatalf("CheckRemoteTrust = (%v, %q, %q, %v), want nothing trusted", trusted, prev, server, err)
			}
			if err := remotesync.RevokeRemoteTrust(dir); err != nil {
				t.Fatalf("RevokeRemoteTrust: %v", err)
			}
			_, statErr := os.Stat(trustPath)
			if tc.writeFile {
				raw, err := os.ReadFile(trustPath)
				if err != nil || string(raw) != tc.content {
					t.Fatalf("revoke rewrote an empty trust file: %q, %v", raw, err)
				}
			} else if !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("revoke created a trust file: stat err = %v", statErr)
			}
		})
	}
}

func TestSaveRemoteTrustRecordsTrustAndRevokesItWithoutLosingTheKey(t *testing.T) {
	t.Parallel()

	stateDir := filepath.Join(t.TempDir(), "projects", "kode-abc")
	trustPath := filepath.Join(stateDir, "remote.yaml")
	const (
		key    = "github.com/org/repo"
		server = "https://memory.example.com"
	)
	if err := remotesync.SaveRemoteTrust(trustPath, key, remotesync.ProjectIDForKey(key), server); err != nil {
		t.Fatalf("SaveRemoteTrust: %v", err)
	}
	info, err := os.Stat(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("remote.yaml mode = %o, want 600", perm)
	}
	want := remotesync.RemoteTrust{Trusted: true, RemoteRepoKey: key, ServerURL: server}
	if rt, err := remotesync.LoadRemoteTrust(stateDir); err != nil || rt != want {
		t.Fatalf("LoadRemoteTrust = (%+v, %v), want %+v", rt, err, want)
	}
	if err := remotesync.RevokeRemoteTrust(stateDir); err != nil {
		t.Fatalf("RevokeRemoteTrust: %v", err)
	}
	revoked := remotesync.RemoteTrust{RemoteRepoKey: key, ServerURL: server}
	if rt, err := remotesync.LoadRemoteTrust(stateDir); err != nil || rt != revoked {
		t.Fatalf("LoadRemoteTrust after revoke = (%+v, %v), want %+v", rt, err, revoked)
	}
	trusted, prev, savedServer, err := remotesync.CheckRemoteTrust(trustPath, key)
	if err != nil || trusted || prev != key || savedServer != server {
		t.Fatalf("CheckRemoteTrust after revoke = (%v, %q, %q, %v)", trusted, prev, savedServer, err)
	}
}

func TestSaveRemoteTrustReportsWhereItCannotWrite(t *testing.T) {
	t.Parallel()

	t.Run("state directory path is a regular file", func(t *testing.T) {
		t.Parallel()
		blocker := filepath.Join(t.TempDir(), "state")
		if err := os.WriteFile(blocker, []byte("not a directory"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := remotesync.SaveRemoteTrust(filepath.Join(blocker, "remote.yaml"), "github.com/org/repo", "kode-abc", "https://memory.example.com")
		if err == nil || !strings.Contains(err.Error(), "create project state dir") {
			t.Fatalf("SaveRemoteTrust err = %v, want a state dir failure", err)
		}
		if raw, rErr := os.ReadFile(blocker); rErr != nil || string(raw) != "not a directory" {
			t.Fatalf("blocking file changed to %q, %v", raw, rErr)
		}
	})

	t.Run("remote.yaml path is a directory", func(t *testing.T) {
		t.Parallel()
		stateDir := filepath.Join(t.TempDir(), "kode-abc")
		trustDir := filepath.Join(stateDir, "remote.yaml")
		writeRepoFile(t, filepath.Join(trustDir, "keep"), "x")
		err := remotesync.SaveRemoteTrust(trustDir, "github.com/org/repo", "kode-abc", "https://memory.example.com")
		if err == nil || !strings.Contains(err.Error(), "save remote.yaml") {
			t.Fatalf("SaveRemoteTrust err = %v, want a save failure", err)
		}
		entries, err := os.ReadDir(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != "remote.yaml" {
				t.Fatalf("saving left %s behind in the state dir", e.Name())
			}
		}
		if info, err := os.Stat(trustDir); err != nil || !info.IsDir() {
			t.Fatalf("trust directory was replaced: info=%v err=%v", info, err)
		}
		if _, err := remotesync.LoadRemoteTrust(stateDir); err == nil {
			t.Fatal("LoadRemoteTrust read a directory as a trust file")
		}
	})
}

func TestKeyResolverSeesFirstCommitWithoutGitConfigChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("unborn git repo gets a first commit", func(t *testing.T) {
		t.Parallel()
		repoDir := t.TempDir()
		gitDir := filepath.Join(repoDir, ".git")
		writeRepoFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n")
		writeRepoFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")

		keys := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: repoDir})
		if key, err := keys.Key(ctx); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) || key != "" {
			t.Fatalf("before first commit: Key = (%q, %v), want ErrNoRemoteRepoKey", key, err)
		}

		// Write the first commit without touching .git/config.
		rootSHA := writeLooseGitCommit(t, gitDir, "", "initial commit")
		writeRepoFile(t, filepath.Join(gitDir, "refs", "heads", "main"), rootSHA+"\n")

		if key, err := keys.Key(ctx); err != nil || key != "commit:"+rootSHA {
			t.Fatalf("after first commit: Key = (%q, %v), want %q", key, err, "commit:"+rootSHA)
		}
	})

	t.Run("plain folder initializes git and commits", func(t *testing.T) {
		t.Parallel()
		repoDir := t.TempDir()
		keys := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: repoDir})
		if key, err := keys.Key(ctx); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) || key != "" {
			t.Fatalf("before git init: Key = (%q, %v), want ErrNoRemoteRepoKey", key, err)
		}

		gitDir := filepath.Join(repoDir, ".git")
		writeRepoFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n")
		rootSHA := writeLooseGitCommit(t, gitDir, "", "initial commit")
		writeHeadRef(t, gitDir, rootSHA)

		if key, err := keys.Key(ctx); err != nil || key != "commit:"+rootSHA {
			t.Fatalf("after git init + commit: Key = (%q, %v), want %q", key, err, "commit:"+rootSHA)
		}
	})
}
