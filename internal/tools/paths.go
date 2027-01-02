package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

const (
	kodeHomeBlockedMsg = "access to kode configuration directory (~/.kode) is blocked"
	gitByCommand       = "; a git command in bash does it"
	// PlanModeEnds says how work that plan mode refuses can go on.
	PlanModeEnds = ": say what you would do; the user ends plan mode with shift+tab"
)

// newPathGuards guards kode's home (created first so it is checked by identity
// even before kode writes to it) and, when it differs and exists, ~/.kode.
func newPathGuards(ws config.WorkspacePaths) ([]*pathguard.Guard, error) {
	if ws.HomeDir != "" {
		if err := os.MkdirAll(ws.HomeDir, 0o700); err != nil {
			return nil, fmt.Errorf("tools: create kode home: %w", err)
		}
	}
	guards, err := pathguard.NewGuards(ws.WorktreeRoot, ws.HomeDir, ws.UserHomeDir)
	if err != nil {
		return nil, fmt.Errorf("tools: %w", err)
	}
	return guards, nil
}

// addedDir is a directory the user added to the worktree. The tools name its
// files by their absolute path, and those of the worktree relative to it.
type addedDir struct {
	dir    string // canonical
	root   *os.Root
	guards []*pathguard.Guard
}

func openAddedDirs(ws config.WorkspacePaths) (added []addedDir, err error) {
	defer func() {
		if err != nil {
			for _, d := range added {
				_ = d.root.Close()
			}
		}
	}()
	for _, dir := range ws.AddedDirs {
		d, err := openAddedDir(ws, dir)
		if err != nil {
			return added, err
		}
		added = append(added, d)
	}
	return added, nil
}

func openAddedDir(ws config.WorkspacePaths, dir string) (addedDir, error) {
	guards, err := pathguard.NewGuards(dir, ws.HomeDir, ws.UserHomeDir)
	if err != nil {
		return addedDir{}, fmt.Errorf("tools: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return addedDir{}, fmt.Errorf("tools: open added directory: %w", err)
	}
	return addedDir{dir, root, guards}, nil
}

// sandboxPolicy is the policy of the model's commands and of hooks on the files
// it edits, which may write in the added directories too, and read the files
// that skills come with.
func (s *sharedFSState) sandboxPolicy(allowNetwork bool) *sandbox.Policy {
	p := sandbox.DefaultPolicy(s.ws, allowNetwork)
	p.AddedDirs = s.ws.AddedDirs
	p.ReadOnlyPaths = append(p.ReadOnlyPaths, s.defaultAuth.SkillDirs()...)
	return &p
}

// AddedRoots returns the open added directories by their canonical path. They
// are closed with the registry.
func (r *Registry) AddedRoots() map[string]*os.Root {
	roots := make(map[string]*os.Root)
	for _, d := range r.fsState.added {
		roots[d.dir] = d.root
	}
	return roots
}

// addedDirOf returns the added directory that a file name belongs to, or nil.
func (s *sharedFSState) addedDirOf(name string) *addedDir {
	for i, d := range s.added {
		if _, ok := pathguard.LexicalRel(d.dir, name); ok {
			return &s.added[i]
		}
	}
	return nil
}

// at returns the open directory that holds the file called name, and its path
// there. A name outside of every one is refused by the *os.Root it is used on.
func (s *sharedFSState) at(name string) (root *os.Root, rel string) {
	if d := s.addedDirOf(name); d != nil {
		rel, _ = pathguard.LexicalRel(d.dir, name)
		return d.root, rel
	}
	return s.wsRoot, name
}

// fromHome is p with the user's home for a ~ at its start. No shell reads the paths of
// tools, and a directory that is really called ~ is a mistake that nobody finds.
func (s *sharedFSState) fromHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~"); ok && s.ws.UserHomeDir != "" && (rest == "" || rest[0] == '/') {
		return filepath.Join(s.ws.UserHomeDir, rest)
	}
	return p
}

// outsideProject refuses to change p, and tells the way that is left.
func (s *sharedFSState) outsideProject(p string) *CallOutput {
	if rel, ok := pathguard.LexicalRel(s.ws.ProjectRoot, s.fromHome(p)); ok {
		// An agent in a worktree of its own got the path from one that works in the main checkout.
		if dir, err := s.lstat(filepath.Dir(rel)); err == nil && dir.IsDir() {
			return &CallOutput{Content: fmt.Sprintf("%s is in another checkout of this repository. You work in the worktree %s; the path there is %s", p, s.ws.WorktreeRoot, filepath.ToSlash(rel)), IsError: true}
		}
	}
	return &CallOutput{
		Content: fmt.Sprintf("%s is outside the project, and files are changed only there (%s). Make the file in the project and end your answer, in the language of the user, "+
			"with the line that puts it in its place, for them to send, such as: ! cp report.pdf ~/Documents/ , and that kode --add-dir ~/Documents lets you do it from the next start on.", p, s.ws.WorktreeRoot),
		IsError: true,
	}
}

