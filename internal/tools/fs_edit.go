package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

var atomicTmpSeq atomic.Uint64

type writeFileArgs struct {
	Path    string  `json:"path"`
	Content *string `json:"content"` // nil when the call has none, which must not empty a file
}

type editFileTool struct {
	state *sharedFSState
}

type writeFileTool struct {
	state *sharedFSState
}

func newEditFileTool(st *sharedFSState) Tool  { return &editFileTool{state: st} }
func newWriteFileTool(st *sharedFSState) Tool { return &writeFileTool{state: st} }

func (t *editFileTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "edit_file",
		Description: "Replace exact text in an existing workspace file (requires reading the file first with read_file). Several changes to one file go in one call as edits.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "Relative path within workspace."
    },
    "old_text": {
      "type": "string",
      "description": "Exact existing text to replace (must appear exactly once in the file, unless replace_all is set)."
    },
    "new_text": {
      "type": "string",
      "description": "Replacement text."
    },
    "replace_all": {
      "type": "boolean",
      "description": "Replace every occurrence."
    },
    "edits": {
      "type": "array",
      "description": "Instead of old_text and new_text: replacements made in order, all or none.",
      "items": {
        "type": "object",
        "properties": {
          "old_text": {"type": "string"},
          "new_text": {"type": "string"},
          "replace_all": {"type": "boolean"}
        },
        "required": ["old_text", "new_text"]
      }
    }
  },
  "required": ["path"]
}`),
	}
}

func (t *editFileTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a editFileArgs
	_ = json.Unmarshal(raw, &a)
	return RiskEditFile, "edit_file " + strings.TrimSpace(a.Path)
}

func (t *editFileTool) check(ctx context.Context, raw json.RawMessage) (args editFileArgs, target changeTarget, denied *CallOutput) {
	if args, denied = decodeEditFileArgs(raw); denied != nil {
		return args, target, denied
	}
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	target, denied = t.state.resolveChange(ctx, ac, args.Path)
	return args, target, denied
}

// Deny implements Denier.
func (t *editFileTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *editFileTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, target, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	return t.state.changeFile(ctx, ac, fileEdit{
		op: "edit_file", target: target,
		unread: func(disk []byte) CallOutput { return t.state.refuseUnread(ctx, ac, target, disk, args.Edits) },
		change: func(content string) (changedText, *CallOutput) {
			edited, note, failed := applyEdits(target.relPath, content, args.Edits)
			return changedText{content: edited, note: note}, failed
		},
	})
}

// fileEdit is what a tool does to a file that is there.
type fileEdit struct {
	op     string
	target changeTarget
	// unread answers when the agent does not know the file as it is now.
	unread func(disk []byte) CallOutput
	// change works out the new content. It is asked for the preview, and again for what
	// is on disk once the locks are held.
	change func(content string) (changedText, *CallOutput)
}

type changedText struct {
	content string
	note    string // for the model, behind what was done
	// does and shown are of a change that a person reads as something else than lines of
	// the file: what is done, as "replace cell 3", and the text before it and after, given
	// the content of the file after it.
	does  string
	shown func(after string) (was, is string)
}

func (c changedText) asRead(before, after string) (was, is string) {
	if c.shown == nil {
		return before, after
	}
	return c.shown(after)
}

// changeFile takes an edit through the rules that hold for every one: the agent knows
// the file as it is, the person agrees where one has to, and commitLockedWrite writes.
func (s *sharedFSState) changeFile(ctx context.Context, ac AgentContext, e fileEdit) (CallOutput, error) {
	relPath, trackerKey := e.target.relPath, e.target.trackerKey

	// Pre-validate read-before-edit hash and the edit itself before showing any prompt.
	preBytes, _, exists, preErr := s.readUnderPathLock(relPath, trackerKey)
	if preErr != nil {
		return *preErr, nil
	}
	if !exists {
		return CallOutput{
			Content: fmt.Sprintf("%s %s: file does not exist (use write_file to create a new file)", e.op, relPath),
			IsError: true,
		}, nil
	}
	if !ac.ReadTracker.Matches(trackerKey, sha256Bytes(preBytes)) {
		return e.unread(preBytes), nil
	}
	made, failed := e.change(string(preBytes))
	if failed != nil {
		return *failed, nil
	}

	if e.target.ask {
		req := ui.EditPrompt{Operation: e.op, Path: relPath, Does: made.does}
		req.OldContent, req.NewContent = made.asRead(string(preBytes), made.content)
		denyOut, err := s.promptEditApproval(ctx, ac, req)
		if err != nil {
			return CallOutput{}, err
		}
		if denyOut != nil {
			return *denyOut, nil
		}
	}

	out, err := s.commitLockedWrite(ctx, ac, e.op, relPath, trackerKey, func(diskBytes []byte, _ os.FileMode, diskExists bool) (string, os.FileMode, *CallOutput) {
		if !diskExists || !ac.ReadTracker.Matches(trackerKey, sha256Bytes(diskBytes)) {
			return "", 0, &CallOutput{
				Content: staleReadMessage(e.op, relPath, ac.ReadTracker, trackerKey),
				IsError: true,
			}
		}
		made, failed = e.change(string(diskBytes))
		return made.content, 0, failed
	}, func(before, after string) (string, string) { return made.asRead(before, after) })
	if err == nil && !out.IsError && made.note != "" {
		out.Content += "\n" + made.note
	}
	return out, err
}

func (t *writeFileTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "write_file",
		Description: "Create a new file or replace an existing file inside the workspace (existing files must be read with read_file first).",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "Relative path within workspace."
    },
    "content": {
      "type": "string",
      "description": "Complete file contents to write."
    }
  },
  "required": ["path", "content"]
}`),
	}
}

