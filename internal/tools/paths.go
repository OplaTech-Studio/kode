package tools

import (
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
	g, err := pathguard.New(ws.WorktreeRoot, ws.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("tools: %w", err)
	}
	guards := []*pathguard.Guard{g}
	if ws.UserHomeDir == "" {
		return guards, nil
	}
	userKode := filepath.Join(ws.UserHomeDir, ".kode")
	if userKode == filepath.Clean(ws.HomeDir) {
		return guards, nil
	}
	if info, statErr := os.Stat(userKode); statErr == nil && info.IsDir() {
		ug, err := pathguard.New(ws.WorktreeRoot, userKode)
		if err != nil {
			return nil, fmt.Errorf("tools: %w", err)
		}
		guards = append(guards, ug)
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
	loc, err := s.locate(rel)
	switch {
	case err != nil:
		return &CallOutput{Content: fmt.Sprintf("%s: %v", rel, err), IsError: true}
	case loc.InKodeHome:
		return &CallOutput{Content: "writes to ~/.kode are blocked", IsError: true}
	case loc.InGitMetadata || hasGitComponent(rel):
		return &CallOutput{Content: "writes inside .git metadata are blocked", IsError: true}
	case !loc.InWorktree:
		return &CallOutput{Content: fmt.Sprintf("path %s is outside workspace root %s", rel, s.ws.WorktreeRoot), IsError: true}
	}
	return nil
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
	base := filepath.Clean(s.ws.WorktreeRoot)
	if !isWithinPath(clean, base) {
		clean, base = canonicalOrClean(clean), s.canonWorktree
		if !isWithinPath(clean, base) {
			return "", false
		}
	}
	rel, err := filepath.Rel(base, clean)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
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
