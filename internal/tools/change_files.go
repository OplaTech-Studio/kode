package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// FileChange replaces the content of an existing workspace file. New was made
// from Old, so it is written only while the file still holds Old.
type FileChange struct{ Path, Old, New string }

type fileChange struct {
	FileChange
	changeTarget
	perm os.FileMode
}

// ChangeFiles makes the changes that a program worked out for one call of the
// tool op, all or none of them. They go through what an edit_file goes through:
// permissions, one approval for all of them, the write locks, checkpoints and
// post-edit hooks. named is the file the call was about; the agent must have
// read it as it is now, since that is where its line numbers come from.
func (r *Registry) ChangeFiles(ctx context.Context, op, named string, changes []FileChange) (CallOutput, error) {
	s := r.fsState
	ac := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker)
	refuse := func(format string, args ...any) (CallOutput, error) {
		return CallOutput{Content: op + ": " + fmt.Sprintf(format, args...), IsError: true}, nil
	}

	about, denied := s.resolveChange(ctx, ac, named)
	if denied != nil {
		return *denied, nil
	}
	content, _, _, denied := s.readUnderPathLock(about.relPath, about.trackerKey)
	if denied != nil {
		return *denied, nil
	}
	if !ac.ReadTracker.Matches(about.trackerKey, sha256Bytes(content)) {
		return CallOutput{Content: staleReadMessage(op, about.relPath, ac.ReadTracker, about.trackerKey), IsError: true}, nil
	}

	var files []*fileChange
	var keys []string
	ask := false
	for _, c := range changes {
		target, denied := s.resolveChange(ctx, ac, c.Path)
		if denied != nil {
			return *denied, nil
		}
		if reason := s.hiddenFrom(ac, target.relPath); reason != "" {
			return refuse("it would change %s: %s", filepath.ToSlash(target.relPath), reason)
		}
		if slices.Contains(keys, target.trackerKey) {
			return refuse("it would change %s twice", filepath.ToSlash(target.relPath))
		}
		files, keys, ask = append(files, &fileChange{FileChange: c, changeTarget: target}), append(keys, target.trackerKey), ask || target.ask
	}
	if len(files) == 0 {
		return refuse("there is nothing to change")
	}
	if ask {
		req := ui.EditPrompt{Operation: op, Path: files[0].relPath, OldContent: files[0].Old, NewContent: files[0].New}
		for _, f := range files[1:] {
			req.Also = append(req.Also, ui.FileDiff{Path: filepath.ToSlash(f.relPath), OldContent: f.Old, NewContent: f.New})
		}
		denied, err := s.promptEditApproval(ctx, ac, req)
		if err != nil {
			return CallOutput{}, err
		}
		if denied != nil {
			return *denied, nil
		}
	}

	parts, err := s.commitChanges(ctx, ac, op, about.trackerKey, files, keys)
	if err != nil || parts.IsError {
		return parts, err
	}
	if s.postEditDiagnostics != nil {
		// The locks are free again: a slow language server holds up no write.
		if now, _, exists, denied := s.readUnderPathLock(about.relPath, about.trackerKey); denied == nil && exists {
			if text, _ := runDiagnosticsNotice(ctx, s.postEditDiagnostics, filepath.ToSlash(about.relPath), string(now)); text != "" {
				parts.Content += "\n" + text
			}
		}
	}
	return parts, nil
}

// commitChanges writes files under the locks of keys and says what changed.
func (s *sharedFSState) commitChanges(ctx context.Context, ac AgentContext, op, namedKey string, files []*fileChange, keys []string) (CallOutput, error) {
	unlock, err := s.lockForChange(ctx, keys...)
	if err != nil {
		return CallOutput{}, err
	}
	defer unlock()

	for _, f := range files {
		disk, perm, _, denied := s.readForWrite(f.relPath)
		if denied != nil {
			return *denied, nil
		}
		if string(disk) != f.Old {
			return CallOutput{Content: fmt.Sprintf("%s: %s changed meanwhile, so nothing was written; try again", op, filepath.ToSlash(f.relPath)), IsError: true}, nil
		}
		f.perm = perm
	}
	if err := s.putAll(files); err != nil {
		return CallOutput{Content: op + ": " + err.Error(), IsError: true}, nil
	}

	lines := []string{fmt.Sprintf("updated %d %s:", len(files), textutil.Plural(len(files), "file", "files"))}
	var shown string
	var changed []ui.FileDiff
	var interrupted error
	for _, f := range files {
		s.checkpoints.recordPostWrite(f.relPath, []byte(f.New))
		ac.changedFile(f.relPath)
		outcome, after, err := s.runPostEdit(ctx, f.relPath, []byte(f.Old), f.New)
		if err != nil {
			interrupted = err
			continue
		}
		changed = append(changed, ui.FileDiff{Path: filepath.ToSlash(f.relPath), OldContent: f.Old, NewContent: after})
		line := fmt.Sprintf("%s (%s)", filepath.ToSlash(f.relPath), formatLineDelta(f.Old, after))
		if after != f.New {
			line += ", reformatted by " + outcome.label()
		}
		lines = append(append(lines, line), outcome.notices...)
		if f.trackerKey == namedKey {
			ac.ReadTracker.record(f.trackerKey, []byte(after), false)
			shown = extractReformattedRegion(f.Old, after)
		} else {
			// The agent has not seen the new content of the others.
			ac.ReadTracker.Forget(f.trackerKey)
		}
	}
	if interrupted != nil {
		return CallOutput{}, interrupted
	}
	if shown != "" {
		lines = append(lines, "updated region of the file you named:", shown)
	}
	return CallOutput{Content: strings.Join(lines, "\n"), Summary: fmt.Sprintf("%d %s updated", len(files), textutil.Plural(len(files), "file", "files")), Changes: changed}, nil
}

// putAll writes every file or, when one cannot be written, puts back those
// before it.
func (s *sharedFSState) putAll(files []*fileChange) error {
	var undo []func()
	for i, f := range files {
		undo = append(undo, s.checkpoints.recordPreWrite(f.relPath, []byte(f.Old), f.perm, true))
		err := s.putFile(f.relPath, []byte(f.New), f.perm)
		if err == nil {
			continue
		}
		err = fmt.Errorf("%s: %w; nothing was changed", filepath.ToSlash(f.relPath), err)
		for _, done := range files[:i] {
			if backErr := s.putFile(done.relPath, []byte(done.Old), done.perm); backErr != nil {
				err = errors.Join(err, fmt.Errorf("except %s, which could not be put back: %w", filepath.ToSlash(done.relPath), backErr))
			}
		}
		for _, u := range undo {
			if u != nil {
				u()
			}
		}
		return err
	}
	return nil
}