func (t *writeFileTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a writeFileArgs
	_ = json.Unmarshal(raw, &a)
	return RiskEditFile, "write_file " + strings.TrimSpace(a.Path)
}

func (t *writeFileTool) check(ctx context.Context, raw json.RawMessage) (args writeFileArgs, target changeTarget, denied *CallOutput) {
	if args, denied = DecodeToolArgs[writeFileArgs](raw, "write_file"); denied != nil {
		return args, target, denied
	}
	if args.Content == nil {
		return args, target, &CallOutput{Content: "content is required; send \"\" for an empty file", IsError: true}
	}
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	target, denied = t.state.resolveChange(ctx, ac, args.Path)
	return args, target, denied
}

// Deny implements Denier.
func (t *writeFileTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *writeFileTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, target, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	relPath, trackerKey := target.relPath, target.trackerKey

	preBytes, _, exists, preErr := t.state.readUnderPathLock(relPath, trackerKey)
	if preErr != nil {
		return *preErr, nil
	}
	if exists && !ac.ReadTracker.Matches(trackerKey, sha256Bytes(preBytes)) {
		return t.state.refuseUnseen(ctx, ac, target, preBytes), nil
	}
	if mixed := wouldMixEncodings(relPath, string(preBytes), *args.Content); mixed != nil {
		return *mixed, nil
	}
	content, kept := likeBefore(string(preBytes), *args.Content)
	if exists && string(preBytes) == content {
		return CallOutput{Content: relPath + " is as it was: it held exactly this already, and nothing was written" + kept, Summary: "no change"}, nil
	}
	asRead := func(was, is string) (string, string) { return was, is }
	if isNotebook(relPath) {
		asRead = cellsOfBoth
	}

	if target.ask {
		req := ui.EditPrompt{Operation: "write_file", Path: relPath}
		req.OldContent, req.NewContent = asRead(string(preBytes), content)
		denyOut, err := t.state.promptEditApproval(ctx, ac, req)
		if err != nil {
			return CallOutput{}, err
		}
		if denyOut != nil {
			return *denyOut, nil
		}
	}

	out, err := t.state.commitLockedWrite(ctx, ac, "write_file", relPath, trackerKey, func(diskBytes []byte, perm os.FileMode, diskExists bool) (string, os.FileMode, *CallOutput) {
		if diskExists && !ac.ReadTracker.Matches(trackerKey, sha256Bytes(diskBytes)) {
			return "", 0, &CallOutput{
				Content: staleReadMessage("write_file", relPath, ac.ReadTracker, trackerKey),
				IsError: true,
			}
		}
		return content, perm, nil
	}, asRead)
	if err == nil && !out.IsError {
		out.Content += kept
	}
	return out, err
}

