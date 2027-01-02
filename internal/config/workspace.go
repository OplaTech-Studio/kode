// Package config resolves workspace paths/repo-ids without spawning git and loads
// YAML, .env, and OS environment configuration. It is the only package permitted
// to read environment variables.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const maxRepoIDPrefixLen = 200

// WorkspacePaths holds resolved canonical paths for the current repository,
// active worktree, working directory, and out-of-repo ~/.kode state files.
type WorkspacePaths struct {
	UserHomeDir         string
	HomeDir             string
	LogFilePath         string
	CWD                 string
	WorktreeRoot        string
	ProjectRoot         string
	RepoID              string
	ProjectStateDir     string
	StateDBPath         string
	PermissionsFilePath string
	TrustFilePath       string
	WriteLockPath       string
	// TmpDir holds files only kode writes and the model may read back with
	// read_file (full logs of truncated tool output). Sandboxed commands can
	// read it but not write it, so they cannot plant symlinks there.
	TmpDir string
	// SandboxTmpDir is TMPDIR (and the Go build cache) for shell commands and
	// hooks: the one place in ~/.kode that a sandboxed command may write.
	SandboxTmpDir string
	// WorktreesDir holds the git worktrees of task sub-agents, outside the
	// repository so a cloned tree cannot plant one.
	WorktreesDir string
	// GitWritePaths are the parts of a linked worktree's git metadata that live
	// outside WorktreeRoot (shared objects and refs, and its own gitdir), which a
	// sandboxed command needs to write for git add and git commit.
	GitWritePaths []string
	// HiddenPaths are files and directories of the worktree that sandboxed
	// commands can neither read nor write: those forbidden to an agent.
	HiddenPaths []string
	// GitIndexDir is the admin directory of a linked worktree in which sandboxed
	// commands may write the index and nothing else, so that git can take back
	// a change to a file but not commit or move a ref. "" for none.
	GitIndexDir string
	// AddedDirs are the canonical paths of the directories the user works on
	// next to the worktree (--add-dir and permissions.add_dirs). None of them
	// holds or lies inside the worktree, another one, or anything private: a
	// command may write in each, so it could swap what lies below for a link.
	AddedDirs []string
}

// PackageDirs are where go and cargo keep the source of the dependencies that they
// have downloaded, below home unless the environment names another place.
func PackageDirs(home string) (dirs []string) {
	goPath, cargo := filepath.Join(home, "go"), filepath.Join(home, ".cargo")
	if set := os.Getenv("GOPATH"); set != "" {
		goPath = filepath.SplitList(set)[0] // where go downloads to
	}
	if set := os.Getenv("CARGO_HOME"); set != "" {
		cargo = set
	}
	modules := filepath.Join(goPath, "pkg", "mod")
	if set := os.Getenv("GOMODCACHE"); set != "" {
		modules = set
	}
	return slices.DeleteFunc([]string{modules, filepath.Join(cargo, "registry")}, func(dir string) bool { return !filepath.IsAbs(dir) })
}

// DefaultHomeDir returns KODE_HOME if set, otherwise ~/.kode.
func DefaultHomeDir() (string, error) {
	if custom, ok := os.LookupEnv("KODE_HOME"); ok && strings.TrimSpace(custom) != "" {
		return filepath.Abs(custom)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir: %w", err)
	}
	return filepath.Join(home, ".kode"), nil
}

// RepoID converts an absolute resolved project root path into a filesystem-safe
// directory name in the style of Claude Code's -Users-name-... folders: every
// byte that is not an ASCII letter or digit becomes '-'. That mapping is lossy
// ("dự-án" and "dữ-án" both become "d------n"), and two projects sharing an id
// would share memory and saved permissions, so a path containing anything but
// letters, digits and '/' gets 12 hex characters of its SHA-256 appended. Paths
// longer than 200 bytes are truncated and get the same suffix.
func RepoID(projectRoot string) string {
	var b strings.Builder
	b.Grow(len(projectRoot))
	lossy := false
	for i := 0; i < len(projectRoot); i++ {
		ch := projectRoot[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			b.WriteByte(ch)
			continue
		}
		b.WriteByte('-')
		lossy = lossy || ch != '/'
	}
	sanitized := b.String()
	if !lossy && len(sanitized) <= maxRepoIDPrefixLen {
		return sanitized
	}
	sum := sha256.Sum256([]byte(projectRoot))
	return sanitized[:min(len(sanitized), maxRepoIDPrefixLen)] + "-" + hex.EncodeToString(sum[:])[:12]
}

