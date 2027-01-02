package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultReadLineWindow = 200
	maxReadLineWindow     = 500
	// smallReadBytes is up to where lines are shown however many they are: a model that
	// got the first 200 lines of such a file read on to its end in three more calls.
	smallReadBytes       = 24 << 10
	maxReadOutputBytes   = 64 << 10 // per call, so one minified file cannot flood the context
	maxReadLineBytes     = 2000
	maxReadableFileBytes = 10 << 20 // 10 MiB
	binarySniffBytes     = 8192
	// readsHuge is the way to read a file over maxReadableFileBytes.
	readsHuge = "sed -n and grep in a command read all of it"

	// readFileErrorPrefix names the tool at the start of what a read_file
	// call is refused with.
	readFileErrorPrefix = "read_file: "
)

type readFileArgs struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`

	// What other agents call the part to read: how many lines from which one on.
	Offset int `json:"offset,omitempty"`
	Limit  int `json:"limit,omitempty"`
}

// inOurLines gives the part of the file that Offset and Limit ask for as its first and last
// line. Of a notebook they would show the JSON, which nobody means by them.
func (a *readFileArgs) inOurLines() {
	if a.StartLine > 0 || a.EndLine > 0 || a.Offset <= 0 && a.Limit <= 0 || isNotebook(a.Path) {
		return
	}
	a.StartLine = max(1, a.Offset)
	if a.Limit > 0 {
		a.EndLine = a.StartLine + a.Limit - 1
	}
}

type readFileTool struct {
	state *sharedFSState
}

func newReadFileTool(st *sharedFSState) Tool {
	return &readFileTool{state: st}
}

func (t *readFileTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "read_file",
		Description: "Read numbered lines from a file inside the workspace (or an approved external file / tool tmp log), or an image, a PDF's text or a notebook's cells. Output is capped at 64 KiB per call and 2000 bytes per line; continue with start_line.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "Relative path within workspace or absolute file path."
    },
    "start_line": {
      "type": "integer",
      "description": "1-based starting line number (default: 1)."
    },
    "end_line": {
      "type": "integer",
      "description": "Last line, inclusive (default: to the end of a small file, else 200 lines; max 500)."
    }
  },
  "required": ["path"]
}`),
	}
}

func (t *readFileTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	a, _ := DecodeToolArgs[readFileArgs](raw, "read_file")
	a.inOurLines()
	label := strings.TrimSpace(a.Path)
	if below, err := filepath.Rel(t.state.ws.SandboxTmpDir, label); err == nil && filepath.IsLocal(below) {
		label = "$TMPDIR/" + below // as a command writes it, and as read_file takes it
	}
	if a.StartLine > 0 || a.EndLine > 0 {
		start := max(1, a.StartLine)
		label = fmt.Sprintf("%s:%d-", label, start)
		if a.EndLine >= start {
			label += strconv.Itoa(a.EndLine)
		}
	}
	return RiskReadOnly, "read_file " + label
}

// check refuses a call by its arguments alone, before the path is resolved.
func (t *readFileTool) check(ctx context.Context, raw json.RawMessage) (args readFileArgs, ac AgentContext, denied *CallOutput) {
	ac = AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	if args, denied = DecodeToolArgs[readFileArgs](raw, "read_file"); denied != nil {
		return args, ac, denied
	}
	args.inOurLines()
	if args.Path = strings.TrimSpace(args.Path); args.Path == "" {
		return args, ac, &CallOutput{Content: "read_file: path is required", IsError: true}
	}
	if ac.Authorizer != nil {
		if dec, reason := ac.Authorizer.CheckRead(args.Path); dec == agent.DecisionDeny {
			return args, ac, &CallOutput{Content: readFileErrorPrefix + reason, IsError: true}
		}
	}
	return args, ac, nil
}

// Deny implements Denier. A path outside the workspace that the user may be
// asked about is not refused yet.
func (t *readFileTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	args, ac, denied := t.check(ctx, raw)
	if denied != nil {
		return denied
	}
	target, _, _, needsPrompt := t.resolveReadRootLocal(ctx, args.Path)
	switch {
	case needsPrompt:
		return nil
	case target.denied != nil:
		return target.denied
	}
	return t.state.workspaceReadDeny(ac, target)
}

