package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// maxGitIndexBytes bounds the copy of a worktree's index: about 600,000
	// files.
	maxGitIndexBytes = 64 << 20
	// maxShownDiffBytes is how much of a diff is laid out for reading; the
	// files after it are named without their lines.
	maxShownDiffBytes = 1 << 20
)

// gitChanges is what a worktree holds beyond a commit, new files included.
type gitChanges struct {
	// patch is as `git apply` takes it, or nil when it was too large to read to
	// its end. text shows the same changes: a heading for each file, then its
	// hunks.
	patch []byte
	text  string
	files []changedFile
	// cut means that there are more files than text names.
	cut bool
	// unshown counts the files that text only names, and unread the new files
	// that it leaves out because kode may not read them.
	unshown, unread int
	submodules      []string // with files, where kode does not let git look
}

// changedFile is a file of a patch and the line of the shown text that is its
// heading.
type changedFile struct {
	path           string
	line           int
	added, deleted int
}

// summary counts what changed, and says what of it cannot be read: "2 files ·
// +10 -3 · 1 not shown".
func (c gitChanges) summary() string {
	added, deleted := 0, 0
	for _, f := range c.files {
		added += f.added
		deleted += f.deleted
	}
	s := fmt.Sprintf("%d %s · +%d -%d", len(c.files), textutil.Plural(len(c.files), "file", "files"), added, deleted)
	if c.unshown > 0 {
		s += fmt.Sprintf(" · %d not shown", c.unshown)
	}
	if c.cut {
		s += " · and more"
	}
	return s + c.leftOut()
}

// leftOut says how many new files kode could not read, or returns "".
func (c gitChanges) leftOut() string {
	note := ""
	if c.unread > 0 {
		note = fmt.Sprintf(" · %d %s that cannot be read", c.unread, textutil.Plural(c.unread, "file", "files"))
	}
	if n := len(c.submodules); n > 0 {
		note += fmt.Sprintf(" · kode does not look into %d %s", n, textutil.Plural(n, "submodule", "submodules"))
	}
	return note
}

// checkPatch returns an error when there is no patch with all changes.
func (c gitChanges) checkPatch() error {
	if c.cut || c.patch == nil && len(c.files) > 0 {
		return errors.New("the changes are too large to apply as one patch; commit them in the worktree and take the commits")
	}
	return nil
}

// fileAt is the file whose lines line belongs to in the shown text.
func (c gitChanges) fileAt(line int) string {
	path := ""
	for _, f := range c.files {
		if f.line > line {
			break
		}
		path = f.path
	}
	return path
}

// blocks are the changes for the page of kode web, file by file.
func (c gitChanges) blocks() (out []ui.PageBlock) {
	lines := strings.Split(strings.TrimSuffix(c.text, "\n"), "\n")
	for i, f := range c.files {
		end := len(lines)
		if i+1 < len(c.files) {
			end = c.files[i+1].line - 2 // and the empty line before it
		}
		out = append(out, ui.PatchBlock(lines[f.line-1], lines[f.line:end]))
	}
	return out
}

// changesSince reads what wt holds beyond the commit base.
func (a *app) changesSince(ctx context.Context, wt taskWorktree, base string) (gitChanges, error) {
	c, err := a.patchSince(ctx, wt, base)
	if err != nil {
		return c, err
	}
	c.submodules, err = a.filledSubmodules(ctx, wt)
	return c, err
}

func (a *app) patchSince(ctx context.Context, wt taskWorktree, base string) (gitChanges, error) {
	copied, err := a.copyIndex(ctx, wt)
	if err != nil {
		return gitChanges{}, err
	}
	defer copied.drop()
	diff := func(how ...string) (procgroup.Result, error) {
		args := append([]string{"diff", "--unified=3", "--find-renames", "--no-color", "--no-ext-diff", "--no-textconv",
			"--submodule=short", ignoreSubmoduleFiles, "--src-prefix=a/", "--dst-prefix=b/"}, how...)
		return a.rawGit(ctx, wt.dir, wt.gitArgs(append(args, base, "--")...), nil, copied.env)
	}
	res, err := diff("--binary")
	if err != nil {
		return gitChanges{}, err
	}
	d := diffLayout{limit: maxShownDiffBytes}
	if !res.Truncated {
		d.layOut(splitPatch(string(res.Stdout)))
		c := d.changes()
		c.patch, c.cut, c.unread = res.Stdout, copied.cut, copied.unread
		return c, nil
	}
	// It is too large to apply. Without the data of binary files, which nobody
	// reads, there is more room for the lines of the others.
	if res, err = diff(); err != nil {
		return gitChanges{}, err
	}
	sections := splitPatch(string(res.Stdout))
	if res.Truncated {
		sections = sections[:len(sections)-1]
	}
	d.layOut(sections)
	if res, err = diff("--numstat", "-z"); err != nil {
		return gitChanges{}, err
	}
	d.nameOthers(string(res.Stdout))
	c := d.changes()
	c.cut, c.unread = copied.cut || res.Truncated, copied.unread
	return c, nil
}

