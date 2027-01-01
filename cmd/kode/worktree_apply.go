package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// errMisfit is why the checkout, which is as it was, did not take a patch in one piece.
type errMisfit struct{ error }

func (e errMisfit) Unwrap() error { return e.error }

// errAppliedBefore is returned for changes that the checkout has already from the last time.
var errAppliedBefore = errors.New("the checkout has all of its changes already, from when they were applied before")

// appliedPath is the patch that was applied last from the worktree called name.
func (a *app) appliedPath(name string) string {
	return filepath.Join(a.Workspace.ProjectStateDir, "applied", name+".patch")
}

// applyAll puts patch, which is all that the worktree called name has changed, into the files of
// the checkout. A session goes on after its changes were applied, and its next patch has the first
// ones once more: what the checkout has from the last time then makes room for it, which again says.
func (a *app) applyAll(ctx context.Context, name string, patch []byte) (again bool, err error) {
	path := a.appliedPath(name)
	unlock, err := config.LockFile(filepath.Dir(path)) // nobody else applies anything now
	if err != nil {
		return false, err
	}
	defer unlock()
	before, err := config.ReadRegularFileMax(path, procgroup.MaxOutputBytes)
	if err == nil && len(before) > 0 {
		_, err = a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"apply", "--whitespace=nowarn", "--check", "--reverse", "-"}, before)
		again = err == nil
	}
	switch {
	case again && bytes.Equal(before, patch):
		return true, errAppliedBefore
	case !again: // it was never applied, or the user has taken it back or worked on it
		before = nil
	}
	if err := a.replacePatch(ctx, before, patch); err != nil {
		return again, err
	}
	a.keepApplied(name, patch)
	return again, nil
}

// keepApplied notes what the checkout has from a worktree, for the next time.
func (a *app) keepApplied(name string, patch []byte) {
	path := a.appliedPath(name)
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = config.AtomicWriteFile(path, patch, 0o600)
	}
	if err != nil {
		a.Logger.Warn("note what was applied", zap.Error(err))
	}
}

// applyPatch puts a patch into the files of the checkout, all of it or none.
func (a *app) applyPatch(ctx context.Context, patch []byte) error {
	return a.replacePatch(ctx, nil, patch)
}

// replacePatch takes the patch old, nil for none, out of the files of the checkout and puts patch
// into them, all of it or none.
func (a *app) replacePatch(ctx context.Context, old, patch []byte) error {
	git := func(patch []byte, args ...string) error {
		_, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, append(append([]string{"apply", "--whitespace=nowarn"}, args...), "-"), patch)
		return err
	}
	write := func() error {
		if len(old) > 0 {
			if err := git(old, "--reverse"); err != nil {
				return err
			}
		}
		return git(patch)
	}
	if len(old) == 0 { // else it cannot fit before old is out
		if err := a.patchFits(ctx, patch); err != nil {
			return err
		}
	}
	// git writes one file after the other, and stops where it cannot.
	paths, err := a.pathsOf(ctx, old, patch)
	if err != nil {
		return err
	}
	saved, err := saveFiles(a.WorkspaceRoot, paths)
	if err != nil {
		return fmt.Errorf("nothing was changed, because the files could not be saved first: %w", err)
	}
	if err := write(); err != nil {
		if backErr := saved.putBack(); backErr != nil {
			return errors.Join(err, fmt.Errorf("going back failed; the files as they were are in %s: %w", saved.dir, backErr))
		}
		return errMisfit{fmt.Errorf("the changes could not all be written, so the files are as they were: %w", err)}
	}
	saved.drop()
	return nil
}

// pathsOf are the files that patches are about, with the old names of those that they rename.
func (a *app) pathsOf(ctx context.Context, patches ...[]byte) (paths []string, err error) {
	for _, p := range patches {
		for _, args := range [][]string{{"--numstat", "-z"}, {"--numstat", "-z", "--reverse"}} { // the new names, and the old ones
			if len(p) == 0 {
				continue
			}
			listed, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, slices.Concat([]string{"apply"}, args, []string{"-"}), p)
			if err != nil {
				return nil, err
			}
			for file := range bytes.SplitSeq(listed.Stdout, []byte{0}) {
				if parts := bytes.SplitN(file, []byte{'\t'}, 3); len(parts) == 3 {
					paths = append(paths, string(parts[2]))
				}
			}
		}
	}
	return paths, nil
}

