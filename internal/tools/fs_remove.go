package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	deleteFileName = "delete_file"
	moveFileName   = "move_file"
)

type removeFileArgs struct {
	Path    string `json:"path"`
	NewPath string `json:"new_path"`
}

// removeFileTool is delete_file or, when it puts the file somewhere else,
// move_file. Both leave a checkpoint, so /rewind brings the file back.
type removeFileTool struct {
	state *sharedFSState
	name  string
}

func newDeleteFileTool(st *sharedFSState) Tool { return &removeFileTool{st, deleteFileName} }
func newMoveFileTool(st *sharedFSState) Tool   { return &removeFileTool{st, moveFileName} }

func (t *removeFileTool) Spec() llm.ToolSpec {
	if t.name == moveFileName {
		return llm.ToolSpec{
			Name:        t.name,
			Description: "Move or rename one workspace file. new_path must not exist yet.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"new_path":{"type":"string"}},"required":["path","new_path"]}`),
		}
	}
	return llm.ToolSpec{
		Name:        t.name,
		Description: "Delete one workspace file.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
	}
}

func (t *removeFileTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a removeFileArgs
	_ = json.Unmarshal(raw, &a)
	label := t.name + " " + strings.TrimSpace(a.Path)
	if t.name == moveFileName {
		label += " -> " + strings.TrimSpace(a.NewPath)
	}
	return RiskEditFile, label
}

// removal is a checked delete_file or move_file call; to is empty for a delete.
type removal struct {
	op       string
	from, to changeTarget
}

// resolveRemoval applies the rules for a change to every path of the call, and
// the rules for a read to the file that goes away: moved, a file deny_paths
// hides would be readable under its new name.
func (s *sharedFSState) resolveRemoval(ctx context.Context, ac AgentContext, op string, raw json.RawMessage) (rm removal, denied *CallOutput) {
	args, denied := DecodeToolArgs[removeFileArgs](raw, op)
	if denied != nil {
		return rm, denied
	}
	rm.op = op
	if rm.from, denied = s.resolveChange(ctx, ac, args.Path); denied != nil {
		return rm, denied
	}
	if reason := s.readDenied(ac, rm.from.relPath); reason != "" {
		return rm, &CallOutput{Content: op + ": " + reason, IsError: true}
	}
	if op == moveFileName {
		rm.to, denied = s.resolveChange(ctx, ac, args.NewPath)
	}
	return rm, denied
}

// hiddenFrom returns why the agent may not see a workspace file without asking, or "".
func (s *sharedFSState) hiddenFrom(ac AgentContext, relPath string) string {
	if ac.Authorizer.HomeSecret(relPath) {
		return "the user is asked before it is read"
	}
	return s.readDenied(ac, relPath)
}

// readDenied returns why the agent may never read a workspace file, or "".
func (s *sharedFSState) readDenied(ac AgentContext, relPath string) string {
	if ac.Authorizer == nil {
		return ""
	}
	if dec, reason := ac.Authorizer.CheckRead(filepath.ToSlash(relPath)); dec == agent.DecisionDeny {
		return reason
	}
	loc, err := s.locate(relPath)
	if err != nil {
		return err.Error()
	}
	return s.resolvedReadDeny(ac.Authorizer, loc)
}

// Deny implements Denier.
func (t *removeFileTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	_, denied := t.state.resolveRemoval(ctx, ac, t.name, raw)
	return denied
}

func (t *removeFileTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	s := t.state
	ac := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker)
	rm, denied := s.resolveRemoval(ctx, ac, t.name, raw)
	if denied != nil {
		return *denied, nil
	}

	unlock := s.pathLocks.Lock(rm.from.trackerKey)
	content, _, denied := s.readForRemoval(ac, rm)
	unlock()
	if denied != nil {
		return *denied, nil
	}
	// Moved, it would be a file like any other, which nobody is asked about.
	if rm.op == moveFileName && ac.Authorizer.HomeSecret(rm.from.relPath) {
		denied, err := s.agreesToRead(ctx, ac, rm.from.relPath)
		if err != nil {
			return CallOutput{}, err
		}
		if denied != nil {
			return *denied, nil
		}
	}
	if rm.from.ask || rm.to.ask {
		denied, err := s.promptEditApproval(ctx, ac, ui.EditPrompt{
			Operation: rm.op, Path: rm.from.relPath, OldContent: string(content), NewPath: filepath.ToSlash(rm.to.relPath),
		})
		if err != nil {
			return CallOutput{}, err
		}
		if denied != nil {
			return *denied, nil
		}
	}
	return s.commitRemoval(ctx, ac, rm, content)
}

// agreesToRead asks about the home secret relPath as read_file does.
func (s *sharedFSState) agreesToRead(ctx context.Context, ac AgentContext, relPath string) (denied *CallOutput, err error) {
	loc, err := s.locate(relPath)
	if err != nil {
		return nil, err
	}
	if !ui.CanAsk(ctx, s.approver) {
		return &CallOutput{Content: fmt.Sprintf("moving %s, which holds private data of the user, requires interactive approval", relPath), IsError: true}, nil
	}
	_, denied, err = s.askToRead(ctx, ac, loc.Abs, loc.Abs)
	return denied, err
}