const byteOrderMark = "\ufeff"

// likeBefore is content, which a model wrote for a file that holds before, with what it cannot
// know of that file, as read_file does not show it: CRLF line ends and the byte order mark.
// kept tells of them.
func likeBefore(before, content string) (_, kept string) {
	var what []string
	if strings.HasPrefix(before, byteOrderMark) && !strings.HasPrefix(content, byteOrderMark) {
		content, what = byteOrderMark+content, append(what, "byte order mark")
	}
	if 2*strings.Count(before, "\r\n") > strings.Count(before, "\n") && !strings.Contains(content, "\r") && strings.Contains(content, "\n") {
		content, what = strings.ReplaceAll(content, "\n", "\r\n"), append(what, "CRLF line ends")
	}
	if len(what) == 0 {
		return content, ""
	}
	return content, "\n[kode: the file keeps its " + strings.Join(what, " and its ") + "; only a command changes that]"
}

func (s *sharedFSState) resolveWritableRelPath(rawPath string) (relPath string, trackerKey string, denied *CallOutput) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", "", &CallOutput{Content: "path is required", IsError: true}
	}

	rel, ok := s.fileName(p)
	if !ok {
		return "", "", s.outsideProject(p)
	}
	if s.isWholeDir(rel) {
		return "", "", &CallOutput{Content: p + " is a whole directory of the project, not a file in it", IsError: true}
	}
	// Check the cleaned path, which is what *os.Root opens.
	if out := s.checkWritable(rel); out != nil {
		return "", "", out
	}
	return rel, s.trackerKeyForRel(rel), nil
}

// changeTarget is a workspace file that a tool may change, or may after asking.
type changeTarget struct {
	relPath    string
	trackerKey string
	ask        bool
}

// resolveChange applies the path checks and the permission mode to a file that
// is about to change.
func (s *sharedFSState) resolveChange(ctx context.Context, ac AgentContext, rawPath string) (changeTarget, *CallOutput) {
	relPath, trackerKey, denied := s.resolveWritableRelPath(rawPath)
	if denied != nil {
		return changeTarget{}, denied
	}
	if why := ac.Authorizer.ChangeOutOfBounds(filepath.ToSlash(relPath)); why != "" {
		return changeTarget{}, &CallOutput{Content: why, IsError: true}
	}
	decision := agent.DecisionAsk
	if ac.Authorizer != nil {
		decision = ac.Authorizer.CheckEdit(relPath)
	}
	if decision == agent.DecisionDeny {
		return changeTarget{}, &CallOutput{Content: "file changes are blocked in plan/read-only mode" + PlanModeEnds, IsError: true}
	}
	ask := decision == agent.DecisionAsk || s.forcedEditAsk(ctx, relPath)
	secret, refusal := ac.Authorizer.CheckSecretEdit(relPath)
	if refusal != "" {
		return changeTarget{}, &CallOutput{Content: refusal, Summary: "denied", IsError: true}
	}
	return changeTarget{relPath, trackerKey, ask || secret}, nil
}