func (t *readFileTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, ac, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	rawPath := args.Path

	target, err := t.resolveReadRoot(ctx, ac, rawPath)
	if err != nil {
		return CallOutput{}, err
	}
	if target.denied != nil {
		return *target.denied, nil
	}
	if out := t.state.workspaceReadDeny(ac, target); out != nil {
		return *out, nil
	}

	t.state.untilSaved(target, 0)
	// The per-path mutex is held by a write through its post-edit hook, and a
	// formatter rewrites the file in place (truncate, then write): reading
	// without it can see an empty or partial file and record its hash.
	unlock := func() { /* an untracked path is not locked */ }
	if target.trackerKey != "" {
		unlock = t.state.pathLocks.Lock(target.trackerKey)
	}
	data, readOut := readRegularFileViaRoot(target, rawPath)
	unlock()
	if target.closeAfterRead {
		_ = target.root.Close()
	}
	if readOut != nil {
		return *readOut, nil
	}

	out, whole := t.state.showFile(ctx, rawPath, data, args)
	if err := ctx.Err(); err != nil || out.IsError {
		return out, err
	}
	if target.trackerKey != "" {
		ac.ReadTracker.record(target.trackerKey, data, whole)
		if target.resolved.Abs != "" && target.resolved.Abs != target.trackerKey { // a link, and the file is changed by its own name
			ac.ReadTracker.record(target.resolved.Abs, data, whole)
		}
	}
	out.Content += t.state.besideFile(ctx, target.workspaceRelDir, target.name)
	return out, nil
}

// besideFile returns what the model is told with the file name of the workspace,
// once in a conversation: the rules of its directory, and what is known about it.
func (s *sharedFSState) besideFile(ctx context.Context, dir, name string) string {
	var beside string
	if dir != "" && s.subdirRules != nil {
		if extra := strings.TrimSpace(s.subdirRules(ctx, dir)); extra != "" {
			beside = "\n\n<subdir_rules path=\"" + xmlAttrEscaper.Replace(dir) + "\">\n" + extra + "\n</subdir_rules>"
		}
	}
	if name != "" && s.fileNotes != nil {
		if notes := s.fileNotes(ctx, filepath.ToSlash(name)); notes != "" {
			beside += "\n\n" + notes
		}
	}
	return beside
}

type resolvedReadTarget struct {
	name            string // of a workspace file, "" for any other
	root            *os.Root
	relInRoot       string
	resolved        pathguard.Location // where relInRoot lands in the workspace, symlinks followed
	unlinked        string             // resolved as a path in root
	trackerKey      string
	workspaceRelDir string
	closeAfterRead  bool // a one-time root opened for a single approved file
	oneName         bool // refuse a file with hard links, which a command may have made
	log             bool // of the log directory, where the oldest files go
	denied          *CallOutput
}

// workspaceReadDeny applies deny rules to a workspace read target, both as
// typed and as resolved through symlinks.
func (s *sharedFSState) workspaceReadDeny(ac AgentContext, target resolvedReadTarget) *CallOutput {
	if ac.Authorizer == nil || target.name == "" {
		return nil
	}
	if dec, reason := ac.Authorizer.CheckRead(target.name); dec == agent.DecisionDeny {
		return &CallOutput{Content: readFileErrorPrefix + reason, IsError: true}
	}
	if reason := s.resolvedReadDeny(ac.Authorizer, target.resolved); reason != "" {
		return &CallOutput{Content: readFileErrorPrefix + reason, IsError: true}
	}
	return nil
}

// outsideReadDeny applies deny rules to a path outside the workspace, both as it is spelled
// and where it lands. What a call names may be neither: ~/x, ../x.
func (s *sharedFSState) outsideReadDeny(ctx context.Context, spelled string, loc pathguard.Location) *CallOutput {
	auth := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker).Authorizer
	for _, p := range []string{spelled, loc.Abs} {
		if dec, reason := auth.CheckRead(p); dec == agent.DecisionDeny {
			return &CallOutput{Content: readFileErrorPrefix + reason, IsError: true}
		}
	}
	return nil
}

func deniedTarget(out *CallOutput) resolvedReadTarget {
	return resolvedReadTarget{denied: out}
}