// SandboxTmpRoot is the directory in ~/.kode with the SandboxTmpDir of every project.
// A program that opens a unix socket in $TMPDIR, such as the managers and the workers of
// Python's multiprocessing, has 103 bytes for its whole path, so that one is short.
const SandboxTmpRoot = "t"

// shortID stands for repoID where the length of a path counts.
func shortID(repoID string) string {
	sum := sha256.Sum256([]byte(repoID))
	return hex.EncodeToString(sum[:5])
}

// ResolveWorkspace determines ProjectRoot, WorktreeRoot, and RepoID purely via
// filesystem reads (never spawning git, preserving <30ms cold startup).
func ResolveWorkspace(cwd, homeDir string) (WorkspacePaths, error) {
	if strings.TrimSpace(cwd) == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return WorkspacePaths{}, fmt.Errorf("getwd: %w", err)
		}
	}
	absCWD, err := filepath.Abs(cwd)
	if err != nil {
		return WorkspacePaths{}, fmt.Errorf("abs cwd: %w", err)
	}
	resolvedCWD, err := filepath.EvalSymlinks(absCWD)
	if errors.Is(err, fs.ErrNotExist) {
		return WorkspacePaths{}, fmt.Errorf("there is no directory %s", absCWD)
	}
	if err != nil {
		return WorkspacePaths{}, fmt.Errorf("the directory %s cannot be opened: %w", absCWD, err)
	}

	if strings.TrimSpace(homeDir) == "" {
		homeDir, err = DefaultHomeDir()
		if err != nil {
			return WorkspacePaths{}, err
		}
	} else {
		homeDir, err = filepath.Abs(homeDir)
		if err != nil {
			return WorkspacePaths{}, fmt.Errorf("abs homeDir: %w", err)
		}
	}

	projectRoot, worktreeRoot, err := detectGitRoots(resolvedCWD)
	if err != nil {
		return WorkspacePaths{}, err
	}

	userHome, _ := os.UserHomeDir()
	if userHome != "" {
		if resolvedUserHome, evalErr := filepath.EvalSymlinks(userHome); evalErr == nil {
			userHome = resolvedUserHome
		}
	}

	repoID := RepoID(projectRoot)
	projectStateDir := filepath.Join(homeDir, "projects", repoID)

	return WorkspacePaths{
		UserHomeDir:         userHome,
		HomeDir:             homeDir,
		LogFilePath:         filepath.Join(homeDir, "logs", "kode.log"),
		CWD:                 resolvedCWD,
		WorktreeRoot:        worktreeRoot,
		ProjectRoot:         projectRoot,
		RepoID:              repoID,
		ProjectStateDir:     projectStateDir,
		StateDBPath:         filepath.Join(projectStateDir, "state.db"),
		PermissionsFilePath: filepath.Join(projectStateDir, "permissions.yaml"),
		TrustFilePath:       filepath.Join(projectStateDir, "trust.yaml"),
		WriteLockPath:       filepath.Join(projectStateDir, "write.lock"),
		TmpDir:              filepath.Join(projectStateDir, "tmp", "logs"),
		SandboxTmpDir:       filepath.Join(homeDir, SandboxTmpRoot, shortID(repoID), "s"),
		WorktreesDir:        filepath.Join(projectStateDir, "worktrees"),
	}, nil
}