// promptEditApproval asks about the change in req, whose paths are as resolved.
func (s *sharedFSState) promptEditApproval(ctx context.Context, ac AgentContext, req ui.EditPrompt) (*CallOutput, error) {
	op, relPath := req.Operation, req.Path
	if !ui.CanAsk(ctx, s.approver) {
		return &CallOutput{
			Content: fmt.Sprintf("%s %s requires interactive approval", op, relPath),
			IsError: true,
		}, nil
	}

	s.hooks.NotifyApprovalNeeded(ctx, op+" requires approval: "+filepath.ToSlash(relPath))
	req.AgentName, req.IsSubagent, req.Path = ac.Name, ac.IsSubagent, filepath.ToSlash(relPath)
	paths := []string{relPath}
	if req.NewPath != "" {
		paths = append(paths, filepath.FromSlash(req.NewPath))
	}
	for _, other := range req.Also {
		paths = append(paths, other.Path)
	}
	var secrets []string // where they lie, which the name of a link does not say
	for _, p := range paths {
		if ask, _ := ac.Authorizer.CheckSecretEdit(p); ask {
			secrets = append(secrets, s.leadsTo(p))
		}
	}
	if len(secrets) > 0 {
		req.Secret = "your home has credentials or private data in " + strings.Join(secrets, ", ")
	}
	// A forced ask holds even when the policy allows the edit.
	req.EveryMode = slices.ContainsFunc(paths, func(p string) bool { return s.forcedEditAsk(ctx, p) })
	req.Recheck = func() bool {
		return !slices.ContainsFunc(paths, func(p string) bool {
			return s.forcedEditAsk(ctx, p) || ac.Authorizer == nil || ac.Authorizer.CheckEdit(p) != agent.DecisionAllow
		})
	}
	res, err := s.approver.ApproveEdit(ctx, req)
	if err != nil {
		// Ctrl+C (ui.ErrInputInterrupted) cancels the turn; only 'n'/Esc is a rejection.
		return nil, fmt.Errorf("%s %s: approval: %w", op, relPath, err)
	}
	if !res.Approved {
		msg := op + " was not approved"
		if res.Feedback != "" {
			msg += "; feedback: " + res.Feedback
		}
		return &CallOutput{
			Content:      msg,
			Summary:      "rejected",
			IsError:      true,
			UserRejected: true,
			Feedback:     res.Feedback,
		}, nil
	}
	if res.Choice == ui.ChoiceAutoEdit && ac.Authorizer != nil {
		_ = ac.Authorizer.EnableAcceptEdits()
	}
	for _, p := range secrets {
		s.agreedDirs.Store(filepath.Dir(p), true)
	}
	return nil, nil
}

// readUnderPathLock reads relPath for a pre-check while holding its per-path
// mutex, so it never sees a post-edit hook's in-place rewrite half done.
func (s *sharedFSState) readUnderPathLock(relPath, trackerKey string) ([]byte, os.FileMode, bool, *CallOutput) {
	unlock := s.pathLocks.Lock(trackerKey)
	defer unlock()
	return s.readForWrite(relPath)
}

// commitLockedWrite runs the fixed pipeline: under both the in-process per-path
// mutex and the cross-process repo write.lock Flock it (1) verifies the hash and
// builds content A, (2) writes it atomically via *os.Root, (3) runs post-edit
// hooks and (4) re-reads B, updating the agent ReadTracker. Then, with both
// locks released, (5) it hands B to the optional LSP diagnostics callback, so
// a slow or starting language server never holds up other writes. asRead, where
// there is one, turns the file before and after into what a person reads of the change.
func (s *sharedFSState) commitLockedWrite(
	ctx context.Context,
	ac AgentContext,
	op, relPath, trackerKey string,
	compute func(diskBytes []byte, perm os.FileMode, exists bool) (string, os.FileMode, *CallOutput),
	asRead func(before, after string) (was, is string),
) (CallOutput, error) {
	res, err := s.writeLocked(ctx, ac, op, relPath, trackerKey, compute)
	if err != nil || res.failed != nil {
		if res.failed != nil {
			return *res.failed, err
		}
		return CallOutput{}, err
	}

	slashRel := filepath.ToSlash(relPath)
	done := "updated " + slashRel
	was, is := res.oldContent, res.contentB
	if asRead != nil {
		was, is = asRead(was, is)
	}
	var notes []string
	if delta := formatLineDelta(was, is); delta != "" {
		notes = append(notes, delta)
		if op == "write_file" {
			// The whole file was replaced, also the part a partial read left out.
			done += " (" + delta + " lines)"
		}
	}
	parts := append([]string{done}, res.hook.notices...)
	if res.contentB != res.contentA {
		hookLabel := res.hook.label()
		parts = append(parts,
			fmt.Sprintf("file reformatted by hook (%s); updated region:\n%s",
				hookLabel,
				extractReformattedRegion(res.contentA, res.contentB),
			),
		)
		notes = append(notes, "reformatted by "+hookLabel)
	}

	if s.postEditDiagnostics != nil && !filepath.IsAbs(relPath) { // language servers know the worktree only
		diagText, errCount := runDiagnosticsNotice(ctx, s.postEditDiagnostics, slashRel, res.contentB)
		if diagText = ac.ReadTracker.onlyNews(trackerKey, diagText); diagText != "" {
			parts = append(parts, diagText)
		}
		if errCount > 0 {
			notes = append(notes, fmt.Sprintf("%d lsp %s", errCount, textutil.Plural(errCount, "error", "errors")))
		}
	}

	if news := s.labEdited(ctx, relPath, trackerKey, res.oldContent, res.contentB); news != "" {
		parts = append(parts, news)
	}

	// The status line already shows the path (from Risk), so the summary
	// carries only what happened beyond the write.
	summary := strings.Join(notes, "; ")
	if summary == "" {
		summary = slashRel
	}
	return CallOutput{
		Content: strings.Join(parts, "\n"),
		Summary: summary,
		Changes: []ui.FileDiff{{Path: slashRel, OldContent: was, NewContent: is}},
	}, nil
}