// copiedIndex is a copy of the index of a worktree that names the new files as
// well.
type copiedIndex struct {
	dir, env string
	// cut means that there were too many new files to name all.
	cut bool
	// unread counts the new files that kode may not read.
	unread int
}

func (c copiedIndex) drop() { _ = os.RemoveAll(c.dir) }

// copyIndex leaves what the user has staged alone; the one object git may store
// for it is the empty file.
func (a *app) copyIndex(ctx context.Context, wt taskWorktree) (c copiedIndex, err error) {
	if c.dir, err = os.MkdirTemp("", "kode-diff-"); err != nil {
		return c, err
	}
	defer func() {
		if err != nil {
			c.drop()
		}
	}()
	index, own := filepath.Join(c.dir, "index"), filepath.Join(wt.gitDir, "index")
	c.env = "GIT_INDEX_FILE=" + index
	info, statErr := os.Stat(own)
	raw, err := config.ReadRegularFileMax(own, maxGitIndexBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) { // a repository without a commit may have none
		return c, fmt.Errorf("read the git index: %w", err)
	}
	if err == nil {
		if statErr != nil {
			return c, statErr
		}
		// Git looks into a file that changed as late as the index did, because
		// its time and size may be the same as before. So the time counts.
		if err := cmp.Or(os.WriteFile(index, raw, 0o600), os.Chtimes(index, time.Time{}, info.ModTime())); err != nil {
			return c, err
		}
	}
	listed, err := a.rawGit(ctx, wt.dir, wt.gitArgs("ls-files", "--others", "--exclude-standard", "-z"), nil, c.env)
	if err != nil {
		return c, err
	}
	c.cut = listed.Truncated
	added := slices.DeleteFunc(bytes.SplitAfter(listed.Stdout, []byte{0}), func(name []byte) bool {
		path, whole := bytes.CutSuffix(name, []byte{0})
		if !whole || bytes.HasSuffix(path, []byte("/")) { // another repository inside this one
			return true
		}
		if canRead(filepath.Join(wt.dir, string(path))) {
			return false
		}
		c.unread++
		return true
	})
	names := namesIn(bytes.Join(added, nil))
	if names = without(names, a.standIns(ctx, wt, names)); len(names) == 0 {
		return c, nil
	}
	// A split index would leave a part of the copy in the user's git directory, and with a sparse
	// checkout git would take no file outside of it.
	args := wt.gitArgs("--config-env=core.splitIndex="+gitFalseEnv, "--config-env=core.sparseCheckout="+gitFalseEnv, "--literal-pathspecs", "add", "--intent-to-add", "--pathspec-from-file=-", "--pathspec-file-nul")
	_, err = a.rawGit(ctx, wt.dir, args, []byte(strings.Join(names, "\x00")+"\x00"), c.env)
	return c, err
}

