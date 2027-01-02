// Package pathguard decides where a path really lands: inside the worktree or
// not, inside kode's home (~/.kode) or not, inside the worktree's git metadata
// or not. It compares file identity (os.SameFile) on every existing ancestor
// instead of comparing spelling, because spelling checks miss "~/.KODE" on a
// case-insensitive APFS volume, a committed symlink "g -> .git", and paths such
// as "-/../.." that only resolve once a directory named "-" exists. It is the
// single path check shared by the file tools, the shell permission engine and
// the sandbox, so they cannot disagree.
package pathguard

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Errors returned by CheckWrite and CheckRead.
var (
	ErrOutsideWorktree = errors.New("path is outside the workspace")
	ErrKodeHome        = errors.New("access to kode configuration directory is blocked")
	ErrGitMetadata     = errors.New("writes inside .git metadata are blocked")
)

const maxSymlinkHops = 40

// Guard holds the identities of the directories that paths are checked against.
type Guard struct {
	worktree     string
	kodeHome     string
	worktreeInfo os.FileInfo
	kodeHomeInfo os.FileInfo // nil while ~/.kode does not exist yet
	gitInfo      os.FileInfo // nil when the worktree has no .git entry
}

// New builds a Guard for worktreeRoot (which must exist) and kodeHome (which
// may not exist yet; it is created lazily and then checked by identity).
func New(worktreeRoot, kodeHome string) (*Guard, error) {
	root, err := filepath.Abs(worktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("abs worktree: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("stat worktree: %w", err)
	}
	g := &Guard{worktree: root, kodeHome: kodeHome, worktreeInfo: info}
	if kodeHome != "" {
		if ki, err := os.Stat(kodeHome); err == nil {
			g.kodeHomeInfo = ki
		}
	}
	if gi, err := os.Lstat(filepath.Join(root, ".git")); err == nil {
		g.gitInfo = gi
	}
	return g, nil
}

// NewEach builds a guard with that kodeHome for every one of dirs that is set.
func NewEach(kodeHome string, dirs ...string) ([]*Guard, error) {
	var guards []*Guard
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		g, err := New(dir, kodeHome)
		if err != nil {
			return nil, err
		}
		guards = append(guards, g)
	}
	return guards, nil
}

// NewGuards builds the guards for worktreeRoot, one per kode home: kodeHome
// first, then userHome/.kode when userHome is set and that is another existing
// directory (a custom kode home leaves the default ~/.kode just as private).
// The first guard also answers worktree and git metadata questions.
func NewGuards(worktreeRoot, kodeHome, userHome string) ([]*Guard, error) {
	g, err := New(worktreeRoot, kodeHome)
	if err != nil {
		return nil, err
	}
	guards := []*Guard{g}
	if userHome == "" {
		return guards, nil
	}
	userKode := filepath.Join(userHome, ".kode")
	if userKode == filepath.Clean(kodeHome) {
		return guards, nil
	}
	if info, statErr := os.Stat(userKode); statErr == nil && info.IsDir() {
		ug, err := New(worktreeRoot, userKode)
		if err != nil {
			return nil, err
		}
		guards = append(guards, ug)
	}
	return guards, nil
}

// Location is where a path resolves after following every symlink.
type Location struct {
	Abs           string
	InWorktree    bool
	InKodeHome    bool
	InGitMetadata bool
}