func (t *readFileTool) resolveReadRoot(
	ctx context.Context,
	ac AgentContext,
	rawPath string,
) (resolvedReadTarget, error) {
	localTarget, displayAbs, resolvedAbs, needsPrompt := t.resolveReadRootLocal(ctx, rawPath)
	if !needsPrompt {
		return localTarget, nil
	}

	extDir := filepath.Dir(resolvedAbs)
	scope, denied, err := t.state.askToRead(ctx, ac, displayAbs, resolvedAbs)
	if err != nil {
		return resolvedReadTarget{}, fmt.Errorf("read_file %s: %w", displayAbs, err)
	}
	if denied != nil {
		return deniedTarget(denied), nil
	}
	if now, _, _, _ := t.resolveReadRootLocal(ctx, rawPath); now.denied != nil { // by a rule made while the question was open
		return now, nil
	}
	// A directory with secrets is never open as a whole.
	if scope == ui.ReadDirectory && (ac.Authorizer == nil || ac.Authorizer.AllowReadDir(extDir) == nil) {
		return t.state.openExternalReadTarget(extDir, filepath.Base(resolvedAbs), resolvedAbs), nil
	}
	once := openOneTimeReadTarget(extDir, filepath.Base(resolvedAbs))
	once.trackerKey, once.resolved = localTarget.trackerKey, localTarget.resolved // of a file in the workspace, which may be edited then
	return once, nil
}

// askToRead has the user, or what decides for them, agree to the read of a file outside the
// workspace or of a home secret in it. denied is the answer when it must not be read.
func (s *sharedFSState) askToRead(ctx context.Context, ac AgentContext, displayAbs, resolvedAbs string) (scope ui.ReadScope, denied *CallOutput, err error) {
	if ac.Authorizer != nil {
		allow, refusal := ac.Authorizer.AutoRead(resolvedAbs)
		if refusal != "" {
			return ui.ReadDenied, &CallOutput{Content: readFileErrorPrefix + refusal, Summary: "denied", IsError: true}, nil
		}
		if allow {
			return ui.ReadFileOnly, nil, nil
		}
	}
	req := ui.ExternalReadPrompt{
		AgentName: ac.Name, TargetPath: displayAbs, Directory: filepath.Dir(resolvedAbs), Secret: ac.Authorizer.HomeSecret(resolvedAbs),
	}
	what := "read_file outside workspace requires approval: "
	if req.Secret {
		what = "read_file of private data requires approval: "
	}
	s.hooks.NotifyApprovalNeeded(ctx, what+displayAbs)
	scope, promptErr := s.approver.ApproveExternalRead(ctx, req)
	if why, ok := errors.AsType[ui.ReadRefusal](promptErr); ok {
		return ui.ReadDenied, externalReadRefusal(string(why)), nil
	}
	switch {
	case promptErr != nil:
		return ui.ReadDenied, nil, fmt.Errorf("approval: %w", promptErr)
	case scope != ui.ReadFileOnly && scope != ui.ReadDirectory:
		return ui.ReadDenied, externalReadRefusal(""), nil
	}
	return scope, nil, nil
}

// externalReadRefusal is the answer for a read outside that was refused. Without a
// reason it was a person's bare "no", which ends the turn.
func externalReadRefusal(why string) *CallOutput {
	out := &CallOutput{Content: "external file read was not approved", IsError: true, UserRejected: true, Feedback: why}
	if why != "" {
		out.Content += "; feedback: " + why
	}
	return out
}

// workspaceTarget opens the file called name through the root that holds it,
// after checking the cleaned path, which is what *os.Root opens.
func (s *sharedFSState) workspaceTarget(name, display string) resolvedReadTarget {
	loc, denied := s.checkReadable(name)
	if denied != nil {
		return deniedTarget(denied)
	}
	if !loc.InWorktree {
		// A link from the worktree may lead to an added directory, or back.
		if other, ok := s.fileName(loc.Abs); ok && other != name {
			return s.workspaceTarget(other, display)
		}
		return deniedTarget(&CallOutput{Content: fmt.Sprintf("read_file %s: path escapes the workspace", display), IsError: true})
	}
	relDir := filepath.ToSlash(filepath.Dir(name))
	if relDir == "." || filepath.IsAbs(name) { // the rule files of an added directory are data
		relDir = ""
	}
	root, rel := s.at(name)
	unlinked := ""
	if top, err := root.Stat("."); err == nil {
		unlinked, _ = pathguard.BelowByIdentity(top, loc.Abs)
	}
	return resolvedReadTarget{
		name:            name,
		root:            root,
		relInRoot:       rel,
		resolved:        loc,
		unlinked:        unlinked,
		trackerKey:      s.trackerKeyForRel(name),
		workspaceRelDir: relDir,
	}
}