// readForRemoval returns the content of the file that goes away, or why it may
// not go: an agent that read the file knows its current content, and a move
// replaces nothing.
func (s *sharedFSState) readForRemoval(ac AgentContext, rm removal) ([]byte, os.FileMode, *CallOutput) {
	refuse := func(why string) ([]byte, os.FileMode, *CallOutput) {
		return nil, 0, &CallOutput{Content: fmt.Sprintf("%s %s: %s", rm.op, rm.from.relPath, why), IsError: true}
	}
	content, perm, exists, denied := s.readForWrite(rm.from.relPath)
	switch {
	case denied != nil:
		return nil, 0, denied
	case !exists:
		return refuse("file does not exist")
	case ac.ReadTracker.Seen(rm.from.trackerKey) && !ac.ReadTracker.Matches(rm.from.trackerKey, sha256Bytes(content)):
		// Once is enough: a picture or a database that a program of the agent has filled cannot
		// be read again, and a file that it never saw may go, too.
		ac.ReadTracker.Forget(rm.from.trackerKey)
		return refuse("not done, as the file has changed since it was read; look at it, or call this again to take it as it is now")
	case rm.op == deleteFileName:
		return content, perm, nil
	}
	there, err := s.lstat(rm.to.relPath)
	if errors.Is(err, os.ErrNotExist) {
		return content, perm, nil
	}
	if err != nil {
		return refuse(err.Error())
	}
	if from, err := s.lstat(rm.from.relPath); err == nil && os.SameFile(from, there) {
		return refuse(rm.to.relPath + " is another name of the same file; move it to a third name first")
	}
	return refuse(rm.to.relPath + " already exists; if this file is to replace it, take that one away with delete_file first")
}

// commitRemoval deletes or moves the file under the write locks, if it is still
// the one that was approved.
func (s *sharedFSState) commitRemoval(ctx context.Context, ac AgentContext, rm removal, approved []byte) (CallOutput, error) {
	keys := []string{rm.from.trackerKey}
	if rm.op == moveFileName {
		keys = append(keys, rm.to.trackerKey)
	}
	unlock, err := s.lockForChange(ctx, keys...)
	if err != nil {
		return CallOutput{}, err
	}
	defer unlock()

	content, perm, denied := s.readForRemoval(ac, rm)
	if denied != nil {
		return *denied, nil
	}
	if string(content) != string(approved) {
		return CallOutput{Content: fmt.Sprintf("%s %s: file changed before it could go, read it again", rm.op, rm.from.relPath), IsError: true}, nil
	}

	undo := []func(){s.checkpoints.recordPreWrite(rm.from.relPath, content, perm, true)}
	if rm.op == moveFileName {
		undo = append(undo, s.checkpoints.recordPreWrite(rm.to.relPath, nil, 0, false))
		err = s.putFile(rm.to.relPath, content, perm)
		if was, statErr := s.lstat(rm.from.relPath); err == nil && statErr == nil {
			root, moved := s.at(rm.to.relPath)
			keepOwner(func(uid, gid int) error { return root.Lchown(moved, uid, gid) }, was)
		}
	}
	if err == nil {
		if err = s.removeFile(rm.from.relPath); err != nil && rm.op == moveFileName {
			err = errors.Join(err, s.removeFile(rm.to.relPath))
		}
	}
	if err != nil {
		for _, u := range undo {
			if u != nil {
				u()
			}
		}
		return CallOutput{Content: fmt.Sprintf("%s %s: %v", rm.op, rm.from.relPath, err), IsError: true}, nil
	}

	s.checkpoints.recordPost(rm.from.relPath, fileAbsent, "", nil)
	ac.changedFile(rm.from.relPath)
	if ac.ReadTracker != s.defaultTracker {
		s.defaultTracker.Forget(rm.from.trackerKey) // that it is gone is no news of somebody else
	}
	from := filepath.ToSlash(rm.from.relPath)
	if rm.op == deleteFileName {
		ac.ReadTracker.Forget(rm.from.trackerKey)
		return CallOutput{Content: "deleted " + from, Summary: "deleted"}, nil
	}
	s.checkpoints.recordPost(rm.to.relPath, sha256Hex(content), rm.from.relPath, content)
	ac.changedFile(rm.to.relPath)
	if ac.ReadTracker.Seen(rm.from.trackerKey) {
		ac.ReadTracker.Record(rm.to.trackerKey, content)
	}
	ac.ReadTracker.Forget(rm.from.trackerKey)
	return CallOutput{Content: "moved " + from + " to " + filepath.ToSlash(rm.to.relPath), Summary: "moved"}, nil
}

func (s *sharedFSState) removeFile(relPath string) error {
	dir, err := s.openWritableDir(filepath.Dir(relPath))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Remove(filepath.Base(relPath))
}