// Locate resolves p (relative to the worktree unless absolute) and classifies it.
func (g *Guard) Locate(p string) (Location, error) {
	if p == "" || strings.ContainsRune(p, 0) {
		return Location{}, errors.New("invalid path")
	}
	if !filepath.IsAbs(p) {
		// No filepath.Join: it would collapse "link/.." before the link is followed.
		p = g.worktree + string(filepath.Separator) + p
	}
	abs, err := Resolve(p)
	if err != nil {
		return Location{}, err
	}
	loc := Location{Abs: abs}
	gitNamed := false
	for dir := abs; ; dir = filepath.Dir(dir) {
		// Lstat for the .git entry itself (a linked worktree's .git is a file);
		// Stat for directories, which cannot be hard-linked.
		if li, err := os.Lstat(dir); err == nil {
			if g.gitInfo != nil && os.SameFile(li, g.gitInfo) {
				loc.InGitMetadata = true
			}
		}
		if si, err := os.Stat(dir); err == nil {
			if os.SameFile(si, g.worktreeInfo) {
				loc.InWorktree = true
				loc.InGitMetadata = loc.InGitMetadata || gitNamed
			}
			// A task worktree lives in ~/.kode/projects/<repo-id>/worktrees:
			// kode home above the worktree does not make its files kode's own.
			// Kode home inside the worktree (a repository at $HOME) still counts.
			if g.kodeHomeInfo != nil && os.SameFile(si, g.kodeHomeInfo) && !loc.InWorktree {
				loc.InKodeHome = true
			}
		}
		// Identity knows only this worktree's git directory; a nested clone has
		// its own, recognised by name where the path lands. Set after the
		// worktree test above, so the root and what contains it never count.
		gitNamed = gitNamed || strings.EqualFold(filepath.Base(dir), ".git")
		if parent := filepath.Dir(dir); parent == dir {
			break
		}
	}
	if !loc.InKodeHome && g.isHardLinkIntoKodeHome(abs) {
		loc.InKodeHome = true
	}
	return loc, nil
}

// HasSecondName reports whether a file has more than one name (hard links).
func HasSecondName(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Nlink) > 1
}

const maxKodeHomeScan = 5000

// kodeHomeTmp is config.SandboxTmpRoot, the directory with the $TMPDIR of every project.
const kodeHomeTmp = "t"