type lockedWriteResult struct {
	failed     *CallOutput
	hook       hookRunOutcome
	oldContent string
	contentA   string
	contentB   string
}

// writeLocked performs steps 1-4 while holding the per-path lock and the repo flock.
func (s *sharedFSState) writeLocked(
	ctx context.Context,
	ac AgentContext,
	op, relPath, trackerKey string,
	compute func(diskBytes []byte, perm os.FileMode, exists bool) (string, os.FileMode, *CallOutput),
) (lockedWriteResult, error) {
	unlock, lockErr := s.lockForChange(ctx, trackerKey)
	if lockErr != nil {
		return lockedWriteResult{}, lockErr
	}
	defer unlock()

	// The question about it may have been open for minutes: a directory on the way can be a
	// link into git's own files by now.
	if refused := s.checkWritable(relPath); refused != nil {
		return lockedWriteResult{failed: refused}, nil
	}
	diskBytes, existingPerm, exists, readErr := s.readForWrite(relPath)
	if readErr != nil {
		return lockedWriteResult{failed: readErr}, nil
	}

	contentA, desiredPerm, computeErr := compute(diskBytes, existingPerm, exists)
	if computeErr != nil {
		return lockedWriteResult{failed: computeErr}, nil
	}
	if desiredPerm == 0 {
		desiredPerm = existingPerm
	}

	var undoCheckpoint func()
	if s.checkpoints != nil {
		undoCheckpoint = s.checkpoints.recordPreWrite(relPath, diskBytes, existingPerm, exists)
	}

	twin := false // another name of the same file, which would keep the old text
	if was, err := s.lstat(relPath); err == nil {
		twin = pathguard.HasSecondName(was)
	}

	// The record went to the disk, which takes long enough for an editor to save the file.
	wErr := errSavedMeanwhile
	if now, _, still, _ := s.readForWrite(relPath); still == exists && bytes.Equal(now, diskBytes) {
		wErr = s.putFile(relPath, []byte(contentA), desiredPerm)
	}
	if wErr != nil {
		if undoCheckpoint != nil {
			undoCheckpoint()
		}
		if errors.Is(wErr, errSavedMeanwhile) {
			return lockedWriteResult{failed: &CallOutput{Content: staleReadMessage(op, relPath, ac.ReadTracker, trackerKey), IsError: true}}, nil
		}
		return lockedWriteResult{failed: s.writeFailure(op, relPath, wErr)}, nil
	}

	if s.checkpoints != nil {
		s.checkpoints.recordPostWrite(relPath, []byte(contentA))
	}
	ac.changedFile(relPath)

	hookOutcome, contentB, hookErr := s.runPostEdit(ctx, relPath, diskBytes, contentA)
	if hookErr != nil {
		return lockedWriteResult{}, hookErr
	}
	ac.ReadTracker.record(trackerKey, []byte(contentB), false)
	if twin {
		hookOutcome.notices = append(hookOutcome.notices, "[kode: this file had a second name, a hard link, and under that one it still holds the old text; ln -f makes them one again]")
	}
	return lockedWriteResult{hook: hookOutcome, oldContent: string(diskBytes), contentA: contentA, contentB: contentB}, nil
}