// canRead reports whether git can read the new file at path; it gives up on all
// files for one that it cannot.
func canRead(path string) bool {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// diffLayout lays the changes of files out as one text to read.
type diffLayout struct {
	limit   int // about how many bytes of hunks the text may have
	text    strings.Builder
	line    int
	files   []changedFile
	unshown int
}

func (d *diffLayout) put(lines string) {
	d.text.WriteString(lines + "\n")
	d.line += strings.Count(lines, "\n") + 1
}

// add puts a file under the others: a heading with notes, then its hunks.
func (d *diffLayout) add(f changedFile, notes []string, hunks string) {
	if hunks != "" {
		notes = append(notes, fmt.Sprintf("+%d -%d", f.added, f.deleted))
	}
	if d.line > 0 {
		d.put("")
	}
	f.line = d.line + 1
	d.files = append(d.files, f)
	d.put(strings.Join(append([]string{f.path}, notes...), " · "))
	switch {
	case hunks == "":
	case d.text.Len()+len(hunks) > d.limit:
		d.unshown++
		d.put(" (too long to show here)")
	default:
		d.put(strings.TrimSuffix(hunks, "\n"))
	}
}

// nameOthers names the files of stat that come after those of d. stat is what
// git diff --numstat -z prints for the same changes: the lines added and deleted
// and the path of each file, or, when it was renamed, an empty path and both
// names after it.
func (d *diffLayout) nameOthers(stat string) {
	fields, known := strings.Split(stat, "\x00"), len(d.files)
	for n := 0; len(fields) > 1; n++ { // what comes after the last NUL is cut off or empty
		counts := strings.SplitN(fields[0], "\t", 3)
		fields = fields[1:]
		if len(counts) < 3 {
			return
		}
		f, notes := changedFile{path: counts[2]}, []string{}
		if f.path == "" {
			if len(fields) < 3 {
				return
			}
			f.path, notes = fields[1], append(notes, "renamed from "+quoteControls(fields[0]))
			fields = fields[2:]
		}
		if n < known {
			continue
		}
		f.path = quoteControls(f.path)
		f.added, _ = strconv.Atoi(counts[0])
		f.deleted, _ = strconv.Atoi(counts[1])
		if counts[0] == "-" {
			notes = append(notes, "binary")
		} else if f.added+f.deleted > 0 {
			notes = append(notes, fmt.Sprintf("+%d -%d", f.added, f.deleted))
		}
		d.add(f, notes, "")
		d.unshown++
	}
}

// quoteControls writes a path the way git does in a patch.
func quoteControls(path string) string {
	if strings.ContainsFunc(path, unicode.IsControl) {
		return strconv.Quote(path)
	}
	return path
}

// layOut adds the files of a patch, each cut out of it by splitPatch.
func (d *diffLayout) layOut(sections []string) {
	for _, section := range sections {
		d.add(readFilePatch(section))
	}
}

func (d *diffLayout) changes() gitChanges {
	return gitChanges{text: d.text.String(), files: d.files, unshown: d.unshown}
}

const patchFileStart = "diff --git "

// splitPatch cuts a patch into the parts of its files. No line of a hunk or of
// binary data can start the way a part does.
func splitPatch(patch string) []string {
	var parts []string
	for patch != "" {
		next := strings.Index(patch, "\n"+patchFileStart)
		if next < 0 {
			return append(parts, patch)
		}
		parts = append(parts, patch[:next+1])
		patch = patch[next+1:]
	}
	return parts
}

// readFilePatch reads the part of a patch about one file: what happened to
// the file apart from its lines, and its hunks.
func readFilePatch(section string) (f changedFile, notes []string, hunks string) {
	names, header, _ := strings.Cut(strings.TrimPrefix(section, patchFileStart), "\n")
	// Both names are the same but for their first letter, unless the file was
	// renamed: "a/x b/x", or "\"a/x\" \"b/x\"" when it needs quoting.
	f.path = strings.Replace(names[(len(names)+1)/2:], "b/", "", 1)
	oldMode, binary := "", false
	for header != "" && !strings.HasPrefix(header, "@@") {
		var line string
		line, header, _ = strings.Cut(header, "\n")
		key, value, _ := strings.Cut(line, " ")
		switch {
		case strings.HasPrefix(line, "rename from "):
			notes = append(notes, "renamed from "+strings.TrimPrefix(line, "rename from "))
		case strings.HasPrefix(line, "rename to "):
			f.path = strings.TrimPrefix(line, "rename to ")
		case strings.HasPrefix(line, "new file mode "):
			notes = append(notes, "new "+fileKind(strings.TrimPrefix(line, "new file mode ")))
		case key == "deleted":
			notes = append(notes, "deleted")
		case key == "old":
			oldMode = strings.TrimPrefix(value, "mode ")
		case key == "new":
			notes = append(notes, "was "+fileKind(oldMode)+", now "+fileKind(strings.TrimPrefix(value, "mode ")))
		case line == "GIT binary patch", key == "Binary":
			binary = true
		}
	}
	if binary {
		notes = append(notes, "binary")
	}
	for line := range strings.SplitSeq(header, "\n") {
		switch {
		case strings.HasPrefix(line, "+"):
			f.added++
		case strings.HasPrefix(line, "-"):
			f.deleted++
		}
	}
	return f, notes, header
}

// fileKind words the mode git records for a file.
func fileKind(mode string) string {
	switch mode {
	case "100755":
		return "executable file"
	case "120000":
		return "symbolic link"
	case "160000":
		return "submodule"
	}
	return "file"
}
