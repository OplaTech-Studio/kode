package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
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
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// appliedPath is the patch that was applied last from the worktree called name.
func (a *app) appliedPath(name string) string {
	return filepath.Join(a.Workspace.ProjectStateDir, "applied", name+".patch")
}

// therePath is the list beside that patch of the files whose change, or a part of it, was in the
// checkout before: of the user or of another session. That is never taken back out of it.
func (a *app) therePath(name string) string { return a.appliedPath(name) + ".there" }

func (a *app) wasThere(name string) (files []string) {
	raw, err := config.ReadRegularFileMax(a.therePath(name), procgroup.MaxOutputBytes)
	if err == nil {
		err = json.Unmarshal(raw, &files)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		a.Logger.Warn("read what was there before it was applied", zap.Error(err))
	}
	return files
}

func (a *app) forgetApplied(name string) {
	_ = os.Remove(a.appliedPath(name)) // there is one only when something was applied
	_ = os.Remove(a.therePath(name))
}

// keepApplied notes what the checkout has from a worktree, for the next time, and which files of it
// were there before.
func (a *app) keepApplied(name string, patch []byte, there []string) {
	if len(patch) == 0 {
		a.forgetApplied(name)
		return
	}
	path := a.appliedPath(name)
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		var raw []byte
		if raw, err = json.Marshal(there); err == nil { // the first, as nothing may be taken out that it would name
			err = config.AtomicWriteFile(a.therePath(name), raw, 0o600)
		}
	}
	if err == nil {
		err = config.AtomicWriteFile(path, patch, 0o600)
	}
	if err != nil {
		a.Logger.Warn("note what was applied", zap.Error(err))
	}
}

