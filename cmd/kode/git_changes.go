package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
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
	// patch is as `git apply` takes it. text shows the same patch: a heading
	// for each file, then its hunks.
	patch []byte
	text  string
	files []changedFile
	// cut means that the patch was too large to read to its end.
	cut bool
	// unshown counts the files that text only names.
	unshown int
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
	s := fmt.Sprintf("%d %s · +%d -%d", len(c.files), plural(len(c.files), "file", "files"), added, deleted)
	if c.unshown > 0 {
		s += fmt.Sprintf(" · %d not shown", c.unshown)
	}
	if c.cut {
		s += " · and more"
	}
	return s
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

// changesSince reads what wt holds beyond the commit base. It works on a copy
// of the index, where it can name the new files without touching what the
// user has staged; the one object git may store for that is the empty file.
func (a *app) changesSince(ctx context.Context, wt taskWorktree, base string) (gitChanges, error) {
	dir, err := os.MkdirTemp("", "kode-diff-")
	if err != nil {
		return gitChanges{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	index := filepath.Join(dir, "index")
	raw, err := config.ReadRegularFileMax(filepath.Join(wt.gitDir, "index"), maxGitIndexBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) { // a repository without a commit may have none
		return gitChanges{}, fmt.Errorf("read the git index: %w", err)
	}
	if err == nil {
		if err := os.WriteFile(index, raw, 0o600); err != nil {
			return gitChanges{}, err
		}
	}
	env := "GIT_INDEX_FILE=" + index
	listed, err := a.rawGit(ctx, wt.dir, wt.gitArgs("ls-files", "--others", "--exclude-standard", "-z"), nil, env)
	if err != nil {
		return gitChanges{}, err
	}
	// A name with a slash at its end is another repository inside this one.
	added := slices.DeleteFunc(bytes.SplitAfter(listed.Stdout, []byte{0}), func(name []byte) bool {
		return !bytes.HasSuffix(name, []byte{0}) || bytes.HasSuffix(name, []byte("/\x00"))
	})
	if len(added) > 0 {
		args := wt.gitArgs("--literal-pathspecs", "add", "--intent-to-add", "--pathspec-from-file=-", "--pathspec-file-nul")
		if _, err := a.rawGit(ctx, wt.dir, args, bytes.Join(added, nil), env); err != nil {
			return gitChanges{}, err
		}
	}
	res, err := a.rawGit(ctx, wt.dir, wt.gitArgs("diff", "--binary", "--find-renames", "--no-color", "--no-ext-diff", "--no-textconv",
		"--submodule=short", "--ignore-submodules=dirty", "--src-prefix=a/", "--dst-prefix=b/", base, "--"), nil, env)
	if err != nil {
		return gitChanges{}, err
	}
	c := readPatch(string(res.Stdout), maxShownDiffBytes)
	c.cut = res.Truncated || listed.Truncated
	return c, nil
}

// readPatch makes a patch of git readable, with at most about limit bytes of
// its lines.
func readPatch(patch string, limit int) gitChanges {
	d := diffLayout{limit: limit}
	for _, section := range splitPatch(patch) {
		d.add(readFilePatch(section))
	}
	c := d.changes()
	c.patch = []byte(patch)
	return c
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