// runPostEdit runs the post-edit hooks on a file that now holds written, in place of before,
// and returns what it holds after them. An interrupted hook may already have
// rewritten the file, so rewind learns what is on disk in every case; the agent
// then gets no result, and its read of the file is left stale.
func (s *sharedFSState) runPostEdit(ctx context.Context, relPath string, before []byte, written string) (hookRunOutcome, string, error) {
	outcome, err := s.hooks.RunPostEdit(ctx, relPath)
	after, _, exists, readErr := s.readForWrite(relPath)
	if readErr != nil || !exists {
		after = []byte(written)
	}
	if readErr == nil && !exists && len(outcome.ranNames) > 0 {
		outcome.notices = append(outcome.notices, "the file is gone: the hook "+outcome.label()+" took it away")
	}
	s.checkpoints.recordPostWrite(relPath, after)
	s.defaultTracker.madeByKode(s.trackerKeyForRel(relPath), before, after)
	return outcome, string(after), err
}

func (o hookRunOutcome) label() string {
	return cmp.Or(strings.Join(o.ranNames, ", "), "post_edit")
}

// lockForChange takes the per-path locks of keys, in the same order for every
// caller, and then the lock shared with other kode processes.
func (s *sharedFSState) lockForChange(ctx context.Context, keys ...string) (unlock func(), err error) {
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	var held []func()
	unlock = func() {
		for _, u := range slices.Backward(held) {
			u()
		}
	}
	for _, key := range keys {
		held = append(held, s.pathLocks.Lock(key))
	}
	unlockFlock, err := acquireRepoFlock(ctx, s.ws.WriteLockPath)
	if err != nil {
		unlock()
		return nil, err
	}
	held = append(held, unlockFlock)
	return unlock, nil
}

// putFile writes a workspace file whole, creating its directory if needed. A new one has the
// perm 0, which leaves its rights to the umask of the user.
func (s *sharedFSState) putFile(relPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(relPath)
	if err := mkdirAllViaRoot(s.at(dir)); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	parent, err := s.openWritableDir(dir)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return atomicWriteViaRoot(parent, filepath.Base(relPath), data, perm)
}

// maxDiffLines bounds the line diff behind the "+A -D" summary: when the
// changed region between the common first and last lines is longer on either
// side, every line in it counts as changed.
const maxDiffLines = 5000

// changedSinceRead is said to the model and to the user, who sees it as the error.
const changedSinceRead = "not done, as the file has changed since it was read; it has to be read again first"

// staleReadMessage tells the model why an edit needs a fresh read: it never
// read the file, or the file changed after it did.
func staleReadMessage(op, relPath string, tracker *ReadTracker, key string) string {
	if !tracker.Seen(key) {
		return fmt.Sprintf("%s %s: not done, as the file has to be read first", op, relPath)
	}
	return fmt.Sprintf("%s %s: "+changedSinceRead, op, relPath)
}

func countLineDelta(before, after string) (added, removed int) {
	if before == after {
		return 0, 0
	}
	oldLines := splitLines(before)
	newLines := splitLines(after)
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}
	oldMid := oldLines[prefix : len(oldLines)-suffix]
	newMid := newLines[prefix : len(newLines)-suffix]
	removed, added = len(oldMid), len(newMid)
	if removed <= maxDiffLines && added <= maxDiffLines {
		// A post-edit formatter can touch lines far from the edit; only the
		// lines outside a longest common subsequence changed.
		common := commonLineCount(oldMid, newMid)
		removed -= common
		added -= common
	}
	return added, removed
}

// formatLineDelta summarizes changed lines as "+A -D" for the edit_file/write_file status line.
func formatLineDelta(before, after string) string {
	added, removed := countLineDelta(before, after)
	switch {
	case added > 0 && removed > 0:
		return fmt.Sprintf("+%d -%d", added, removed)
	case added > 0:
		return fmt.Sprintf("+%d", added)
	case removed > 0:
		return fmt.Sprintf("-%d", removed)
	default:
		return ""
	}
}