// fitting is what of the changes of a worktree the checkout can take, which has others in the
// same files: what goes in, what it has of them then, as keepApplied wants it, and the files
// that somebody has to bring together.
type fitting struct {
	gitChanges
	note []byte
	open []string
}

// fit finds out file by file how patch, which is all that the worktree called name has changed,
// can go into the checkout. git merges what both have changed in different places. It works in an
// index of its own, and nothing in the checkout changes.
func (a *app) fit(ctx context.Context, name string, patch []byte) (f fitting, err error) {
	scratch, err := os.MkdirTemp("", "kode-fit-")
	if err != nil {
		return f, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	index := filepath.Join(scratch, "index")
	git := func(stdin []byte, args ...string) ([]byte, error) {
		res, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, args, stdin, "GIT_INDEX_FILE="+index)
		if err == nil && res.Truncated {
			err = errors.New("there is too much of it")
		}
		return res.Stdout, err
	}
	before, err := config.ReadRegularFileMax(a.appliedPath(name), procgroup.MaxOutputBytes)
	if err != nil {
		before = nil
	}
	paths, err := a.pathsOf(ctx, before, patch)
	if err != nil {
		return f, err
	}
	if _, err := git(nil, gitReadTree, "HEAD"); err != nil {
		return f, err
	}
	if _, err := git([]byte(strings.Join(paths, "\x00")+"\x00"), "update-index", "--add", "--remove", "-z", "--stdin"); err != nil {
		return f, err
	}
	was, err := git(nil, "write-tree")
	if err != nil {
		return f, err
	}
	had := patchOfEach(before)
	for _, section := range splitPatch(string(patch)) {
		saved, err := os.ReadFile(index)
		if err != nil {
			return f, err
		}
		file, _, _ := readFilePatch(section)
		taken := had[file.path]
		if taken != "" { // it makes room for what the file is now, as in applyAll
			_, _ = git([]byte(taken), "apply", "--cached", "--reverse", "-")
		}
		if _, err = git([]byte(section), "apply", "--cached", "--3way", "--whitespace=nowarn", "-"); err != nil {
			err = settle(git)
		}
		if err == nil {
			f.note = append(f.note, section...)
			continue
		}
		f.open, f.note = append(f.open, file.path), append(f.note, taken...)
		if err := os.WriteFile(index, saved, 0o600); err != nil {
			return f, err
		}
	}
	into, err := git(nil, "diff", "--cached", "--binary", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", strings.TrimSpace(string(was)))
	if err != nil {
		return f, err
	}
	d := diffLayout{limit: maxShownDiffBytes}
	d.layOut(splitPatch(string(into)))
	f.gitChanges = d.changes()
	f.patch = into
	return f, nil
}

// settle puts into the index the version of a file that git could not merge, but which has all
// that was done to the other one: somebody has brought the two together by hand.
func settle(git func(stdin []byte, args ...string) ([]byte, error)) error {
	listed, err := git(nil, "ls-files", "--unmerged", "-z")
	if err != nil {
		return err
	}
	type version struct {
		mode, object string
		lines        []string
	}
	stages, name := map[string]version{}, ""
	for line := range strings.SplitSeq(strings.TrimSuffix(string(listed), "\x00"), "\x00") {
		meta, path, _ := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if len(f) != 3 {
			return errors.New("git does not say what it could not merge")
		}
		text, err := git(nil, "cat-file", "blob", f[1])
		if err != nil {
			return err
		}
		if bytes.IndexByte(text, 0) >= 0 {
			return errors.New("it is no text")
		}
		stages[f[2]], name = version{f[0], f[1], strings.SplitAfter(string(text), "\n")}, path
	}
	base, ours, theirs := stages["1"], stages["2"], stages["3"]
	object := ours.object
	switch {
	case ours.object == "" || theirs.object == "":
		return errors.New("one of them has removed it")
	case hasAllOf(base.lines, ours.lines, theirs.lines):
		object = theirs.object
	case !hasAllOf(base.lines, theirs.lines, ours.lines):
		return errors.New("both have changed the same lines")
	}
	_, err = git([]byte(ours.mode+" "+object+" 0\t"+name+"\x00"), "update-index", "-z", "--index-info")
	return err
}

// hasAllOf reports whether the lines now keep all that was made of base in was: no line that came
// is missing, and none that went is back.
func hasAllOf(base, was, now []string) bool {
	came, went := map[int]bool{}, map[string]bool{}
	for _, p := range ui.Places(base, was) {
		for i := range p.IsCount {
			came[p.Is+i] = true
		}
		for i := range p.WasCount {
			went[base[p.Was-1+i]] = true
		}
	}
	for _, p := range ui.Places(was, now) {
		for i := range p.WasCount {
			if came[p.Was+i] {
				return false
			}
		}
		for i := range p.IsCount {
			if went[now[p.Is-1+i]] {
				return false
			}
		}
	}
	return true
}

// savedFiles are copies of files, in a directory next to them, from which they
// can be put back.
type savedFiles struct {
	root  *os.Root
	dir   string
	files []savedFile
	// newDirs are the directories that the files needed and that were not there.
	newDirs []string
}

type savedFile struct {
	path, copy string
	info       fs.FileInfo // nil when there was no file
}

func saveFiles(root *os.Root, paths []string) (*savedFiles, error) {
	s := &savedFiles{root: root, dir: ".kode-undo-" + rand.Text()}
	if err := root.Mkdir(s.dir, 0o700); err != nil {
		return nil, err
	}
	slices.Sort(paths)
	for i, p := range slices.Compact(paths) {
		f := savedFile{path: p, copy: path.Join(s.dir, strconv.Itoa(i))}
		var err error
		if f.info, err = root.Lstat(p); err != nil {
			f.info = nil
			s.noteNewDirs(p)
		} else if err := s.save(f); err != nil {
			s.drop()
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		s.files = append(s.files, f)
	}
	return s, nil
}

func (s *savedFiles) noteNewDirs(p string) {
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		if _, err := s.root.Lstat(dir); err == nil {
			return
		}
		s.newDirs = append(s.newDirs, dir)
	}
}

// save copies what is at f.path. Git replaces files and links only, so
// anything else stays where it is.
// ponytail: extended attributes, ACLs and the modes of directories are not kept.
func (s *savedFiles) save(f savedFile) error {
	if f.info.Mode().Type() == fs.ModeSymlink {
		target, err := s.root.Readlink(f.path)
		if err != nil {
			return err
		}
		return s.root.Symlink(target, f.copy)
	}
	if !f.info.Mode().IsRegular() {
		return nil
	}
	from, err := s.root.Open(f.path)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	to, err := s.root.OpenFile(f.copy, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	return cmp.Or(err, to.Chmod(f.info.Mode().Perm()), to.Close(), s.root.Chtimes(f.copy, time.Time{}, f.info.ModTime()))
}

// putBack undoes what was done to the files since. Should it fail, the copies
// that are still needed stay.
func (s *savedFiles) putBack() error {
	var errs []error
	for _, f := range s.files {
		if f.info != nil {
			continue
		}
		if now, err := s.root.Lstat(f.path); err == nil && !now.IsDir() {
			errs = append(errs, s.root.Remove(f.path))
		}
	}
	slices.SortFunc(s.newDirs, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, dir := range s.newDirs {
		_ = s.root.Remove(dir) // unless it was not made, or someone else uses it
	}
	for _, f := range s.files {
		if f.info == nil || f.info.IsDir() {
			continue
		}
		now, err := s.root.Lstat(f.path)
		if err == nil && os.SameFile(now, f.info) && now.ModTime().Equal(f.info.ModTime()) {
			continue
		}
		if err == nil && now.IsDir() {
			_ = s.root.Remove(f.path) // git put one where the file was
		}
		errs = append(errs, cmp.Or(s.root.MkdirAll(path.Dir(f.path), 0o755), s.root.Rename(f.copy, f.path)))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.drop()
	return nil
}

func (s *savedFiles) drop() { _ = s.root.RemoveAll(s.dir) }

// notTaken is the range of the commits up to head that the branch of the checkout does not have
// yet, not as a copy either, and how many they are. When they do not simply follow those that it
// has, it is all from start on.
func (a *app) notTaken(ctx context.Context, start, head string) (commits string, n int, err error) {
	list := func(args ...string) ([]string, error) {
		out, err := a.runGit(ctx, append([]string{"rev-list"}, args...)...)
		return strings.Fields(out), err
	}
	all, err := list(start + ".." + head)
	if err != nil {
		return "", 0, err
	}
	left, err := list("--right-only", "--cherry-pick", "HEAD..."+head, "^"+start)
	if err != nil {
		return "", 0, err
	}
	switch {
	case len(all) > 0 && len(left) == 0:
		return "", 0, errors.New("the branch of the checkout has all of its commits already")
	case len(left) < len(all) && slices.Equal(all[:len(left)], left):
		return all[len(left)] + ".." + head, len(left), nil
	}
	return start + ".." + head, len(all), nil
}

// pickCommits puts commits, a range, on the branch of the checkout, all of
// them or none. It needs a checkout without changes, which going back could
// lose.
func (a *app) pickCommits(ctx context.Context, commits string) error {
	status, err := a.runGit(ctx, "status", "--porcelain", "--untracked-files=no", ignoreSubmoduleFiles)
	if err != nil {
		return err
	}
	if status != "" || a.pickUnderWay(ctx) {
		return errors.New("the checkout has uncommitted changes; commit them first, or apply the worktree instead")
	}
	was, err := a.runGit(ctx, gitRevParse, "HEAD")
	if err != nil {
		return err
	}
	if err := a.nothingInTheWay(ctx, commits); err != nil {
		return err
	}
	if _, err = a.runGit(ctx, "cherry-pick", "--ff", commits); err == nil {
		return nil
	}
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), worktreeCleanupTimeout)
	defer cancel()
	// It fails when git gave up before the pick began. What it had picked until
	// then is on the branch all the same.
	_, _ = a.runGit(stop, "cherry-pick", "--abort")
	now, backErr := a.runGit(stop, gitRevParse, "HEAD")
	if backErr == nil && now != was {
		_, backErr = a.runGit(stop, "reset", "--keep", was)
	}
	if backErr != nil {
		return errors.Join(err, fmt.Errorf("going back failed; the branch was at %s: %w", was, backErr))
	}
	return fmt.Errorf("the commits do not fit the checkout's branch, which is as it was: %w", err)
}

// pickUnderWay reports a cherry-pick in the checkout that is not finished.
func (a *app) pickUnderWay(ctx context.Context) bool {
	_, err := a.runGit(ctx, gitRevParse, "--quiet", "--verify", "CHERRY_PICK_HEAD")
	return err == nil
}

// nothingInTheWay returns an error when git cannot pick commits, or when it
// would overwrite a file that is in the checkout but not in git. It refuses to
// do that only for files that it does not ignore.
func (a *app) nothingInTheWay(ctx context.Context, commits string) error {
	merges, err := a.runGit(ctx, "rev-list", "--merges", "--count", commits)
	if err != nil {
		return err
	}
	if merges != "0" {
		return errors.New("there is a merge among the commits, which cannot be taken one by one; apply the worktree instead, or merge its branch with git")
	}
	list, err := a.runGit(ctx, "rev-list", commits)
	if err != nil {
		return err
	}
	touched, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"diff-tree", "--stdin", "--root", "-r", "-z", "--name-only", "--no-commit-id", "--no-renames", "--diff-filter=d"}, []byte(list+"\n"))
	if err != nil {
		return err
	}
	tracked, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"ls-files", "-z"}, nil)
	if err != nil {
		return err
	}
	if touched.Truncated || tracked.Truncated {
		return errors.New("the repository has too many files to check that none of yours is overwritten; merge the branch with git")
	}
	known := map[string]bool{}
	for name := range bytes.SplitSeq(tracked.Stdout, []byte{0}) {
		known[string(name)] = true
	}
	for name := range bytes.SplitSeq(touched.Stdout, []byte{0}) {
		if own := a.untrackedAt(string(name), known); own != "" {
			return fmt.Errorf("the commits would overwrite %s, which is in the checkout but not in git; move it away first", ui.TermSafe(own))
		}
	}
	return nil
}

// untrackedAt returns what a file written to name would replace, unless git
// tracks it: what is there, or a file where it needs a directory.
func (a *app) untrackedAt(name string, tracked map[string]bool) string {
	for p := name; p != "." && p != ""; p = path.Dir(p) {
		info, err := a.WorkspaceRoot.Lstat(filepath.FromSlash(p))
		if err != nil {
			continue
		}
		if tracked[p] || p != name && info.IsDir() {
			return ""
		}
		return p
	}
	return ""
}

// patchFits says why the checkout cannot take patch.
func (a *app) patchFits(ctx context.Context, patch []byte) error {
	if _, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"apply", "--whitespace=nowarn", "--check", "-"}, patch); err != nil {
		return errMisfit{fmt.Errorf("the changes do not fit the files of the checkout, which are as they were: %w", err)}
	}
	return nil
}
