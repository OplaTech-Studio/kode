package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

var atomicTmpSeq atomic.Uint64

type editFileArgs struct {
	Path    string `json:"path"`
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

type writeFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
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
		Description: "Replace a unique exact text block in an existing workspace file (requires reading the file first with read_file).",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "Relative path within workspace."
    },
    "old_text": {
      "type": "string",
      "description": "Exact existing text to replace (must appear exactly once in the file)."
    },
    "new_text": {
      "type": "string",
      "description": "Replacement text."
    }
  },
  "required": ["path", "old_text", "new_text"]
}`),
	}
}

func (t *editFileTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a editFileArgs
	_ = json.Unmarshal(raw, &a)
	return RiskEditFile, "edit_file " + strings.TrimSpace(a.Path)
}

func (t *editFileTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, argErr := decodeToolArgs[editFileArgs](raw, "edit_file")
	if argErr != nil {
		return *argErr, nil
	}
	if args.OldText == "" {
		return CallOutput{Content: "edit_file: old_text must not be empty", IsError: true}, nil
	}
	if args.OldText == args.NewText {
		return CallOutput{Content: "edit_file: old_text and new_text are identical", IsError: true}, nil
	}

	relPath, trackerKey, pathErr := t.state.resolveWritableRelPath(args.Path)
	if pathErr != nil {
		return *pathErr, nil
	}

	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	decision := agent.DecisionAsk
	if ac.Authorizer != nil {
		decision = ac.Authorizer.CheckEdit(relPath)
	}
	if decision == agent.DecisionDeny {
		return CallOutput{
			Content: "file edits are blocked in plan/read-only mode",
			IsError: true,
		}, nil
	}
	if decision == agent.DecisionAllow && t.state.forcedEditAsk(ctx, relPath) {
		decision = agent.DecisionAsk
	}

	// Pre-validate read-before-edit hash and unique old_text before showing any prompt.
	preBytes, _, exists, preErr := t.state.readUnderPathLock(relPath, trackerKey)
	if preErr != nil {
		return *preErr, nil
	}
	if !exists {
		return CallOutput{
			Content: fmt.Sprintf("edit_file %s: file does not exist (use write_file to create a new file)", relPath),
			IsError: true,
		}, nil
	}
	if !ac.ReadTracker.Matches(trackerKey, sha256Bytes(preBytes)) {
		return CallOutput{
			Content: staleReadMessage("edit_file", relPath, ac.ReadTracker, trackerKey),
			IsError: true,
		}, nil
	}
	preStr := string(preBytes)
	previewNew, matchErr := replaceUniqueText(relPath, preStr, args.OldText, args.NewText)
	if matchErr != nil {
		return *matchErr, nil
	}

	if decision == agent.DecisionAsk {
		denyOut, err := t.state.promptEditApproval(ctx, ac, "edit_file", relPath, preStr, previewNew)
		if err != nil {
			return CallOutput{}, err
		}
		if denyOut != nil {
			return *denyOut, nil
		}
	}

	return t.state.commitLockedWrite(ctx, ac, "edit_file", relPath, trackerKey, func(diskBytes []byte, _ os.FileMode, diskExists bool) (string, os.FileMode, *CallOutput) {
		if !diskExists {
			return "", 0, &CallOutput{
				Content: staleReadMessage("edit_file", relPath, ac.ReadTracker, trackerKey),
				IsError: true,
			}
		}
		if !ac.ReadTracker.Matches(trackerKey, sha256Bytes(diskBytes)) {
			return "", 0, &CallOutput{
				Content: staleReadMessage("edit_file", relPath, ac.ReadTracker, trackerKey),
				IsError: true,
			}
		}
		edited, out := replaceUniqueText(relPath, string(diskBytes), args.OldText, args.NewText)
		return edited, 0, out
	})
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

func (t *writeFileTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, argErr := decodeToolArgs[writeFileArgs](raw, "write_file")
	if argErr != nil {
		return *argErr, nil
	}

	relPath, trackerKey, pathErr := t.state.resolveWritableRelPath(args.Path)
	if pathErr != nil {
		return *pathErr, nil
	}

	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	decision := agent.DecisionAsk
	if ac.Authorizer != nil {
		decision = ac.Authorizer.CheckEdit(relPath)
	}
	if decision == agent.DecisionDeny {
		return CallOutput{
			Content: "file writes are blocked in plan/read-only mode",
			IsError: true,
		}, nil
	}
	if decision == agent.DecisionAllow && t.state.forcedEditAsk(ctx, relPath) {
		decision = agent.DecisionAsk
	}

	preBytes, _, exists, preErr := t.state.readUnderPathLock(relPath, trackerKey)
	if preErr != nil {
		return *preErr, nil
	}
	if exists && !ac.ReadTracker.Matches(trackerKey, sha256Bytes(preBytes)) {
		return CallOutput{
			Content: staleReadMessage("write_file", relPath, ac.ReadTracker, trackerKey),
			IsError: true,
		}, nil
	}

	if decision == agent.DecisionAsk {
		denyOut, err := t.state.promptEditApproval(ctx, ac, "write_file", relPath, string(preBytes), args.Content)
		if err != nil {
			return CallOutput{}, err
		}
		if denyOut != nil {
			return *denyOut, nil
		}
	}

	return t.state.commitLockedWrite(ctx, ac, "write_file", relPath, trackerKey, func(diskBytes []byte, perm os.FileMode, diskExists bool) (string, os.FileMode, *CallOutput) {
		if diskExists && !ac.ReadTracker.Matches(trackerKey, sha256Bytes(diskBytes)) {
			return "", 0, &CallOutput{
				Content: staleReadMessage("write_file", relPath, ac.ReadTracker, trackerKey),
				IsError: true,
			}
		}
		if !diskExists {
			perm = 0o644
		}
		return args.Content, perm, nil
	})
}

func (s *sharedFSState) resolveWritableRelPath(rawPath string) (relPath string, trackerKey string, denied *CallOutput) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", "", &CallOutput{Content: "path is required", IsError: true}
	}

	rel := filepath.Clean(p)
	if filepath.IsAbs(p) {
		r, ok := s.worktreeRel(p)
		if !ok {
			return "", "", &CallOutput{
				Content: fmt.Sprintf("path %s is outside workspace root %s", p, s.ws.WorktreeRoot),
				IsError: true,
			}
		}
		rel = r
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", &CallOutput{
			Content: fmt.Sprintf("path %s escapes workspace root", p),
			IsError: true,
		}
	}
	// Check the cleaned path, which is what *os.Root opens.
	if out := s.checkWritable(rel); out != nil {
		return "", "", out
	}
	return rel, s.trackerKeyForRel(rel), nil
}

func (s *sharedFSState) promptEditApproval(
	ctx context.Context,
	ac AgentContext,
	op, relPath, oldStr, newStr string,
) (*CallOutput, error) {
	if s.approver == nil || !s.approver.CanAnswer() {
		return &CallOutput{
			Content: fmt.Sprintf("%s %s requires interactive approval", op, relPath),
			IsError: true,
		}, nil
	}

	s.hooks.NotifyApprovalNeeded(ctx, op+" requires approval: "+filepath.ToSlash(relPath))
	res, err := s.approver.ApproveEdit(ctx, ui.EditPrompt{
		AgentName:  ac.Name,
		IsSubagent: ac.IsSubagent,
		Operation:  op,
		Path:       filepath.ToSlash(relPath),
		OldContent: oldStr,
		NewContent: newStr,
		// A forced ask holds even when the policy allows the edit.
		Recheck: func() bool {
			return !s.forcedEditAsk(ctx, relPath) && ac.Authorizer != nil && ac.Authorizer.CheckEdit(relPath) == agent.DecisionAllow
		},
	})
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
	return nil, nil
}

// readUnderPathLock reads relPath for a pre-check while holding its per-path
// mutex, so it never sees a post-edit hook's in-place rewrite half done.
func (s *sharedFSState) readUnderPathLock(relPath, trackerKey string) ([]byte, os.FileMode, bool, *CallOutput) {
	unlock := s.pathLocks.Lock(trackerKey)
	defer unlock()
	return readWorkspaceFileForWrite(s.wsRoot, relPath)
}

// commitLockedWrite runs the fixed pipeline: under both the in-process per-path
// mutex and the cross-process repo write.lock Flock it (1) verifies the hash and
// builds content A, (2) writes it atomically via *os.Root, (3) runs post-edit
// hooks and (4) re-reads B, updating the agent ReadTracker. Then, with both
// locks released, (5) it hands B to the optional LSP diagnostics callback, so
// a slow or starting language server never holds up other writes.
func (s *sharedFSState) commitLockedWrite(
	ctx context.Context,
	ac AgentContext,
	op, relPath, trackerKey string,
	compute func(diskBytes []byte, perm os.FileMode, exists bool) (string, os.FileMode, *CallOutput),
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
	var notes []string
	if delta := formatLineDelta(res.oldContent, res.contentB); delta != "" {
		notes = append(notes, delta)
		if op == "write_file" {
			// The whole file was replaced, also the part a partial read left out.
			done += " (" + delta + " lines)"
		}
	}
	parts := append([]string{done}, res.hook.notices...)
	if res.contentB != res.contentA {
		hookLabel := strings.Join(res.hook.ranNames, ", ")
		if hookLabel == "" {
			hookLabel = "post_edit"
		}
		parts = append(parts,
			fmt.Sprintf("file reformatted by hook (%s); updated region:\n%s",
				hookLabel,
				extractReformattedRegion(res.contentA, res.contentB),
			),
		)
		notes = append(notes, "reformatted by "+hookLabel)
	}

	if s.postEditDiagnostics != nil {
		diagText, errCount := runDiagnosticsNotice(ctx, s.postEditDiagnostics, slashRel, res.contentB)
		if diagText != "" {
			parts = append(parts, diagText)
		}
		if errCount > 0 {
			notes = append(notes, fmt.Sprintf("%d lsp %s", errCount, pluralWord(errCount, "error", "errors")))
		}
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
	unlockPath := s.pathLocks.Lock(trackerKey)
	defer unlockPath()

	unlockFlock, flockErr := acquireRepoFlock(ctx, s.ws.WriteLockPath)
	if flockErr != nil {
		return lockedWriteResult{}, flockErr
	}
	defer unlockFlock()

	diskBytes, existingPerm, exists, readErr := readWorkspaceFileForWrite(s.wsRoot, relPath)
	if readErr != nil {
		return lockedWriteResult{failed: readErr}, nil
	}

	contentA, desiredPerm, computeErr := compute(diskBytes, existingPerm, exists)
	if computeErr != nil {
		return lockedWriteResult{failed: computeErr}, nil
	}
	if desiredPerm == 0 {
		if existingPerm != 0 {
			desiredPerm = existingPerm
		} else {
			desiredPerm = 0o644
		}
	}

	var undoCheckpoint func()
	if s.checkpoints != nil {
		undoCheckpoint = s.checkpoints.recordPreWrite(relPath, diskBytes, existingPerm, exists)
	}

	if !exists {
		if mkErr := mkdirAllViaRoot(s.wsRoot, filepath.Dir(relPath)); mkErr != nil {
			if undoCheckpoint != nil {
				undoCheckpoint()
			}
			return lockedWriteResult{failed: &CallOutput{
				Content: fmt.Sprintf("%s %s: create parent directory: %v", op, relPath, mkErr),
				IsError: true,
			}}, nil
		}
	}

	if wErr := atomicWriteViaRoot(s.wsRoot, relPath, []byte(contentA), desiredPerm); wErr != nil {
		if undoCheckpoint != nil {
			undoCheckpoint()
		}
		return lockedWriteResult{failed: &CallOutput{
			Content: fmt.Sprintf("%s %s: %v", op, relPath, wErr),
			IsError: true,
		}}, nil
	}

	if s.checkpoints != nil {
		s.checkpoints.recordPostWrite(relPath, []byte(contentA))
	}

	// An interrupted hook may already have rewritten the file: record what is
	// on disk for rewind before giving up. The agent gets no result, so its
	// read of the file is left stale.
	hookOutcome, hookErr := s.hooks.RunPostEdit(ctx, relPath)
	bytesB, _, existsAfter, afterErr := readWorkspaceFileForWrite(s.wsRoot, relPath)
	if afterErr != nil || !existsAfter {
		bytesB = []byte(contentA)
	}
	if s.checkpoints != nil {
		s.checkpoints.recordPostWrite(relPath, bytesB)
	}
	if hookErr != nil {
		return lockedWriteResult{}, hookErr
	}
	if ac.ReadTracker != nil {
		ac.ReadTracker.Record(trackerKey, sha256Bytes(bytesB))
	}
	return lockedWriteResult{hook: hookOutcome, oldContent: string(diskBytes), contentA: contentA, contentB: string(bytesB)}, nil
}

// maxDiffLines bounds the line diff behind the "+A -D" summary: when the
// changed region between the common first and last lines is longer on either
// side, every line in it counts as changed.
const maxDiffLines = 5000

// formatLineDelta summarizes changed lines as "+A -D" for the edit_file/write_file status line.
// staleReadMessage tells the model why an edit needs a fresh read: it never
// read the file, or the file changed after it did.
func staleReadMessage(op, relPath string, tracker *ReadTracker, key string) string {
	if !tracker.Seen(key) {
		return fmt.Sprintf("%s %s: read the file with read_file before changing it", op, relPath)
	}
	return fmt.Sprintf("%s %s: file changed since last read, re-read it", op, relPath)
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

func pluralWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// replaceUniqueText replaces the only occurrence of oldText. The preview shown
// for approval and the write both go through it, so they cannot differ.
//
// A file with CRLF line ends is matched the way read_file shows it, with LF,
// and newText takes the line end used at the edited place; bytes outside the
// match never change. An oldText that spells out a carriage return is matched,
// and newText written, byte for byte.
func replaceUniqueText(relPath, content, oldText, newText string) (string, *CallOutput) {
	view := content
	if !strings.Contains(oldText, "\r") {
		view = strings.ReplaceAll(content, "\r\n", "\n")
	}
	start := strings.Index(view, oldText)
	if start < 0 {
		return "", &CallOutput{
			Content: fmt.Sprintf("edit_file %s: old_text not found in file", relPath),
			IsError: true,
		}
	}
	// Search again from the next byte: strings.Count skips matches that overlap.
	if strings.Contains(view[start+1:], oldText) {
		return "", &CallOutput{
			Content: fmt.Sprintf("edit_file %s: old_text matched %d locations; include more surrounding lines to make old_text unique", relPath, max(2, strings.Count(view, oldText))),
			IsError: true,
		}
	}
	end := start + len(oldText)
	if len(view) != len(content) {
		start, end = crlfOffset(content, start), crlfOffset(content, end)
		if usesCRLFAt(content, start) {
			newText = strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\n", "\r\n")
		}
	}
	return content[:start] + newText + content[end:], nil
}

// crlfOffset maps offset n of content read with CRLF as LF to the offset in
// content itself.
func crlfOffset(content string, n int) int {
	off := 0
	for range n {
		if strings.HasPrefix(content[off:], "\r\n") {
			off++
		}
		off++
	}
	return off
}

// usesCRLFAt reports whether the line holding offset off ends in CRLF. The last
// line, which has no end, takes the one of the line before it.
func usesCRLFAt(content string, off int) bool {
	nl := strings.IndexByte(content[off:], '\n')
	if nl >= 0 {
		nl += off
	} else {
		nl = strings.LastIndexByte(content, '\n')
	}
	return nl > 0 && content[nl-1] == '\r'
}

func readWorkspaceFileForWrite(root *os.Root, relPath string) ([]byte, os.FileMode, bool, *CallOutput) {
	if linfo, lerr := root.Lstat(relPath); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf("%s: refusing to overwrite symbolic link", relPath),
			IsError: true,
		}
	}
	f, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, false, nil
		}
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf("open %s: %v", relPath, err),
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
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf("%s is not a regular file", relPath),
			IsError: true,
		}
	}
	if info.Size() > maxReadableFileBytes {
		return nil, 0, false, &CallOutput{
			Content: fmt.Sprintf("%s exceeds %d MiB size limit", relPath, maxReadableFileBytes>>20),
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
	info, err := s.wsRoot.Stat(relPath)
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
		return func() {}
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
		err := root.Mkdir(cur, 0o755)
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

func atomicWriteViaRoot(root *os.Root, relPath string, data []byte, perm os.FileMode) error {
	// Reject writing over an in-workspace symlink so Rename replaces a regular path cleanly.
	if linfo, lerr := root.Lstat(relPath); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to overwrite symbolic link")
	}

	// The name is cut so that the longest file name still fits with the suffix.
	dir, base := filepath.Split(relPath)
	tmpRel := fmt.Sprintf("%s%s.kode-tmp-%d-%d", dir, textutil.TruncateUTF8(base, 200), os.Getpid(), atomicTmpSeq.Add(1))
	f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	if perm != 0 {
		_ = f.Chmod(perm)
	}

	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		_ = root.Remove(tmpRel)
		return writeErr
	}
	if closeErr != nil {
		_ = root.Remove(tmpRel)
		return closeErr
	}

	if linfo, lerr := root.Lstat(relPath); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		_ = root.Remove(tmpRel)
		return errors.New("refusing to overwrite symbolic link")
	}
	if err := root.Rename(tmpRel, relPath); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	return nil
}

func acquireRepoFlock(ctx context.Context, lockPath string) (func(), error) {
	if strings.TrimSpace(lockPath) == "" {
		return func() {}, nil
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
