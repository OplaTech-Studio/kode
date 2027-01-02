package browser

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// ErrChromeNotFound is returned when no safe Chrome or Chromium binary is installed outside the worktree.
var ErrChromeNotFound = errors.New("chrome or chromium executable was not found")

var defaultChromeNames = []string{
	"google-chrome",
	"google-chrome-stable",
	"chromium",
	"chromium-browser",
}

var darwinApplicationCandidates = []string{
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"/Applications/Chromium.app/Contents/MacOS/Chromium",
}

// LocateOptions configures safe Chrome/Chromium executable discovery.
type LocateOptions struct {
	Workspace  config.WorkspacePaths
	Candidates []string
	PathDirs   func() []string
}

// LocateChromeBinary finds a Chrome or Chromium executable in standard OS
// install locations or absolute PATH directories, resolving symlinks and
// skipping any executable (or symlink target) inside the repository worktree,
// .git metadata, or ~/.kode state directories.
func LocateChromeBinary(opts LocateOptions) (string, error) {
	guards, err := buildBrowserPathGuards(opts.Workspace)
	if err != nil {
		return "", err
	}

	var candidates []string
	if len(opts.Candidates) > 0 {
		candidates = append(candidates, opts.Candidates...)
	} else if runtime.GOOS == "darwin" {
		candidates = append(candidates, darwinApplicationCandidates...)
	}

	pathDirsFn := opts.PathDirs
	if pathDirsFn == nil {
		pathDirsFn = config.PathDirs
	}
	for _, dir := range pathDirsFn() {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		for _, name := range defaultChromeNames {
			candidates = append(candidates, filepath.Join(dir, name))
		}
	}

	snap := false
	seen := make(map[string]bool, len(candidates))
	for _, raw := range candidates {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		safePath, ok := verifySafeExecutable(trimmed, guards)
		if ok && filepath.Base(safePath) == "snap" {
			snap = true // what the name leads to is the starter of all snaps, which takes none of Chrome's options
			continue
		}
		if ok {
			return safePath, nil
		}
	}
	if snap {
		return "", fmt.Errorf("%w, but for a snap, which is kept out of the directory where its profile would be; install Google Chrome, or a Chromium that is no snap", ErrChromeNotFound)
	}
	return "", ErrChromeNotFound
}

func buildBrowserPathGuards(ws config.WorkspacePaths) ([]*pathguard.Guard, error) {
	if strings.TrimSpace(ws.WorktreeRoot) == "" {
		return nil, nil
	}
	primary, err := pathguard.New(ws.WorktreeRoot, ws.HomeDir)
	if err != nil {
		return nil, err
	}
	guards := []*pathguard.Guard{primary}
	if ws.UserHomeDir != "" {
		defaultKode := filepath.Join(ws.UserHomeDir, ".kode")
		if filepath.Clean(defaultKode) != filepath.Clean(ws.HomeDir) {
			if extra, extraErr := pathguard.New(ws.WorktreeRoot, defaultKode); extraErr == nil {
				guards = append(guards, extra)
			}
		}
	}
	return guards, nil
}

func verifySafeExecutable(candidate string, guards []*pathguard.Guard) (string, bool) {
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		return "", false
	}
	linfo, err := os.Lstat(absCand)
	if err != nil || linfo.IsDir() {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(absCand)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", false
	}

	checkPaths := []string{
		absCand,
		filepath.Dir(absCand),
		resolved,
		filepath.Dir(resolved),
	}
	for _, g := range guards {
		for _, p := range checkPaths {
			loc, locErr := g.Locate(p)
			if locErr != nil || loc.InWorktree || loc.InGitMetadata || loc.InKodeHome {
				return "", false
			}
		}
	}
	return resolved, true
}