func (t *readFileTool) resolveReadRootLocal(ctx context.Context, rawPath string) (target resolvedReadTarget, displayAbs, resolvedAbs string, needsPrompt bool) {
	st := t.state
	rawPath = st.fromHome(rawPath)
	if below, ok := strings.CutPrefix(rawPath, "$TMPDIR/"); ok && st.ws.SandboxTmpDir != "" {
		rawPath = filepath.Join(st.ws.SandboxTmpDir, below)
	} else if moved, made, _ := tmpInside(rawPath, st.ws.SandboxTmpDir); made { // a command wrote to /tmp
		rawPath = moved
	}

	// 1. Relative path without leading "../": confined to the workspace root.
	if !filepath.IsAbs(rawPath) {
		cleaned := filepath.Clean(rawPath)
		if cleaned != ".." && !strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			cleaned, _ = st.fileName(cleaned)
			return t.unlessSecret(ctx, st.workspaceTarget(cleaned, rawPath))
		}
		rawPath = filepath.Join(st.ws.WorktreeRoot, cleaned)
	}

	displayAbs = filepath.Clean(rawPath)
	loc, denied := st.checkReadable(displayAbs)
	if denied == nil {
		denied = st.outsideReadDeny(ctx, displayAbs, loc)
	}
	if denied != nil {
		return deniedTarget(denied), "", "", false
	}

	// 2. Overflow logs and what commands left in $TMPDIR, both below
	// ~/.kode/projects/<repo-id>/tmp/, are readable via their own roots.
	if loc.InKodeHome {
		open, dir, ours := st.getOrOpenTmpRoot, st.ws.TmpDir, true
		if inTmpDir(st.ws.SandboxTmpDir, loc.Abs) {
			dir, ours = st.ws.SandboxTmpDir, false
			open = func() (*os.Root, error) { return st.openAndCacheExternalRoot(sandbox.CanonicalOrClean(dir)) }
		}
		tmpRoot, openErr := open()
		if openErr != nil {
			return deniedTarget(&CallOutput{Content: "open tmp root: " + openErr.Error(), IsError: true}), "", "", false
		}
		rel, relErr := filepath.Rel(sandbox.CanonicalOrClean(dir), loc.Abs)
		if relErr != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return deniedTarget(&CallOutput{Content: "invalid tmp path", IsError: true}), "", "", false
		}
		return resolvedReadTarget{root: tmpRoot, relInRoot: rel, oneName: !ours, log: ours}, "", "", false
	}

	// 3. Absolute path inside the workspace goes through the root that holds it.
	if loc.InWorktree || st.addedDirOf(loc.Abs) != nil {
		rel, ok := st.fileName(displayAbs)
		if !ok {
			return deniedTarget(&CallOutput{Content: "invalid workspace path", IsError: true}), "", "", false
		}
		return t.unlessSecret(ctx, st.workspaceTarget(rel, rawPath))
	}

	// 4. External path: read the resolved file, never a symlink on the way.
	resolvedAbs = loc.Abs
	if cached := st.lookupExternalRoot(filepath.Dir(resolvedAbs)); cached != nil && !strings.HasPrefix(filepath.Base(resolvedAbs), ".") {
		return resolvedReadTarget{
			root:       cached,
			relInRoot:  filepath.Base(resolvedAbs),
			trackerKey: resolvedAbs,
		}, "", "", false
	}

	if !ui.CanAsk(ctx, st.approver) {
		return deniedTarget(&CallOutput{
			Content: fmt.Sprintf("reading external file %s requires interactive approval", displayAbs),
			IsError: true,
		}), "", "", false
	}
	return resolvedReadTarget{}, displayAbs, resolvedAbs, true
}

// unlessSecret returns target, a file of the workspace, as one that may be read, or as one
// to ask about like a file outside, when it lies where the home of the user has its secrets.
// What is shown then is where it lies, and not a link that leads there.
func (t *readFileTool) unlessSecret(ctx context.Context, target resolvedReadTarget) (_ resolvedReadTarget, displayAbs, resolvedAbs string, needsPrompt bool) {
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	if target.denied != nil || !ac.Authorizer.HomeSecret(target.resolved.Abs) {
		return target, "", "", false
	}
	denied := t.state.workspaceReadDeny(ac, target)
	if denied == nil && !ui.CanAsk(ctx, t.state.approver) {
		denied = &CallOutput{Content: fmt.Sprintf("reading %s, which holds private data of the user, requires interactive approval", target.name), IsError: true}
	}
	if denied != nil {
		return deniedTarget(denied), "", "", false
	}
	return target, target.resolved.Abs, target.resolved.Abs, true
}