// isHardLinkIntoKodeHome reports whether abs is a second name (hard link) for
// a file inside ~/.kode. Only files with more than one link are compared, so
// the scan almost never runs. Project tmp dirs (truncated logs, the sandbox's
// Go build cache) and task worktrees hold no secrets and are skipped; a ~/.kode too large or too
// unreadable to scan counts as a match, failing closed.
func (g *Guard) isHardLinkIntoKodeHome(abs string) bool {
	if g.kodeHomeInfo == nil {
		return false
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if !HasSecondName(fi) {
		return false
	}
	found, seen := false, 0
	_ = filepath.WalkDir(g.kodeHome, func(path string, d fs.DirEntry, err error) error {
		seen++
		if err != nil || seen > maxKodeHomeScan {
			found = true
			return filepath.SkipAll
		}
		if d.IsDir() {
			// Project tmp dirs and task worktrees hold no secrets, and a
			// worktree file would otherwise match itself.
			if d.Name() == "tmp" || d.Name() == "worktrees" || d.Name() == kodeHomeTmp && filepath.Dir(path) == g.kodeHome {
				return filepath.SkipDir
			}
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() && os.SameFile(info, fi) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// CheckWrite allows only paths inside the worktree that are neither in ~/.kode
// nor in the worktree's git metadata.
func (g *Guard) CheckWrite(p string) error {
	loc, err := g.Locate(p)
	switch {
	case err != nil:
		return err
	case loc.InKodeHome:
		return ErrKodeHome
	case loc.InGitMetadata:
		return ErrGitMetadata
	case !loc.InWorktree:
		return ErrOutsideWorktree
	}
	return nil
}

// CheckRead blocks ~/.kode wherever it is reached from, and reports paths
// outside the worktree so the caller can ask before reading them.
func (g *Guard) CheckRead(p string) error {
	loc, err := g.Locate(p)
	switch {
	case err != nil:
		return err
	case loc.InKodeHome:
		return ErrKodeHome
	case !loc.InWorktree:
		return ErrOutsideWorktree
	}
	return nil
}

// CheckAll runs p through guards built for the same worktree, one per kode
// home. Every guard blocks its kode home; only the first also confines p to
// the worktree and out of its git metadata. Guards are checked in order and
// the first failure is returned: the Locate error, ErrKodeHome,
// ErrGitMetadata or ErrOutsideWorktree. An empty guards slice passes.
func CheckAll(guards []*Guard, p string) error {
	for i, g := range guards {
		loc, err := g.Locate(p)
		switch {
		case err != nil:
			return err
		case loc.InKodeHome:
			return ErrKodeHome
		case i > 0:
		case loc.InGitMetadata:
			return ErrGitMetadata
		case !loc.InWorktree:
			return ErrOutsideWorktree
		}
	}
	return nil
}

// LexicalRel returns target relative to dir when target is dir itself (".")
// or lies below it, comparing the cleaned spelling of the two paths only.
// It follows no symlink and does not touch the filesystem, so it is right
// only for paths that are already canonical (EvalSymlinks, Locate) or for
// display. Never base a trust decision on it: whether a path lands in the
// worktree, in ~/.kode or in .git is answered by Guard (Locate, CheckAll).
// Both paths must be absolute, or both relative; an empty path is never
// within anything.
func LexicalRel(dir, target string) (string, bool) {
	if dir == "" || target == "" {
		return "", false
	}
	rel, err := filepath.Rel(dir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// BelowByIdentity returns what follows, in the absolute path p, the ancestor
// that is the directory dir itself, so it finds dir under any spelling: a link,
// another letter case. The rest of p is taken as written and need not exist,
// which lets p be a pattern.
func BelowByIdentity(dir os.FileInfo, p string) (string, bool) {
	if dir == nil || !filepath.IsAbs(p) {
		return "", false
	}
	for anc := filepath.Dir(filepath.Clean(p)); ; anc = filepath.Dir(anc) {
		if info, err := os.Stat(anc); err == nil && os.SameFile(info, dir) {
			return LexicalRel(anc, filepath.Clean(p))
		}
		if filepath.Dir(anc) == anc {
			return "", false
		}
	}
}

// LexicallyWithin reports whether target is dir or lies below it by spelling
// alone. It has LexicalRel's limits: never use it for a trust decision.
func LexicallyWithin(dir, target string) bool {
	_, ok := LexicalRel(dir, target)
	return ok
}

// Resolve walks abs component by component, following symlinks the way the
// kernel does, so ".." applies to the resolved parent. Components that do not
// exist yet are appended as written.
func Resolve(abs string) (string, error) {
	// Split the raw path: filepath.Clean would fold "link/.." lexically.
	parts := strings.Split(abs, string(filepath.Separator))
	cur := string(filepath.Separator)
	hops := 0
	for i := 0; i < len(parts); i++ {
		part := parts[i]
		switch part {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, part)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			cur = next
			continue
		}
		if err != nil {
			return "", fmt.Errorf("lstat %s: %w", next, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		hops++
		if hops > maxSymlinkHops {
			return "", fmt.Errorf("too many symlinks resolving %s", abs)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", fmt.Errorf("readlink %s: %w", next, err)
		}
		if !filepath.IsAbs(target) {
			target = cur + string(filepath.Separator) + target
		}
		rest := append(strings.Split(target, string(filepath.Separator)), parts[i+1:]...)
		parts, i, cur = rest, -1, string(filepath.Separator)
	}
	return cur, nil
}

// OpenDir opens the directory name inside parent, refusing a symlink
// and a directory replaced between the check and the open.
func OpenDir(parent *os.Root, name string) (*os.Root, error) {
	linfo, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return nil, fmt.Errorf("%s is not a directory (symbolic links are not followed)", name)
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if rinfo, sErr := sub.Stat("."); sErr != nil || !os.SameFile(linfo, rinfo) {
		_ = sub.Close()
		return nil, fmt.Errorf("directory %s changed while it was opened", name)
	}
	return sub, nil
}

// LiesAt reports whether opened is the file at rel below root, with no link on the way there.
// A path is judged first and opened then, and what a command left running puts in its place
// in between is opened just the same: only what this is true for is what was judged.
func LiesAt(root *os.Root, rel string, opened fs.FileInfo) bool {
	dir, err := root.OpenRoot(".")
	for err == nil {
		name, below, deeper := strings.Cut(rel, string(filepath.Separator))
		if !deeper {
			now, statErr := dir.Lstat(name)
			_ = dir.Close()
			return statErr == nil && os.SameFile(now, opened)
		}
		var next *os.Root
		next, err = OpenDir(dir, name)
		_ = dir.Close()
		dir, rel = next, below
	}
	return false
}

// HasParentStep reports whether p goes up with a ".." at any point, wherever it
// ends.
func HasParentStep(p string) bool {
	return slices.Contains(strings.Split(p, "/"), "..")
}
