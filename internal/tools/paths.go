package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

const kodeHomeBlockedMsg = "access to kode configuration directory (~/.kode) is blocked"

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

// locate classifies p (relative to the worktree unless absolute) by file
// identity, counting it as kode home when any guarded home contains it.
func (s *sharedFSState) locate(p string) (pathguard.Location, error) {
	var loc pathguard.Location
	for i, g := range s.guards {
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

// inTmpDir reports whether the resolved absolute path lies in the tool tmp
// directory, the one part of ~/.kode the tools may read (overflow logs).
func (s *sharedFSState) inTmpDir(abs string) bool {
	if strings.TrimSpace(s.ws.TmpDir) == "" {
		return false
	}
	g, err := pathguard.New(s.ws.TmpDir, "")
	if err != nil {
		return false // no tmp dir yet, so nothing can be inside it
	}
	loc, err := g.Locate(abs)
	return err == nil && loc.InWorktree
}

// checkReadable locates p and refuses it when it lands in kode home (outside the
// tmp directory), whatever its spelling or the symlinks on the way.
func (s *sharedFSState) checkReadable(p string) (pathguard.Location, *CallOutput) {
	loc, err := s.locate(p)
	if err != nil {
		return loc, &CallOutput{Content: fmt.Sprintf("%s: %v", p, err), IsError: true}
	}
	if loc.InKodeHome && !s.inTmpDir(loc.Abs) {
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
		return loc, errors.New("writes to ~/.kode are blocked")
	case loc.InGitMetadata || hasGitComponent(rel):
		return loc, errors.New("writes inside .git metadata are blocked")
	case !loc.InWorktree:
		return loc, fmt.Errorf("path %s is outside workspace root %s", rel, s.ws.WorktreeRoot)
	}
	return loc, nil
}

// openWritableDir opens a workspace directory to change a file in it. The path
// was checked before, but a command left running can put a symlink in its place
// while a dialog is open: what counts is that the directory now open is the one
// a check allows.
func (s *sharedFSState) openWritableDir(relDir string) (*os.Root, error) {
	dir, err := s.wsRoot.OpenRoot(relDir)
	if err != nil {
		return nil, err
	}
	loc, err := s.locateWritable(relDir)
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
	return pathguard.LexicalRel(s.canonWorktree, canonicalOrClean(clean))
}

// resolvedReadDeny applies deny_paths and read deny rules to where an
// in-worktree path really lands after its symlinks, so a link "notes" to
// ".env" is refused like ".env" itself. It returns the deny reason or "".
func (s *sharedFSState) resolvedReadDeny(auth *agent.Authorizer, loc pathguard.Location) string {
	if auth == nil || !loc.InWorktree {
		return ""
	}
	rel, ok := s.worktreeRel(loc.Abs)
	if !ok {
		return ""
	}
	if dec, reason := auth.CheckRead(filepath.ToSlash(rel)); dec == agent.DecisionDeny {
		return reason
	}
	return ""
}