// openOneTimeReadTarget opens extDir for a single read that is not remembered:
// the caller closes the root right after reading fileName.
func openOneTimeReadTarget(extDir, fileName string) resolvedReadTarget {
	r, err := os.OpenRoot(extDir)
	if err != nil {
		return deniedTarget(&CallOutput{Content: "open external directory: " + err.Error(), IsError: true})
	}
	return resolvedReadTarget{root: r, relInRoot: fileName, unlinked: fileName, closeAfterRead: true}
}

func (s *sharedFSState) openExternalReadTarget(extDir, fileName, canonAbs string) resolvedReadTarget {
	extRoot, err := s.openAndCacheExternalRoot(extDir)
	if err != nil {
		return deniedTarget(&CallOutput{Content: "open external directory: " + err.Error(), IsError: true})
	}
	return resolvedReadTarget{
		root:       extRoot,
		relInRoot:  fileName,
		trackerKey: canonAbs,
	}
}

func (s *sharedFSState) getOrOpenTmpRoot() (*os.Root, error) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if s.tmpRoot != nil {
		return s.tmpRoot, nil
	}
	if err := os.MkdirAll(s.ws.TmpDir, 0o700); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(s.ws.TmpDir)
	if err != nil {
		return nil, err
	}
	s.tmpRoot = r
	return r, nil
}

func (s *sharedFSState) lookupExternalRoot(canonDir string) *os.Root {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	return s.externalRoots[canonDir]
}

func (s *sharedFSState) openAndCacheExternalRoot(canonDir string) (*os.Root, error) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if existing, ok := s.externalRoots[canonDir]; ok {
		return existing, nil
	}
	r, err := os.OpenRoot(canonDir)
	if err != nil {
		return nil, err
	}
	s.externalRoots[canonDir] = r
	return r, nil
}

// tookItsPlace is why a file is not read that is another one than lies at its path. What saves a file
// puts a new one there, so it happens by itself between the opening and the look: openTries is how often
// both are done. A name that leads somewhere else by then is refused each time.
const (
	tookItsPlace = "another file took its place while it was opened"
	openTries    = 5
)

func readRegularFileViaRoot(target resolvedReadTarget, displayPath string) (data []byte, failed *CallOutput) {
	for try, moved := 0, true; moved && try < openTries; try++ {
		data, failed, moved = readOpenedFile(target, displayPath)
	}
	return data, failed
}

// readOpenedFile opens and reads the file once. moved says that another one lies at its path by then.
func readOpenedFile(target resolvedReadTarget, displayPath string) (data []byte, failed *CallOutput, moved bool) {
	f, err := target.root.OpenFile(target.relInRoot, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		why := cannotRead(err)
		if target.log && errors.Is(err, fs.ErrNotExist) {
			why = logGone + ". Run the command again if you need what it printed"
		}
		return nil, &CallOutput{
			Content: fmt.Sprintf("read_file %s: %s", displayPath, why),
			IsError: true,
		}, false
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, &CallOutput{
			Content: fmt.Sprintf("stat %s: %v", displayPath, err),
			IsError: true,
		}, false
	}
	if info.IsDir() {
		return nil, &CallOutput{
			Content: fmt.Sprintf("read_file %s: path is a directory (use glob to list files)", displayPath),
			IsError: true,
		}, false
	}
	if target.oneName && pathguard.HasSecondName(info) {
		return nil, &CallOutput{Content: fmt.Sprintf("read_file %s: refusing to read a file with hard links from a tmp directory", displayPath), IsError: true}, false
	}
	if !info.Mode().IsRegular() {
		return nil, &CallOutput{
			Content: fmt.Sprintf("read_file %s: refusing to read non-regular file (%s)", displayPath, info.Mode().Type()),
			IsError: true,
		}, false
	}
	if (target.name != "" || target.closeAfterRead) && !pathguard.LiesAt(target.root, target.unlinked, info) {
		return nil, &CallOutput{
			Content: fmt.Sprintf("read_file %s: %s; call it again", displayPath, tookItsPlace),
			IsError: true,
		}, true
	}
	if info.Size() > maxReadableFileBytes {
		return nil, &CallOutput{
			Content: fmt.Sprintf("read_file %s: file size %d bytes exceeds %d MiB limit; %s", displayPath, info.Size(), maxReadableFileBytes>>20, readsHuge),
			IsError: true,
		}, false
	}

	data, err = io.ReadAll(io.LimitReader(f, maxReadableFileBytes+1))
	if err != nil {
		return nil, &CallOutput{
			Content: fmt.Sprintf("read_file %s: %v", displayPath, err),
			IsError: true,
		}, false
	}
	if int64(len(data)) > maxReadableFileBytes {
		return nil, &CallOutput{
			Content: fmt.Sprintf("read_file %s: file exceeds %d MiB limit", displayPath, maxReadableFileBytes>>20),
			IsError: true,
		}, false
	}
	return data, nil, false
}