// commonLineCount is the length of the longest common subsequence of a and
// b, in O(len(a)*len(b)) time and O(len(b)) memory.
func commonLineCount(a, b []string) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	ids := make(map[string]int, len(a)+len(b))
	intern := func(lines []string) []int {
		out := make([]int, len(lines))
		for i, l := range lines {
			id, ok := ids[l]
			if !ok {
				id = len(ids)
				ids[l] = id
			}
			out[i] = id
		}
		return out
	}
	ai, bi := intern(a), intern(b)
	prev := make([]int, len(bi)+1)
	cur := make([]int, len(bi)+1)
	for _, x := range ai {
		for j, y := range bi {
			if x == y {
				cur[j+1] = prev[j] + 1
			} else {
				cur[j+1] = max(prev[j+1], cur[j])
			}
		}
		prev, cur = cur, prev
	}
	return prev[len(bi)]
}

// splitLines splits s into lines, treating CRLF as LF and ignoring one
// trailing line break; empty lines are kept.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	return strings.Split(s, "\n")
}

func runDiagnosticsNotice(
	ctx context.Context,
	fn func(context.Context, string, string) (string, int, error),
	slashRel, contentB string,
) (string, int) {
	diag, errCount, err := fn(ctx, slashRel, contentB)
	if err != nil {
		return fmt.Sprintf("diagnostics error: %v", err), 0
	}
	return strings.TrimSpace(diag), errCount
}

func (s *sharedFSState) readForWrite(relPath string) ([]byte, os.FileMode, bool, *CallOutput) {
	root, below := s.at(relPath)
	if linfo, lerr := root.Lstat(below); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return nil, 0, false, s.refuseLink(relPath)
	}
	f, err := root.OpenFile(below, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, false, nil
		}
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf("open %s: %s", relPath, cannotRead(err)),
			IsError: true,
		}
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf("stat %s: %v", relPath, err),
			IsError: true,
		}
	}
	if !info.Mode().IsRegular() {
		what := "%s is not a regular file"
		if info.IsDir() {
			what = "%s is a folder, and this takes files only"
		}
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf(what, relPath),
			IsError: true,
		}
	}
	if closed := writeProtected(relPath, info.Mode()); closed != nil {
		return nil, 0, false, closed
	}
	if info.Size() > maxReadableFileBytes {
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf("%s exceeds %d MiB size limit; a command such as sed -i can change it", relPath, maxReadableFileBytes>>20),
			IsError: true,
		}
	}

	data, err := io.ReadAll(io.LimitReader(f, maxReadableFileBytes+1))
	if err != nil {
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf("read %s: %v", relPath, err),
			IsError: true,
		}
	}
	return data, info.Mode().Perm(), true, nil
}

// forcedEditAsk reports whether an edit of relPath must ask whatever the
// mode allows: a PreToolUse hook asked, or the file is one AskBeforeReplacing
// protects.
func (s *sharedFSState) forcedEditAsk(ctx context.Context, relPath string) bool {
	if hookForceAskFromContext(ctx) != "" {
		return true
	}
	s.askBeforeMu.Lock()
	protected := s.askBefore
	s.askBeforeMu.Unlock()
	if len(protected) == 0 {
		return false
	}
	root, below := s.at(relPath)
	info, err := root.Stat(below)
	if err != nil {
		return false // a new file replaces nothing
	}
	for _, p := range protected {
		if os.SameFile(p, info) {
			return true
		}
	}
	return false
}