// fileName returns the name of the file at p, which is relative to the
// worktree unless absolute. It is false for one outside the workspace. The
// cleaned path counts, since that is what *os.Root opens; a check of where it
// lands has to follow.
func (s *sharedFSState) fileName(p string) (string, bool) {
	name, ok := s.nameOf(p)
	if ok && beyondASCII(name) {
		name = s.asOnDisk(name)
	}
	return name, ok
}

// asOnDisk is name as the file is called that is there. Finder writes an accent as a letter of
// its own, and a model in one with its letter: on Linux these are two names, which nobody can
// tell apart, and a write would make a second file.
func (s *sharedFSState) asOnDisk(name string) string {
	if _, err := s.lstat(name); err == nil {
		return name
	}
	root, rel := s.at(name)
	outside := strings.TrimSuffix(name, rel) // the added directory that it lies in, if any
	found := "."
	for segment := range strings.SplitSeq(rel, string(filepath.Separator)) {
		next := filepath.Join(found, segment)
		if _, err := root.Lstat(next); err != nil {
			entries, _ := fs.ReadDir(root.FS(), filepath.ToSlash(found))
			if i := slices.IndexFunc(entries, func(e fs.DirEntry) bool { return norm.NFC.String(e.Name()) == norm.NFC.String(segment) }); i >= 0 {
				next = filepath.Join(found, entries[i].Name())
			}
		}
		found = next
	}
	return outside + found
}

// nameOf is fileName for a name as it is spelled.
func (s *sharedFSState) nameOf(p string) (string, bool) {
	p = filepath.Clean(s.fromHome(p))
	if filepath.IsLocal(p) {
		return p, true
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.ws.WorktreeRoot, p)
	}
	if rel, ok := s.worktreeRel(p); ok {
		return rel, true
	}
	if len(s.added) == 0 {
		return "", false
	}
	for _, spelled := range append([]string{p}, canonicalNames(p)...) {
		if s.addedDirOf(spelled) != nil {
			return spelled, true
		}
	}
	return "", false
}

// canonicalNames returns the absolute path p with the links above its last
// component followed, so that a link still is one, and with all of them.
func canonicalNames(p string) []string {
	return []string{filepath.Join(sandbox.CanonicalOrClean(filepath.Dir(p)), filepath.Base(p)), sandbox.CanonicalOrClean(p)}
}

func (s *sharedFSState) lstat(name string) (os.FileInfo, error) {
	root, rel := s.at(name)
	return root.Lstat(rel)
}

// isWholeDir reports whether name is the worktree or an added directory.
func (s *sharedFSState) isWholeDir(name string) bool {
	_, rel := s.at(name)
	return rel == "."
}

// locate classifies p (relative to the worktree unless absolute) by file
// identity, from the added directory it names or else the worktree: that one
// is the InWorktree of the result. It counts as kode home when any guarded
// home contains it.
func (s *sharedFSState) locate(p string) (pathguard.Location, error) {
	guards := s.guards
	if d := s.addedDirOf(p); d != nil {
		guards = d.guards
	}
	var loc pathguard.Location
	for i, g := range guards {
		l, err := g.Locate(p)
		if err != nil {
			return pathguard.Location{}, err
		}
		if i == 0 {
			loc = l
		}
		loc.InKodeHome = loc.InKodeHome || l.InKodeHome
	}
	return loc, nil
}

// inTmpDir reports whether the resolved absolute path lies in dir, which is one of
// the two parts of ~/.kode the tools may read: TmpDir (overflow logs) and
// SandboxTmpDir (what commands made in $TMPDIR).
func inTmpDir(dir, abs string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	g, err := pathguard.New(dir, "")
	if err != nil {
		return false // no tmp dir yet, so nothing can be inside it
	}
	loc, err := g.Locate(abs)
	return err == nil && loc.InWorktree
}

// checkReadable locates p and refuses it when it lands in kode home (outside the
// tmp directories), whatever its spelling or the symlinks on the way.
func (s *sharedFSState) checkReadable(p string) (pathguard.Location, *CallOutput) {
	loc, err := s.locate(p)
	if err != nil {
		return loc, &CallOutput{Content: fmt.Sprintf("%s: %v", p, err), IsError: true}
	}
	if loc.InKodeHome && !inTmpDir(s.ws.TmpDir, loc.Abs) && !inTmpDir(s.ws.SandboxTmpDir, loc.Abs) {
		return loc, &CallOutput{Content: kodeHomeBlockedMsg, IsError: true}
	}
	return loc, nil
}