func formatNumberedSlice(displayPath, content string, reqStart, reqEnd int) (text, summary string, whole bool) {
	text, first, last, total := NumberedLines(displayPath, content, reqStart, reqEnd, maxReadLineBytes)
	switch {
	case content == "":
		return text, displayPath + " (0 lines)", true
	case last == 0:
		return text, displayPath + " (past EOF)", false
	}
	return text, fmt.Sprintf("%s:%d-%d", displayPath, first, last), first == 1 && last == total
}

// cutLine shortens a line that is over limit bytes, and says so in it: what is
// shown must not be taken for the line.
func cutLine(line string, limit int) (string, bool) {
	if len(line) <= limit {
		return line, false
	}
	shown := textutil.TruncateUTF8(line, limit)
	return fmt.Sprintf("%s ... [line truncated: %d of %d bytes shown]", shown, len(shown), len(line)), true
}

// holdsNUL reports whether content is that of a binary file, by its start.
func holdsNUL(content string) bool {
	return strings.IndexByte(content[:min(len(content), binarySniffBytes)], 0) >= 0
}

// areSmall reports whether lines, cut at lineBytes and numbered, are within
// smallReadBytes.
func areSmall(lines []string, lineBytes int) bool {
	size := 0
	for _, line := range lines {
		if size += len("100\t\n") + min(len(line), lineBytes); size > smallReadBytes {
			return false
		}
	}
	return true
}

// NumberedLines shows the lines of content from reqStart to reqEnd as read_file
// does, within its limits, and says how to read on. Lines over lineBytes are cut,
// where 0 leaves them whole up to the limit of one call. first and last are the
// lines shown, 0 for none, of total.
func NumberedLines(displayPath, content string, reqStart, reqEnd, lineBytes int) (text string, first, last, total int) {
	lineBytes = cmp.Or(lineBytes, maxReadOutputBytes)
	if content == "" {
		return fmt.Sprintf("file: %s (empty, 0 lines)", displayPath), 0, 0, 0
	}

	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	lines := strings.Split(normalized, "\n")
	total = len(lines)

	start := max(1, reqStart)
	if start > total {
		return fmt.Sprintf("file: %s (total %d lines; start_line %d is past EOF)", displayPath, total, start), 0, 0, total
	}

	end, window := min(max(reqEnd, start), total), maxReadLineWindow
	if reqEnd <= 0 {
		end, window = total, defaultReadLineWindow
	}
	if !areSmall(lines[start-1:end], lineBytes) {
		end = min(end, start+window-1)
	}

	var body strings.Builder
	cutLines, budgetHit := false, false
	last = start - 1
	for lineNo := start; lineNo <= end; lineNo++ {
		line, cut := cutLine(lines[lineNo-1], lineBytes)
		cutLines = cutLines || cut
		entry := fmt.Sprintf("%d\t%s", lineNo, line)
		if lineNo > start && body.Len()+1+len(entry) > maxReadOutputBytes {
			budgetHit = true
			break
		}
		if lineNo > start {
			body.WriteByte('\n')
		}
		body.WriteString(entry)
		last = lineNo
	}

	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "file: %s (lines %d-%d of %d)\n", displayPath, start, last, total)
	b.WriteString(body.String())
	switch {
	case budgetHit:
		_, _ = fmt.Fprintf(&b, "\n... [output reached the %d KiB read budget; %d more lines; pass start_line=%d to continue]", maxReadOutputBytes>>10, total-last, last+1)
	case last < total:
		_, _ = fmt.Fprintf(&b, "\n... [%d more lines; pass start_line=%d to continue]", total-last, last+1)
	}
	if cutLines {
		_, _ = fmt.Fprintf(&b, "\n[lines longer than %d bytes were cut; use grep with a narrower pattern to see the rest of such a line]", lineBytes)
	}
	return b.String(), start, last, total
}