// AskBeforeReplacing makes edit_file and write_file ask before changing any of
// the given existing workspace files, in every mode, until release is called.
// /init uses it for the root AGENTS.md, which every later session reads as
// instructions. Files are matched by identity, so another spelling or a hard
// link of the same file asks too; a file that does not exist yet is skipped.
func (r *Registry) AskBeforeReplacing(relPaths ...string) (release func()) {
	if r == nil || r.fsState == nil || r.fsState.wsRoot == nil {
		return func() { /* there is no workspace file to ask about */ }
	}
	st := r.fsState
	var infos []os.FileInfo
	for _, p := range relPaths {
		if info, err := st.wsRoot.Lstat(p); err == nil && info.Mode().IsRegular() {
			infos = append(infos, info)
		}
	}
	st.askBeforeMu.Lock()
	st.askBefore = infos
	st.askBeforeMu.Unlock()
	return func() {
		st.askBeforeMu.Lock()
		st.askBefore = nil
		st.askBeforeMu.Unlock()
	}
}

func mkdirAllViaRoot(root *os.Root, relDir string) error {
	cleaned := filepath.Clean(relDir)
	if cleaned == "." || cleaned == "" {
		return nil
	}
	segments := strings.Split(cleaned, string(filepath.Separator))
	cur := ""
	for _, seg := range segments {
		if seg == "" || seg == "." {
			continue
		}
		if cur == "" {
			cur = seg
		} else {
			cur = cur + string(filepath.Separator) + seg
		}
		err := root.Mkdir(cur, 0o777)
		if err == nil {
			continue
		}
		info, statErr := root.Stat(cur)
		if statErr == nil && info.IsDir() {
			continue
		}
		return err
	}
	return nil
}

// errSavedMeanwhile is that somebody else has written the file that kode was about to replace.
var errSavedMeanwhile = errors.New("the file was changed by somebody else at the same moment")

// atomicWriteViaRoot writes data under a name of its own first. A perm of 0 is what the umask
// of the user makes of a new file.
func atomicWriteViaRoot(root *os.Root, relPath string, data []byte, perm os.FileMode) error {
	// Reject writing over an in-workspace symlink so Rename replaces a regular path cleanly.
	was, lerr := root.Lstat(relPath)
	if lerr == nil && was.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to overwrite symbolic link")
	}

	// The name is cut so that the longest file name still fits with the suffix.
	dir, base := filepath.Split(relPath)
	tmpRel := fmt.Sprintf("%s%s.kode-tmp-%d-%d", dir, textutil.TruncateUTF8(base, 200), os.Getpid(), atomicTmpSeq.Add(1))
	f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, cmp.Or(perm, 0o666))
	if err != nil {
		return err
	}
	if lerr == nil {
		keepOwner(f.Chown, was)
	}
	if perm != 0 {
		_ = f.Chmod(perm) // after the owner, as a change of that takes rights away
	}

	// Synced before the rename: a power cut may else leave the new name with nothing in it.
	// Whether the rename itself is on the disk by then does not matter, the old file is whole.
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}

	// The sync takes long enough for an editor to save the file, which would then be lost.
	if now, nowErr := root.Lstat(relPath); (nowErr == nil) != (lerr == nil) || nowErr == nil && (!os.SameFile(was, now) || stampOf(was) != stampOf(now)) {
		_ = root.Remove(tmpRel)
		return errSavedMeanwhile
	}
	if err := root.Rename(tmpRel, relPath); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	return nil
}

// keepOwner gives a new file the owner and the group of was, whose place it takes, as far as
// the system lets kode. Else a server could no longer read its own configuration when root has
// kode change it.
func keepOwner(chown func(uid, gid int) error, was os.FileInfo) {
	owner, ok := was.Sys().(*syscall.Stat_t)
	if ok && chown(int(owner.Uid), int(owner.Gid)) != nil {
		_ = chown(-1, int(owner.Gid)) // only root may give a file away
	}
}

func acquireRepoFlock(ctx context.Context, lockPath string) (func(), error) {
	if strings.TrimSpace(lockPath) == "" {
		return func() { /* no lock path, so no flock was taken */ }, nil
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open write.lock: %w", err)
	}

	fd := int(f.Fd())
	for {
		lockErr := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if lockErr == nil {
			return func() {
				_ = syscall.Flock(fd, syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(lockErr, syscall.EWOULDBLOCK) && !errors.Is(lockErr, syscall.EAGAIN) {
			_ = f.Close()
			return nil, fmt.Errorf("flock %s: %w", lockPath, lockErr)
		}

		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