// isEmptyDir reports whether dir holds nothing. Git takes an empty .git for none, and
// a kode that works beside it may have made it (sandbox.holdGitDir).
func isEmptyDir(dir string) bool {
	inside, err := os.ReadDir(dir)
	return err == nil && len(inside) == 0
}

func detectGitRoots(resolvedCWD string) (projectRoot, worktreeRoot string, err error) {
	dir := resolvedCWD
	for {
		dotGit := filepath.Join(dir, ".git")
		info, statErr := os.Stat(dotGit)
		if statErr == nil {
			switch {
			case !info.IsDir():
				return resolveGitFileProjectRoot(dir), dir, nil
			case !isEmptyDir(dotGit):
				return dir, dir, nil
			}
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return "", "", fmt.Errorf("stat %s: %w", dotGit, statErr)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached filesystem root without finding .git.
			return resolvedCWD, resolvedCWD, nil
		}
		dir = parent
	}
}

// resolveGitFileProjectRoot follows a .git file to the repository it belongs to.
// The file is part of the working tree, so it is untrusted: an archive can ship
// one whose commondir names a sibling repository to borrow its memory and saved
// permissions. A linked worktree therefore joins another repository only when
// git's own records agree (LinkedWorktreeGitDir). Anything else, including a
// submodule (no commondir) or an unreadable file, makes the worktree its own
// project.
func resolveGitFileProjectRoot(worktreeDir string) string {
	if common, ok := linkedWorktreeCommonDir(worktreeDir); ok {
		return filepath.Dir(common)
	}
	return worktreeDir
}

func linkedWorktreeCommonDir(worktreeDir string) (string, bool) {
	_, common, ok := LinkedWorktreeGitDir(worktreeDir)
	return common, ok
}

// LinkedWorktreeGitDir returns the admin dir (<common>/worktrees/<name>) and
// the common git dir of the linked worktree at worktreeDir, symlinks
// resolved, only when git's own records agree: worktreeDir/.git is a regular
// "gitdir:" file (not a symlink), its target sits in <common>/worktrees/ as
// its commondir file says, and that dir's "gitdir" file points back at the
// same .git file. It never runs git.
func LinkedWorktreeGitDir(worktreeDir string) (gitDir, commonDir string, ok bool) {
	dotGitFile := filepath.Join(worktreeDir, ".git")
	if info, err := os.Lstat(dotGitFile); err != nil || !info.Mode().IsRegular() {
		return "", "", false
	}
	line, _ := readFirstLine(dotGitFile)
	spec, found := strings.CutPrefix(line, "gitdir:")
	if !found {
		return "", "", false
	}
	if gitDir, ok = ResolvePath(worktreeDir, spec); !ok {
		return "", "", false
	}
	commonSpec, ok := readFirstLine(filepath.Join(gitDir, "commondir"))
	if !ok {
		return "", "", false
	}
	commonDir, ok = ResolvePath(gitDir, commonSpec)
	if !ok || filepath.Dir(gitDir) != filepath.Join(commonDir, "worktrees") {
		return "", "", false
	}
	backSpec, ok := readFirstLine(filepath.Join(gitDir, "gitdir"))
	if !ok {
		return "", "", false
	}
	back, ok := ResolvePath(gitDir, backSpec)
	self, err := filepath.EvalSymlinks(dotGitFile)
	if !ok || err != nil || back != self {
		return "", "", false
	}
	return gitDir, commonDir, true
}

// readFirstLine returns the trimmed first line of a small regular file.
func readFirstLine(path string) (string, bool) {
	raw, err := readConfigFile(path)
	if err != nil {
		return "", false
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	line = strings.TrimSpace(line)
	return line, line != ""
}

// ResolvePath resolves spec against dir and follows symlinks. The target must exist.
func ResolvePath(dir, spec string) (string, bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", false
	}
	if !filepath.IsAbs(spec) {
		spec = filepath.Join(dir, spec)
	}
	resolved, err := filepath.EvalSymlinks(spec)
	return resolved, err == nil
}