// applyPatch puts a patch into the files of the checkout, all of it or none.
func (a *app) applyPatch(ctx context.Context, patch []byte) error {
	if err := a.patchFits(ctx, patch); err != nil {
		return err
	}
	// git writes one file after the other, and stops where it cannot.
	paths, err := a.pathsOf(ctx, patch)
	if err != nil {
		return err
	}
	saved, err := saveFiles(a.WorkspaceRoot, paths)
	if err != nil {
		return fmt.Errorf("nothing was changed, because the files could not be saved first: %w", err)
	}
	if _, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"apply", "--whitespace=nowarn", "-"}, patch); err != nil {
		if backErr := saved.putBack(); backErr != nil {
			return errors.Join(err, fmt.Errorf("going back failed; the files as they were are in %s: %w", saved.dir, backErr))
		}
		return fmt.Errorf("the changes could not all be written, so the files are as they were: %w", err)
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

// fitting is what of the changes of a worktree the checkout can take, which may have others in the
// same files: what goes in, what it has of them then, as keepApplied wants it, and the files that
// somebody has to bring together. merged says that a file becomes another one than in the worktree,
// and gone names the files that will not have all of it, as the user has taken out what was applied.
// there is what keepApplied wants, too.
type fitting struct {
	gitChanges
	note       []byte
	there      []string
	open, gone []string
	merged     bool
}

// fitIndex runs git with an index and a store of its own, in which fit tries what the repository
// is to know nothing of.
type fitIndex struct {
	a             *app
	path, objects string
}

// newFitIndex makes one in scratch, which reads the objects of the repository too.
func (a *app) newFitIndex(ctx context.Context, scratch string) (x fitIndex, err error) {
	x = fitIndex{a, filepath.Join(scratch, "index"), filepath.Join(scratch, "objects")}
	common, err := a.commonGitDir(ctx)
	if err != nil {
		return x, err
	}
	info := filepath.Join(x.objects, "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return x, err
	}
	return x, os.WriteFile(filepath.Join(info, "alternates"), []byte(filepath.Join(common, "objects")+"\n"), 0o600)
}

func (x fitIndex) git(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	res, err := x.a.rawGit(ctx, x.a.Workspace.WorktreeRoot, args, stdin, "GIT_INDEX_FILE="+x.path, "GIT_OBJECT_DIRECTORY="+x.objects)
	if err == nil && res.Truncated {
		err = errors.New("there is too much of it")
	}
	return res.Stdout, err
}

// fit finds out how patch, which is all that the worktree called name has changed since the commit
// start, can go into the checkout. What the checkout has from the last time counts as the common
// past of both, so that only what the worktree did since is to come. What the user has taken out
// since is not in the checkout and stays out, but for the files of again: these come as if for the
// first time. git merges all that with what the user has changed in other places of the same file.
// Nothing in the checkout changes.
func (a *app) fit(ctx context.Context, name, start string, patch []byte, again []string) (f fitting, err error) {
	scratch, err := os.MkdirTemp("", "kode-fit-")
	if err != nil {
		return f, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	x, err := a.newFitIndex(ctx, scratch)
	if err != nil {
		return f, err
	}
	before, err := config.ReadRegularFileMax(a.appliedPath(name), procgroup.MaxOutputBytes)
	if err != nil {
		before = nil
	}
	here, err := x.checkout(ctx, before, patch)
	if err != nil {
		return f, err
	}
	index, err := os.ReadFile(x.path)
	if err != nil {
		return f, err
	}
	had, wants, there := patchOfEach(before), patchOfEach(patch), a.wasThere(name)
	for _, file := range again {
		delete(had, file)
	}
	for _, file := range there {
		if wants[file] == "" { // the worktree has gone back on it, which is nothing to the checkout
			delete(had, file)
		}
	}
	had, last, err := x.lastTime(ctx, start, had)
	if err != nil {
		return f, err
	}
	now, err := x.with(ctx, start, patch)
	if err != nil {
		return f, err
	}
	news, err := x.diff(ctx, last, now)
	if err != nil {
		return f, err
	}
	if err := os.WriteFile(x.path, index, 0o600); err != nil {
		return f, err
	}
	if f.open, err = x.merge(ctx, news); err != nil {
		return f, err
	}
	into, err := x.git(ctx, nil, "write-tree")
	if err != nil {
		return f, err
	}
	result := strings.TrimSpace(string(into))
	if f.gitChanges, err = x.changes(ctx, here, result); err != nil {
		return f, err
	}
	f.there = slices.DeleteFunc(there, func(file string) bool { return wants[file] == "" })
	if f.gone, err = x.gone(ctx, start, [3]string{last, now, here}, result, had, wants, f.open); err != nil {
		return f, err
	}
	made, written := patchOfEach(news), patchOfEach(f.patch)
	for file, section := range written {
		f.merged = f.merged || made[file] != section
	}
	for file, section := range made {
		if !sameSize(section, written[file]) && !slices.Contains(slices.Concat(f.open, again, f.there), file) {
			f.there = append(f.there, file)
		}
	}
	slices.Sort(f.there)
	for _, section := range splitPatch(string(patch)) {
		if file, _, _ := readFilePatch(section); !slices.Contains(f.open, file.path) {
			f.note = append(f.note, section...)
		}
	}
	for _, file := range f.open {
		f.note = append(f.note, had[file]...)
	}
	return f, nil
}

// sameSize reports whether two changes of a file add and remove as many lines. One that was made into
// fewer found the others there.
func sameSize(made, written string) bool {
	if made == "" || written == "" {
		return made == written
	}
	a, _, _ := readFilePatch(made)
	b, _, _ := readFilePatch(written)
	return a.added == b.added && a.deleted == b.deleted
}

// with returns the tree that from is with patch.
func (x fitIndex) with(ctx context.Context, from string, patch []byte) (string, error) {
	if _, err := x.git(ctx, nil, gitReadTree, from); err != nil {
		return "", err
	}
	if len(patch) > 0 {
		if _, err := x.git(ctx, patch, "apply", "--cached", "--whitespace=nowarn", "-"); err != nil {
			return "", err
		}
	}
	tree, err := x.git(ctx, nil, "write-tree")
	return strings.TrimSpace(string(tree)), err
}

// checkout puts the files of the checkout that the patches are about into the index, and returns
// the tree of it.
func (x fitIndex) checkout(ctx context.Context, patches ...[]byte) (string, error) {
	paths, err := x.a.pathsOf(ctx, patches...)
	if err != nil {
		return "", err
	}
	if _, err := x.git(ctx, nil, gitReadTree, "HEAD"); err != nil {
		return "", err
	}
	if _, err := x.git(ctx, []byte(strings.Join(paths, "\x00")+"\x00"), "update-index", "--add", "--remove", "-z", "--stdin"); err != nil {
		return "", err
	}
	tree, err := x.git(ctx, nil, "write-tree")
	return strings.TrimSpace(string(tree)), err
}

// lastTime returns the tree that start is with had, which was applied last: the part of each file.
// It is nothing when the worktree has begun anew somewhere else.
func (x fitIndex) lastTime(ctx context.Context, start string, had map[string]string) (_ map[string]string, tree string, err error) {
	var all strings.Builder
	for _, file := range slices.Sorted(maps.Keys(had)) {
		all.WriteString(had[file])
	}
	if tree, err = x.with(ctx, start, []byte(all.String())); err == nil {
		return had, tree, nil
	}
	tree, err = x.with(ctx, start, nil)
	return nil, tree, err
}

// gone names the files that will not have all that the worktree has of them, as the user has taken out
// what was applied last time, and those which do not fit for that reason. trees are start with what
// was applied then, start with what the worktree has now, and the checkout; result is what it becomes.
func (x fitIndex) gone(ctx context.Context, start string, trees [3]string, result string, had, now map[string]string, open []string) ([]string, error) {
	misfit := map[string]string{}
	maps.DeleteFunc(now, func(file, _ string) bool {
		if had[file] != "" && slices.Contains(open, file) {
			misfit[file] = had[file]
		}
		return had[file] == "" || misfit[file] != ""
	})
	lacks, err := x.missing(ctx, start, trees[1], result, now)
	if err != nil {
		return nil, err
	}
	old, err := x.missing(ctx, start, trees[0], trees[2], misfit)
	return append(lacks, old...), err
}

// fileIn is a file in a tree, without a mode when it is not there.
type fileIn struct {
	mode, object string
	text         []byte
}

func (x fitIndex) fileIn(ctx context.Context, tree, name string) (f fileIn, err error) {
	listed, err := x.git(ctx, nil, "--literal-pathspecs", "ls-tree", "-z", tree, "--", name)
	parts := strings.Fields(string(listed)) // mode, type and object
	if err != nil || len(parts) < 3 {
		return f, err
	}
	f.mode, f.object = parts[0], parts[2]
	f.text, err = x.git(ctx, nil, "cat-file", "blob", f.object)
	return f, err
}

// missing names the files of had, with which start is the tree last, whose change is not whole in
// the tree here: the user has taken it out, or a part of it.
func (x fitIndex) missing(ctx context.Context, start, last, here string, had map[string]string) (out []string, err error) {
	changed, err := x.git(ctx, nil, "diff", "--name-only", "--no-renames", "-z", last, here)
	if err != nil {
		return nil, err
	}
	others := strings.Split(string(changed), "\x00")
	for _, file := range slices.Sorted(maps.Keys(had)) {
		if !slices.Contains(others, file) {
			continue
		}
		old := file
		if _, from, renamed := strings.Cut(had[file], "\nrename from "); renamed {
			old, _, _ = strings.Cut(from, "\n")
		}
		var f [3]fileIn
		for i, at := range [][2]string{{start, old}, {last, file}, {here, file}} {
			if f[i], err = x.fileIn(ctx, at[0], at[1]); err != nil {
				return nil, err
			}
		}
		if !keeps(f[0], f[1], f[2]) {
			out = append(out, file)
		}
	}
	return out, nil
}

// keeps reports whether now has all that applied made of start.
func keeps(start, applied, now fileIn) bool {
	switch {
	case applied.mode == now.mode && applied.object == now.object:
		return true
	case applied.mode == "" || now.mode == "", applied.mode != start.mode && start.mode != "" && now.mode != applied.mode:
		return false
	case applied.object == start.object:
		return true
	case bytes.IndexByte(slices.Concat(start.text, applied.text, now.text), 0) >= 0:
		return applied.object == now.object
	}
	return hasAllOf(linesOfText(start.text), linesOfText(applied.text), linesOfText(now.text))
}

func linesOfText(text []byte) []string { return strings.SplitAfter(string(text), "\n") }

// takenOut names the files of before, which was applied last of a worktree made at start, whose
// change is not whole in the checkout any more.
func (a *app) takenOut(ctx context.Context, start string, before []byte) ([]string, error) {
	scratch, err := os.MkdirTemp("", "kode-fit-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	x, err := a.newFitIndex(ctx, scratch)
	if err != nil {
		return nil, err
	}
	here, err := x.checkout(ctx, before)
	if err != nil {
		return nil, err
	}
	had, last, err := x.lastTime(ctx, start, patchOfEach(before))
	if err != nil {
		return nil, err
	}
	return x.missing(ctx, start, last, here, had)
}

func (x fitIndex) diff(ctx context.Context, from, to string) ([]byte, error) {
	return x.git(ctx, nil, "diff", "--unified=3", "--binary", "--full-index", "--find-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", from, to)
}

func (x fitIndex) changes(ctx context.Context, from, to string) (gitChanges, error) {
	patch, err := x.diff(ctx, from, to)
	d := diffLayout{limit: maxShownDiffBytes}
	d.layOut(splitPatch(string(patch)))
	c := d.changes()
	c.patch = patch
	return c, err
}

// merge brings news into the files that are in the index, and returns those of which both sides
// have changed the same lines. These stay as they are.
func (x fitIndex) merge(ctx context.Context, news []byte) (open []string, err error) {
	if len(news) == 0 {
		return nil, nil
	}
	parts := []string{string(news)}
	for len(parts) > 0 {
		saved, err := os.ReadFile(x.path)
		if err != nil {
			return nil, err
		}
		part := parts[0]
		parts = parts[1:]
		if _, err = x.git(ctx, []byte(part), "apply", "--cached", "--3way", "--whitespace=nowarn", "-"); err == nil {
			continue
		}
		if each := splitPatch(part); len(each) > 1 { // most often it goes in at once
			parts = each
		} else if x.settle(ctx) == nil {
			continue
		} else {
			file, _, _ := readFilePatch(part)
			open = append(open, file.path)
		}
		if err := os.WriteFile(x.path, saved, 0o600); err != nil {
			return nil, err
		}
	}
	return open, nil
}

// settle puts into the index the version of a file that git could not merge, but which has all
// that was done to the other one: somebody has brought the two together by hand.
func (x fitIndex) settle(ctx context.Context) error {
	listed, err := x.git(ctx, nil, "ls-files", "--unmerged", "-z")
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
		text, err := x.git(ctx, nil, "cat-file", "blob", f[1])
		if err != nil {
			return err
		}
		if bytes.IndexByte(text, 0) >= 0 {
			return errors.New("it is no text")
		}
		stages[f[2]], name = version{f[0], f[1], linesOfText(text)}, path
	}
	base, ours, theirs := stages["1"], stages["2"], stages["3"]
	mode, object := ours.mode, ours.object
	if base.mode != "" && base.mode != theirs.mode {
		mode = theirs.mode
	}
	switch {
	case ours.object == "" || theirs.object == "":
		return errors.New("one of them has removed it")
	case hasAllOf(base.lines, ours.lines, theirs.lines):
		object = theirs.object
	case !hasAllOf(base.lines, theirs.lines, ours.lines):
		return errors.New("both have changed the same lines")
	}
	_, err = x.git(ctx, []byte(mode+" "+object+" 0\t"+name+"\x00"), "update-index", "-z", "--index-info")
	return err
}

// hasAllOf reports whether the lines now keep all that was made of base in was: no line that came
// is missing, and none that went is back, in whatever way it ends.
func hasAllOf(base, was, now []string) bool {
	const ends = "\r\n"
	came, went := map[int]bool{}, map[string]bool{}
	for _, p := range ui.Places(base, was) {
		for i := range p.IsCount {
			came[p.Is+i] = true
		}
		for i := range p.WasCount {
			went[strings.TrimRight(base[p.Was-1+i], ends)] = true
		}
	}
	for _, p := range ui.Places(was, now) {
		for i := range p.WasCount {
			if came[p.Was+i] {
				return false
			}
		}
		for i := range p.IsCount {
			if went[strings.TrimRight(now[p.Is-1+i], ends)] {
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
		return "", 0, fmt.Errorf("the branch of %s has all of its commits already", a.home())
	case len(left) < len(all) && slices.Equal(all[:len(left)], left):
		return all[len(left)] + ".." + head, len(left), nil
	}
	return start + ".." + head, len(all), nil
}

// pickCommits puts commits, a range, on the branch of the checkout, all of
// them or none. It needs a checkout without changes, which going back could
// lose.
func (a *app) pickCommits(ctx context.Context, commits string) error {
	if _, err := a.runGit(ctx, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		for _, state := range []string{"rebase-merge", "rebase-apply"} { // in which git switches to no branch
			if dir, err := a.runGit(ctx, gitRevParse, "--path-format=absolute", "--git-path", state); err == nil {
				if _, err := os.Stat(dir); err == nil {
					return fmt.Errorf("%s is in the middle of a rebase; finish it first, or apply the changes instead", a.home())
				}
			}
		}
		return fmt.Errorf("%s is on no branch, and commits that are on none get lost; git switch -c <name> makes one, or apply the changes instead", a.home())
	}
	status, err := a.runGit(ctx, "status", "--porcelain", "--untracked-files=no", ignoreSubmoduleFiles)
	if err != nil {
		return err
	}
	if status != "" || a.pickUnderWay(ctx) {
		return fmt.Errorf("%s has uncommitted changes; commit them first, or apply the changes instead", a.home())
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
	return fmt.Errorf("git could not put the commits on the branch of %s, which is as it was: %w", a.home(), err)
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
		return errors.New("there is a merge among the commits, which cannot be taken one by one; apply the changes instead, or merge its branch with git")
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
			return fmt.Errorf("the commits would overwrite %s, which is in %s but not in git; move it away first", ui.TermSafe(own), a.home())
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
	not := "the changes do not fit the files of " + a.home() + ", which are as they were: "
	if _, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"apply", "--whitespace=nowarn", "--check", "-"}, patch); err != nil {
		return fmt.Errorf("%s%w", not, err)
	}
	for _, section := range splitPatch(string(patch)) {
		// git finds the last line of a file, which has no newline, in the middle of one that goes on
		// by now, and would put the next line right behind it.
		_, was, _ := strings.Cut(section, "\n--- a/")
		was, _, _ = strings.Cut(was, "\n")
		if !lastLineOpen.Get().MatchString(section) {
			continue
		}
		was = filepath.FromSlash(was)
		if info, err := a.WorkspaceRoot.Lstat(was); err != nil || !info.Mode().IsRegular() {
			continue // where a link leads to has no newline
		}
		if text, err := a.WorkspaceRoot.ReadFile(was); err != nil || bytes.HasSuffix(text, []byte("\n")) {
			return errors.New(not + ui.TermSafe(was) + " goes on behind what was its last line")
		}
	}
	return nil
}

var lastLineOpen = textutil.Lazily(`\n[- ][^\n]*\n\\ No newline`)
