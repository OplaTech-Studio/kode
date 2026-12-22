package agent

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// pathChecker answers where shell operands land, by file identity through
// pathguard. A nil checker (no worktree) rejects every path.
type pathChecker struct {
	guard    *pathguard.Guard
	root     os.FileInfo
	worktree string
	home     string
	tmp      *pathguard.Guard // project tmp dir; nil while it does not exist
}

// newPathChecker is built per evaluation so that ~/.kode, .git or the project
// tmp dir created during the session is still recognised by identity.
func newPathChecker(worktreeRoot, kodeHome, projectTmp, home string) *pathChecker {
	if worktreeRoot == "" {
		return nil
	}
	g, err := pathguard.New(worktreeRoot, kodeHome)
	if err != nil {
		return nil
	}
	root, err := os.Stat(worktreeRoot)
	if err != nil {
		return nil
	}
	c := &pathChecker{guard: g, root: root, worktree: worktreeRoot, home: home}
	if projectTmp != "" {
		if t, err := pathguard.New(projectTmp, ""); err == nil {
			c.tmp = t
		}
	}
	return c
}

// deviceFiles hold no data, so naming them never reads outside the worktree.
var deviceFiles = map[string]bool{
	"/dev/null": true, "/dev/zero": true, "/dev/random": true, "/dev/urandom": true,
	"/dev/stdin": true, "/dev/stdout": true, "/dev/stderr": true, "/dev/tty": true,
}

// outside reports whether s names a path outside the worktree and the
// project tmp dir. s counts as a path when it is absolute, starts with "~",
// contains "/", or names an existing entry of the worktree (such as "..").
// Without a worktree every such path is outside.
func (c *pathChecker) outside(s string) bool {
	if c == nil {
		return s != "" && (filepath.IsAbs(s) || strings.HasPrefix(s, "~") || strings.Contains(s, "/"))
	}
	s = c.expandTilde(s)
	switch {
	case s == "":
		return false
	case filepath.IsAbs(s):
		if deviceFiles[filepath.Clean(s)] {
			return false
		}
	case !strings.Contains(s, "/"):
		if _, err := os.Lstat(filepath.Join(c.worktree, s)); err != nil {
			return false
		}
	}
	return !c.inside(s)
}

// inside reports whether p resolves into the worktree (but not ~/.kode) or
// into the project tmp dir.
func (c *pathChecker) inside(p string) bool {
	loc, err := c.guard.Locate(p)
	if err != nil {
		return false
	}
	if loc.InWorktree && !loc.InKodeHome {
		return true
	}
	if c.tmp == nil {
		return false
	}
	t, err := c.tmp.Locate(loc.Abs)
	return err == nil && t.InWorktree
}

// expandTilde replaces a leading "~" the way the shell does. "~+" is the
// working directory; "~user" and "~-" are taken as siblings of the home
// directory, which is outside the worktree either way.
func (c *pathChecker) expandTilde(s string) string {
	if !strings.HasPrefix(s, "~") {
		return s
	}
	head, tail, _ := strings.Cut(s[1:], "/")
	dir := filepath.Join(filepath.Dir(c.home), head)
	switch head {
	case "":
		dir = c.home
	case "+":
		dir = c.worktree
	}
	if tail == "" {
		return dir
	}
	return dir + "/" + tail
}

// from returns p as the command sees it, with a leading "~" expanded.
func (c *pathChecker) from(p string) []string {
	if c == nil {
		return []string{p}
	}
	return []string{c.expandTilde(p)}
}

// landsAt is the absolute path p resolves to, or p when it does not resolve.
func (c *pathChecker) landsAt(p string) string {
	if c == nil {
		return p
	}
	loc, err := c.guard.Locate(p)
	if err != nil {
		return p
	}
	return loc.Abs
}

// globEscape keeps the worktree's own name from being read as a pattern.
var globEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// glob returns the files pattern matches; ok is false when there are more than
// maxGlobMatches or when zsh would match more than Go does ("**").
func (c *pathChecker) glob(pattern string) (matches []string, ok bool) {
	if c != nil && !filepath.IsAbs(pattern) {
		pattern = globEscape.Replace(c.worktree) + "/" + pattern
	}
	matches, err := filepath.Glob(pattern)
	return matches, err == nil && len(matches) <= maxGlobMatches && !strings.Contains(pattern, "**")
}

// readable reports whether p lies inside the worktree and outside ~/.kode.
func (c *pathChecker) readable(p string) bool {
	return c != nil && c.guard.CheckRead(p) == nil
}

// writable also keeps p out of the worktree's git metadata. Besides identity,
// any component spelled ".git" in any case counts, which covers a .git that
// does not exist yet.
func (c *pathChecker) writable(p string) bool {
	if c == nil || c.guard.CheckWrite(p) != nil {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// isRoot reports whether p resolves to the worktree root itself.
func (c *pathChecker) isRoot(p string) bool {
	if c == nil {
		return false
	}
	loc, err := c.guard.Locate(p)
	if err != nil {
		return false
	}
	info, err := os.Stat(loc.Abs)
	return err == nil && os.SameFile(info, c.root)
}

func (c *pathChecker) allReadable(paths []string) bool {
	for _, p := range paths {
		if !c.readable(p) {
			return false
		}
	}
	return true
}