// checkWritable refuses rel (relative to the worktree) when it lands in kode
// home, in the worktree's git metadata, or outside the worktree.
func (s *sharedFSState) checkWritable(rel string) *CallOutput {
	if _, err := s.locateWritable(rel); err != nil {
		return &CallOutput{Content: err.Error(), IsError: true}
	}
	return nil
}

func (s *sharedFSState) locateWritable(rel string) (pathguard.Location, error) {
	loc, err := s.locate(rel)
	switch {
	case err != nil:
		return loc, fmt.Errorf("%s: %w", rel, err)
	case loc.InKodeHome:
		return loc, errors.New("writes to ~/.kode are blocked: the user changes what is there with /config, /provider and /mcp")
	case loc.InGitMetadata || hasGitComponent(rel):
		return loc, errors.New("writes inside .git metadata are blocked" + gitByCommand)
	case !loc.InWorktree:
		return loc, fmt.Errorf("%s leads outside the project, %s", rel, s.ws.WorktreeRoot)
	}
	return loc, nil
}

// leadsTo is the absolute path of relPath with its links followed.
func (s *sharedFSState) leadsTo(relPath string) string {
	loc, err := s.locate(relPath)
	if err != nil {
		return s.trackerKeyForRel(relPath)
	}
	return loc.Abs
}

// openWritableDir opens the directory of the workspace file relPath, to change that file. The
// path was checked before, but a command left running can put a symlink in its place
// while a dialog is open: what counts is that the directory now open is the one
// a check allows, and that the file in it is no home secret unless that was asked about.
func (s *sharedFSState) openWritableDir(relPath string) (*os.Root, error) {
	relDir := filepath.Dir(relPath)
	root, below := s.at(relDir)
	dir, err := root.OpenRoot(below)
	if err != nil {
		return nil, err
	}
	loc, err := s.locateWritable(relDir)
	if err == nil && !s.isAgreed(relPath, s.leadsTo(filepath.Join(loc.Abs, filepath.Base(relPath)))) {
		err = fmt.Errorf("%s leads to private data of the user now", relPath)
	}
	if err == nil {
		opened, openedErr := dir.Stat(".")
		checked, checkedErr := os.Lstat(loc.Abs)
		if err = errors.Join(openedErr, checkedErr); err == nil && !os.SameFile(opened, checked) {
			err = fmt.Errorf("directory %s changed while it was opened", relDir)
		}
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// agreement is a yes to the change of file under the name that the call had for it. Each call that
// names a home secret asks; a call with another name does not, and gets nothing from that yes when
// a link to the secret is put in the place of its file meanwhile.
type agreement struct{ name, file string }

// isAgreed reports whether file, an absolute path without links that relPath leads to, is no home
// secret, or one that somebody let kode change by that name.
func (s *sharedFSState) isAgreed(relPath, file string) bool {
	if _, agreed := s.agreedSecrets.Load(agreement{relPath, file}); agreed {
		return true
	}
	why, refusal := s.defaultAuth.CheckHomeEdit(file)
	return why == "" && refusal == ""
}

// hasGitComponent reports a ".git" component in any letter case. Identity
// checks cover an existing .git; this also stops one being planted before git init.
func hasGitComponent(rel string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	return false
}

// worktreeRel turns an absolute path into the worktree-relative path *os.Root
// opens. Callers run the guard on the result, since that is what gets opened.
func (s *sharedFSState) worktreeRel(abs string) (string, bool) {
	clean := filepath.Clean(abs)
	if rel, ok := pathguard.LexicalRel(filepath.Clean(s.ws.WorktreeRoot), clean); ok {
		return rel, true
	}
	for _, name := range canonicalNames(clean) {
		if rel, ok := pathguard.LexicalRel(s.canonWorktree, name); ok {
			return rel, true
		}
	}
	return "", false
}

// resolvedReadDeny applies deny_paths and read deny rules to where an
// in-worktree path really lands after its symlinks, so a link "notes" to
// ".env" is refused like ".env" itself. It returns the deny reason or "".
func (s *sharedFSState) resolvedReadDeny(auth *agent.Authorizer, loc pathguard.Location) string {
	if auth == nil || !loc.InWorktree {
		return ""
	}
	rel, ok := s.fileName(loc.Abs)
	if !ok {
		return ""
	}
	if dec, reason := auth.CheckRead(filepath.ToSlash(rel)); dec == agent.DecisionDeny {
		return reason
	}
	return ""
}
