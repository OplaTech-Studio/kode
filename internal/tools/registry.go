package tools

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultMaxInlineBytes = 32 * 1024
	defaultMaxInlineLines = 300
	keepHeadLines         = 40
	keepTailLines         = 40
	maxDiagnosticLines    = 40

	// smallOutputBytes is up to where an output is shown however many lines it has: a
	// model that gets 80 of 340 short lines asks once more, which costs more.
	smallOutputBytes = 8 << 10
)

// TruncatorOptions configures Smart Output Truncation thresholds.
type TruncatorOptions struct {
	MaxBytes int
	MaxLines int
	TmpDir   string
}

// Truncator condenses oversized tool outputs while preserving compiler/test failure
// diagnostics and writing the full untruncated log into ~/.kode/projects/<repo-id>/tmp/logs/.
type Truncator struct {
	maxBytes int
	maxLines int
	tmpDir   string
}

// NewTruncator creates a Smart Output Truncator.
func NewTruncator(opts TruncatorOptions) *Truncator {
	maxB := opts.MaxBytes
	if maxB <= 0 {
		maxB = defaultMaxInlineBytes
	}
	maxL := opts.MaxLines
	if maxL <= 0 {
		maxL = defaultMaxInlineLines
	}
	return &Truncator{
		maxBytes: maxB,
		maxLines: maxL,
		tmpDir:   opts.TmpDir,
	}
}

// Truncate returns content unchanged when within inline limits; otherwise writes the
// full content to tmpDir and returns head + salient error lines + tail + saved log path.
func (t *Truncator) Truncate(toolName, content string) string {
	return t.truncate(toolName, content, smallOutputBytes)
}

// TruncateText is Truncate for a text that is as useful in the middle as at its ends,
// such as a page, a skill or a file: the number of its lines does not matter.
func (t *Truncator) TruncateText(toolName, content string) string {
	return t.truncate(toolName, content, math.MaxInt)
}

// maxScannedLines is how many lines of a long output are looked through for errors: of a command
// that wrote without end those near its beginning and its end, as a million of them kept a slow
// machine busy for a minute, and who waited for the command with it.
const maxScannedLines = 50_000

// truncate cuts a content that has too many bytes, or more than small and too many
// lines.
func (t *Truncator) truncate(toolName, content string, small int) string {
	if t == nil || len(content) <= min(small, t.maxBytes) {
		return content
	}
	lines := strings.Split(content, "\n")
	if len(content) <= t.maxBytes && len(lines) <= t.maxLines {
		return content
	}

	savedPath := saveLog(t.tmpDir, toolName, content)

	headCount := min(keepHeadLines, max(5, t.maxLines/3))
	tailCount := min(keepTailLines, max(5, t.maxLines/3))
	if headCount+tailCount >= len(lines) {
		// Single huge line (e.g. minified bundle): slice on UTF-8 rune boundaries safely.
		prefix := textutil.TruncateUTF8(content, min(len(content), t.maxBytes/2))
		suffix := ""
		if len(content) > t.maxBytes {
			suffix = textutil.TailUTF8(content, t.maxBytes/4)
		}
		return formatByteTruncation(prefix, suffix, len(content), savedPath)
	}

	head := lines[:headCount]
	middle := lines[headCount : len(lines)-tailCount]
	tail := lines[len(lines)-tailCount:]
	if page := pageBefore(lines, len(lines)-tailCount); page != "" && toolName == "web_fetch" { // of a PDF
		tail = slices.Concat([]string{page}, tail)
	}

	salient := salientLines(lines, headCount, len(lines)-tailCount)
	trailer := formatTruncationTrailer(len(middle), len(content), savedPath)
	out := joinTruncated(head, tail, salient, len(middle), 512) + trailer
	// Long lines are cut shorter until what is left fits too.
	for lineBytes := 256; len(out) > t.maxBytes && lineBytes >= 64; lineBytes /= 2 {
		out = joinTruncated(head, tail, salient, len(middle), lineBytes) + trailer
	}
	return out
}

// salientLines are those of lines[from:to] that say what went wrong. Of too many the first and
// the last are kept: what broke first often breaks the rest, and the end says what it came to.
func salientLines(lines []string, from, to int) []string {
	var found []int
	for at := from; at < to; at++ {
		if at == from+maxScannedLines/2 && to-from > maxScannedLines {
			at = to - maxScannedLines/2
		}
		if agent.DiagnosticLine.MatchString(lines[at]) || saysWhyTestFailed(lines, at) {
			found = append(found, at)
		}
	}
	more := len(found) - maxDiagnosticLines
	out := make([]string, 0, maxDiagnosticLines+1)
	for i, at := range found {
		switch {
		case more > 0 && i == maxDiagnosticLines/2:
			out = append(out, fmt.Sprintf("  ... [%d more of them] ...", more))
		case more > 0 && i > maxDiagnosticLines/2 && i < maxDiagnosticLines/2+more:
		default:
			out = append(out, fmt.Sprintf("  [line %d] %s", at+1, truncateSingleLine(lines[at], 240)))
		}
	}
	return out
}

var goTestLine = regexp.MustCompile(`_test\.go:\d+:`)

// saysWhyTestFailed reports whether lines[at] is of a Go test beside the line that it
// failed. The others are what tests that pass have logged.
func saysWhyTestFailed(lines []string, at int) bool {
	const beside = 4
	return goTestLine.MatchString(lines[at]) && slices.ContainsFunc(lines[max(0, at-beside):min(len(lines), at+beside+1)], func(line string) bool {
		return strings.Contains(line, "--- FAIL")
	})
}

// joinTruncated puts the parts of a long output together, with each line of
// head and tail cut to lineBytes.
func joinTruncated(head, tail, salient []string, omitted, lineBytes int) string {
	var b strings.Builder
	for _, l := range head {
		b.WriteString(truncateSingleLine(l, lineBytes))
		b.WriteByte('\n')
	}
	_, _ = fmt.Fprintf(&b, "\n... [%d lines omitted] ...\n", omitted)
	if len(salient) > 0 {
		b.WriteString("salient diagnostics from omitted region:\n")
		for _, s := range salient {
			b.WriteString(s)
			b.WriteByte('\n')
		}
	}
	b.WriteByte('\n')
	for i, l := range tail {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(truncateSingleLine(l, lineBytes))
	}
	return b.String()
}

// logLimit bounds the log directory of a project. A team with a noisy test suite writes
// gigabytes in a night. The parts of conversations go last, as nothing else has them.
var logLimit = DirLimit{
	Most: 512 << 20, Young: 10 * time.Minute, Full: 2 << 30,
	Last: func(name string) bool { return strings.HasPrefix(name, conversationLabel) },
}

// logGone is why a log that a conversation names is not there.
const logGone = "the log was removed: kode keeps the logs of a project for 30 days and as long as they take less than 512 MiB, and the oldest go first"

// TrimLogs keeps the log directory dir within its limit.
func TrimLogs(dir string, now time.Time) { TrimDir(dir, logLimit, now) }

// saveLog writes content to a new file in the log directory dir, whose name
// begins with label and cannot be guessed, and returns its path, "" when it could
// not. kode runs outside the sandbox, so the write must never follow a symlink:
// the file is created through an *os.Root with O_EXCL|O_NOFOLLOW, and dir and its
// parent must be real directories.
func saveLog(dir, label, content string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if info, err := os.Lstat(d); err != nil || !info.IsDir() {
			return ""
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()

	filename := fmt.Sprintf("%s-%d-%s.log", sanitizeLabel(label), time.Now().UnixMilli(), rand.Text()[:16])
	f, err := root.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return ""
	}
	_, writeErr := f.WriteString(content)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = root.Remove(filename)
		return ""
	}
	// Somebody has to notice when there is too much. Looking each time is dear with
	// thousands of files, and a count is none with many processes, so each byte has the
	// same chance to have it looked at: on average that is done once in an eighth of the limit.
	if mathrand.Int64N(logLimit.Most/8) < int64(len(content)) {
		TrimLogs(dir, time.Now())
	}
	return filepath.Join(dir, filename)
}

func sanitizeLabel(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		}
	}
	if b.Len() == 0 {
		return "tool"
	}
	return b.String()
}

func truncateSingleLine(line string, maxBytes int) string {
	return textutil.Cut(line, maxBytes, "... [line truncated]")
}

func formatByteTruncation(prefix, suffix string, totalBytes int, savedPath string) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString("\n... [bytes omitted] ...\n")
	if suffix != "" {
		b.WriteString(suffix)
	}
	b.WriteString(formatTruncationTrailer(0, totalBytes, savedPath))
	return b.String()
}

func formatTruncationTrailer(omittedLines, totalBytes int, savedPath string) string {
	if savedPath != "" {
		return fmt.Sprintf(
			"\n[output truncated: omitted %d lines (%d total bytes); full log saved to %s — use read_file with start_line/end_line to inspect]",
			omittedLines,
			totalBytes,
			savedPath,
		)
	}
	return fmt.Sprintf("\n[output truncated: omitted %d lines (%d total bytes)]", omittedLines, totalBytes)
}

// Registry maintains registered tools in deterministic alphabetical order (preserving
// Prompt Cache invariance) and applies Smart Output Truncation on Execute.
type Registry struct {
	mu        sync.RWMutex
	tools     map[string]Tool
	truncator *Truncator
	selection *Selection
	leftOut   []Tool // MCP tools the selection turned away
	fsState   *sharedFSState
	closers   []func() error

	screenNote string
	watch      func(agentName, tool string, args json.RawMessage, out CallOutput)
}

// SetWatch has fn told of each call of a tool, by any agent, once it is over. It may run several at
// once. It is set before the first call.
func (r *Registry) SetWatch(fn func(agentName, tool string, args json.RawMessage, out CallOutput)) {
	r.watch = fn
}

// NewRegistry constructs an empty tool Registry.
func NewRegistry(truncator *Truncator) *Registry {
	return &Registry{
		tools:     make(map[string]Tool),
		truncator: truncator,
	}
}

// NewCoreRegistry constructs a Registry preloaded with kode's built-in
// workspace tools: file reading, editing and writing, glob and grep search,
// bash, and ask_user.
func NewCoreRegistry(opts CoreOptions) (*Registry, error) {
	if opts.WorkspaceRoot == nil {
		return nil, errors.New("tools: WorkspaceRoot (*os.Root) is required")
	}
	st, err := newSharedFSState(opts)
	if err != nil {
		return nil, err
	}

	truncOpts := opts.Truncator
	if truncOpts.TmpDir == "" {
		truncOpts.TmpDir = opts.Workspace.TmpDir
	}
	reg := NewRegistry(NewTruncator(truncOpts))
	reg.screenNote = opts.ScreenNote
	reg.fsState = st
	reg.selection = opts.Selection
	reg.closers = append(reg.closers, st.Close)

	coreTools := []Tool{
		readsSkills(st, newReadFileTool),
		newEditFileTool(st),
		newWriteFileTool(st),
		newNotebookEditTool(st),
		newDeleteFileTool(st),
		newMoveFileTool(st),
		readsSkills(st, newGlobTool),
		readsSkills(st, newGrepTool),
		newShellTool(st),
		newBashOutputTool(st),
		newBashKillTool(st),
		newTerminalStartTool(st),
		newTerminalTypeTool(st),
		newAskUserTool(st),
		newTodoWriteTool(st),
		newWebFetchTool(st),
	}
	if opts.Config.Web.Search.Enabled() {
		coreTools = append(coreTools, newWebSearchTool(st))
	}
	for _, tl := range coreTools {
		if regErr := reg.Register(tl); regErr != nil {
			_ = reg.Close()
			return nil, regErr
		}
	}
	// Not through Register: the flags choose what can be found, not the finder.
	reg.tools[agent.ToolSearchName] = &toolSearchTool{reg}
	reg.tools[agent.UseToolName] = &useToolTool{reg}
	return reg, nil
}

// Register adds t to the registry, rejecting duplicate or empty names. A tool
// the session does not offer is left out: calling it is an unknown tool.
func (r *Registry) Register(t Tool) error {
	if t == nil {
		return errors.New("tools: cannot register nil tool")
	}
	name, own := toolNames(t)
	if name == "" {
		return errors.New("tools: tool name must not be empty")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.selection.offers(name, own) {
		if PackOf(name) == config.PackMCP {
			r.leftOut = append(r.leftOut, t)
		}
		return nil
	}
	if _, exists := r.tools[name]; exists {
		return fmt.Errorf("tools: duplicate tool registration %q", name)
	}
	r.tools[name] = t
	return nil
}

// RegisterProvider registers all tools returned by p.
func (r *Registry) RegisterProvider(ctx context.Context, p Provider) error {
	list, err := p.Tools(ctx)
	if err != nil {
		return err
	}
	for _, t := range list {
		if err := r.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceToolsByPrefix atomically removes existing tools whose names start with
// prefix and registers list (each of which must also start with prefix and must
// not collide with any non-prefixed tool). Call only at session start or /clear
// so the active session's frozen prefix is never mutated mid-session.
func (r *Registry) ReplaceToolsByPrefix(prefix string, list []Tool) error {
	if prefix == "" {
		return errors.New("tools: prefix must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	seen := make(map[string]bool, len(list))
	for _, t := range list {
		if t == nil {
			return errors.New("tools: cannot register nil tool")
		}
		name := strings.TrimSpace(t.Spec().Name)
		if !strings.HasPrefix(name, prefix) {
			return fmt.Errorf("tools: %q does not start with required prefix %q", name, prefix)
		}
		if seen[name] {
			return fmt.Errorf("tools: duplicate tool registration %q", name)
		}
		if _, exists := r.tools[name]; exists && !strings.HasPrefix(name, prefix) {
			return fmt.Errorf("tools: %q collides with existing tool", name)
		}
		seen[name] = true
	}

	for name := range r.tools {
		if strings.HasPrefix(name, prefix) {
			delete(r.tools, name)
		}
	}
	for _, t := range list {
		if name, own := toolNames(t); r.selection.offers(name, own) {
			r.tools[name] = t
		}
	}
	return nil
}

// UnmatchedMCPEntries returns the MCP entries of --tools, --allowed-tools and
// --disallowed-tools that matched no tool of a connected server.
func (r *Registry) UnmatchedMCPEntries() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.selection == nil {
		return nil
	}
	known := slices.AppendSeq(slices.Clone(r.leftOut), maps.Values(r.tools))
	idle := func(entries []string, covers func(entry, name, own string) bool) []string {
		return slices.DeleteFunc(slices.Clone(entries), func(e string) bool {
			return !strings.HasPrefix(e, mcpToolPrefix) || slices.ContainsFunc(known, func(t Tool) bool {
				name, own := toolNames(t)
				return covers(e, name, own)
			})
		})
	}
	return slices.Concat(idle(r.selection.allowed, allowsTool), idle(r.selection.disallowed, disallowsTool))
}

// AddHookSecrets registers additional secret literals (for example from
// .mcp.json) so hook payloads and warnings scrub them alongside config secrets.
func (r *Registry) AddHookSecrets(secrets ...config.Secret) {
	if r == nil || r.fsState == nil || r.fsState.hooks == nil {
		return
	}
	r.fsState.hooks.addSecrets(secrets...)
}

// Get looks up a registered tool by exact name.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// SetSession binds the active session ID lookup used in lifecycle hook stdin payloads.
func (r *Registry) SetSession(fn func() string) {
	if r == nil || r.fsState == nil || r.fsState.hooks == nil {
		return
	}
	r.fsState.hooks.SetSession(fn)
}

// LifecycleHooks returns the agent.LifecycleHooks runner backed by this registry's hook executor.
func (r *Registry) LifecycleHooks() agent.LifecycleHooks {
	if r == nil || r.fsState == nil || r.fsState.hooks == nil {
		return nil
	}
	return r.fsState.hooks
}

// RunSessionStart executes matching SessionStart hooks and returns any tagged
// untrusted additionalContext to queue on the session (never mutating the frozen prefix).
func (r *Registry) RunSessionStart(ctx context.Context, source string) (string, error) {
	if r == nil || r.fsState == nil || r.fsState.hooks == nil {
		return "", nil
	}
	return r.fsState.hooks.SessionStart(ctx, source)
}

// NotifyApprovalNeeded fires Notification (notification_type="approval_needed") hooks.
func (r *Registry) NotifyApprovalNeeded(ctx context.Context, message string) {
	if r == nil || r.fsState == nil || r.fsState.hooks == nil {
		return
	}
	r.fsState.hooks.NotifyApprovalNeeded(ctx, message)
}

// callable is Get for a call: tool_search and use_tool are unknown tools while
// nothing is deferred, as Specs has it.
func (r *Registry) callable(name string) (Tool, bool) {
	t, ok := r.Get(name)
	return t, ok && (!isFinder(t) || len(r.DeferredSpecs()) > 0)
}

// Execute invokes the named tool with PreToolUse / PostToolUse lifecycle hooks,
// strict pre-hook deny ordering, updated_input re-authorization, and Smart Output Truncation.
func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage) (CallOutput, error) {
	args = inOurNames(name, args)
	out, err := r.execute(ctx, name, args)
	if r.watch != nil && err == nil && r.fsState != nil {
		r.watch(AgentFromContext(ctx, r.fsState.defaultAuth, r.fsState.defaultTracker).Name, name, args, out)
	}
	return out, err
}

func (r *Registry) execute(ctx context.Context, name string, args json.RawMessage) (CallOutput, error) {
	t, ok := r.callable(name)
	if !ok {
		return CallOutput{
			Content: fmt.Sprintf("unknown tool %q", name),
			IsError: true,
		}, nil
	}

	if r.fsState == nil || r.fsState.hooks == nil || agent.MemoryRecallFromContext(ctx) != nil || inHookExecution(ctx) {
		return r.executeWithoutHooks(ctx, t, name, args)
	}
	return r.executeWithHooks(ctx, t, name, args)
}

func (r *Registry) executeWithoutHooks(ctx context.Context, t Tool, name string, args json.RawMessage) (CallOutput, error) {
	out, err := t.Execute(ctx, args)
	if err != nil {
		return out, err
	}
	if name != "read_file" && r.truncator != nil {
		out.Content = r.truncator.Truncate(name, out.Content)
	}
	return out, nil
}

func (r *Registry) executeWithHooks(ctx context.Context, t Tool, name string, args json.RawMessage) (CallOutput, error) {
	// 1. Evaluate non-interactive deny rules BEFORE PreToolUse: a hook can never
	// widen permissions or override a deny rule.
	if denied := denial(ctx, t, args); denied != nil {
		return *denied, nil
	}

	ctx = withOwnName(ctx, t)
	ac := AgentFromContext(ctx, r.fsState.defaultAuth, r.fsState.defaultTracker)
	ev, _ := agent.ToolEventFromContext(ctx)

	// 2. Run PreToolUse hooks (before any interactive approval dialog).
	preDec, preErr := r.fsState.hooks.PreToolUse(ctx, ac.Name, name, ev.CallID, args)
	if preErr != nil {
		return CallOutput{}, preErr
	}
	if preDec.Blocked {
		return CallOutput{
			Content: preDec.Reason,
			Summary: preDec.Summary,
			IsError: true,
			HeldBy:  HeldByHook,
		}, nil
	}
	args, refused := reauthorizeUpdatedInput(ctx, t, args, preDec.UpdatedInput)
	if refused != nil {
		return markRewrittenCall(*refused, args, preDec.UpdatedInput), nil
	}

	if preDec.ForceAsk != "" && !handlesHookAsk(name) {
		refused, err := r.confirmHookAsk(ctx, name, args, preDec.ForceAsk)
		if err != nil {
			return CallOutput{}, err
		}
		if refused != nil {
			return markRewrittenCall(*refused, args, preDec.UpdatedInput), nil
		}
	}

	out, err := r.runToolWithHookAsk(ctx, t, name, args, preDec.ForceAsk)
	if err != nil {
		return out, err
	}
	if out.UserRejected || out.IsError && (out.Summary == "denied" || out.Summary == "approval required") {
		return markRewrittenCall(out, args, preDec.UpdatedInput), nil
	}

	// 3. Run PostToolUse hooks (holding per-path lock for a tool that writes one file so
	// read_file never observes a torn in-place formatter rewrite).
	postCtx, postErr := r.runPostToolUse(ctx, ac, name, ev.CallID, args, out)
	if postErr != nil {
		return CallOutput{}, postErr
	}

	extras := hookContextExtras(preDec.Context, postCtx)
	if len(extras) > 0 {
		out.Content = strings.TrimRight(out.Content, "\n") + "\n\n" + strings.Join(extras, "\n\n")
	}
	out.Content += r.fsState.todos.reminder(ac, name)
	return markRewrittenCall(out, args, preDec.UpdatedInput), nil
}

// markRewrittenCall reports the arguments that actually ran when a hook
// replaced them, both to the UI (tool line) and to the model and the
// saved history (a note in the tool result).
func markRewrittenCall(out CallOutput, args, updatedInput json.RawMessage) CallOutput {
	if len(updatedInput) == 0 {
		return out
	}
	out.RewrittenArgs = args
	note := "[PreToolUse hook rewrote the arguments; the call ran with: " + ui.ClipOneLine(string(args), maxRewrittenArgsNote) + "]"
	out.Content = note + "\n" + out.Content
	return out
}

// reauthorizeUpdatedInput applies hook-supplied arguments and re-checks deny
// rules immediately; t.Execute will also re-evaluate Authorizer and show the
// updated arguments in any approval dialog.
func reauthorizeUpdatedInput(ctx context.Context, t Tool, args, updatedInput json.RawMessage) (json.RawMessage, *CallOutput) {
	if len(updatedInput) == 0 {
		return args, nil
	}
	if denied := denial(ctx, t, updatedInput); denied != nil {
		return updatedInput, denied
	}
	return updatedInput, nil
}

// runToolWithHookAsk executes the tool, handing a hook's ask to a tool that
// has its own dialog and truncating output unless the tool bounds it itself.
func (r *Registry) runToolWithHookAsk(ctx context.Context, t Tool, name string, args json.RawMessage, forceAsk string) (CallOutput, error) {
	// The tool's own dialog sees the hook's ask; a generic confirmation above
	// already answered it for every other tool.
	execCtx := ctx
	if handlesHookAsk(name) {
		execCtx = withHookForceAsk(ctx, forceAsk)
	}
	out, err := t.Execute(execCtx, args)
	if err != nil {
		return out, err
	}
	switch {
	case boundsOwnOutput(name):
	case out.Text || name == "skill" || name == "web_fetch":
		out.Content = r.truncator.TruncateText(name, out.Content)
	default:
		out.Content = r.truncator.Truncate(name, out.Content)
	}
	out.Content += out.Rules
	return out, nil
}

func hookContextExtras(preContext, postContext string) []string {
	var extras []string
	if preContext != "" {
		extras = append(extras, preContext)
	}
	if postContext != "" {
		extras = append(extras, postContext)
	}
	return extras
}

// boundsOwnOutput names the tools whose output has a limit of its own, and is as
// useful in the middle as at its ends.
func boundsOwnOutput(name string) bool {
	return name == "read_file" || name == "read_outline" || name == "semantic_search" || name == "artifact_read"
}

// maxRewrittenArgsNote bounds the rewritten arguments quoted in a tool result.
const maxRewrittenArgsNote = 1024

// handlesHookAsk reports whether a tool turns a PreToolUse "ask" into its own
// approval dialog (with the diff, command, domain, MCP call or debugger
// action), naming the hook's reason next to the policy's so one answer covers
// both. browser_click and debug_break fall back to ConfirmHookAsk when their
// own dialog does not come up. Every other tool gets the generic confirmation
// in confirmHookAsk.
func handlesHookAsk(name string) bool {
	switch name {
	case "bash", "edit_file", "write_file", notebookEditName, "delete_file", "move_file", "lsp_edit", "web_fetch", "web_search",
		"browser_open", "browser_click", "debug_start", "debug_attach", "debug_break", "debug_eval":
		return true
	}
	return strings.HasPrefix(name, "mcp__")
}

// confirmHookAsk runs the generic confirmation for a tool without its own
// hook dialog. It returns nil when the call may run.
func (r *Registry) confirmHookAsk(ctx context.Context, name string, args json.RawMessage, reason string) (*CallOutput, error) {
	_, label := r.Risk(name, args)
	confirmer, _ := r.fsState.approver.(HookAskConfirmer)
	notify := func(msg string) { r.fsState.hooks.NotifyApprovalNeeded(ctx, msg) }
	return ConfirmHookAsk(ctx, confirmer, notify, name, label, reason)
}

func (r *Registry) runPostToolUse(
	ctx context.Context,
	ac AgentContext,
	name, callID string,
	args json.RawMessage,
	out CallOutput,
) (string, error) {
	st := r.fsState
	run := func() (string, error) {
		return st.hooks.PostToolUse(ctx, ac.Name, name, callID, args, out.Content, out.IsError)
	}
	if (name != "edit_file" && name != "write_file" && name != notebookEditName) || out.IsError || !st.hooks.hasMatchingEventHooks(ctx, config.HookPostToolUse, name) {
		return run()
	}
	var target struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(args, &target) != nil {
		return run()
	}
	relPath, trackerKey, pathErr := st.resolveWritableRelPath(target.Path)
	if pathErr != nil {
		return run()
	}

	unlock := st.pathLocks.Lock(trackerKey)
	defer unlock()
	// Only what the hook changes is kode's own. Bytes saved while the lock was
	// free (by the user or another agent) stay unread and unrecorded.
	before, _, _, _ := st.readForWrite(relPath)
	ours := ac.ReadTracker.Matches(trackerKey, sha256Bytes(before))
	extra, err := run()
	if !ours {
		return extra, err
	}
	if after, _, exists, rErr := st.readForWrite(relPath); rErr == nil && exists {
		// Also after Ctrl+C: the hook may have rewritten the file, and rewind
		// must still know those bytes. Only a delivered result counts as read.
		st.checkpoints.recordPostWrite(relPath, after)
		if err == nil {
			st.defaultTracker.madeByKode(trackerKey, before, after)
			ac.ReadTracker.record(trackerKey, after, false)
		}
	}
	return extra, err
}

// Risk returns the RiskLevel and compact UI summary for a registered tool call.
func (r *Registry) Risk(name string, args json.RawMessage) (RiskLevel, string) {
	t, ok := r.Get(name)
	if !ok {
		return RiskExecShell, name
	}
	return t.Risk(inOurNames(name, args))
}

// Close releases any auxiliary *os.Root handles opened during the session.
func (r *Registry) Close() error {
	r.mu.Lock()
	closers := slices.Clone(r.closers)
	r.closers = nil
	r.mu.Unlock()

	var firstErr error
	for _, fn := range closers {
		if err := fn(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type agentExecutorAdapter struct {
	reg *Registry
}

// AsAgentExecutor adapts a tools.Registry to agent.ToolExecutor without introducing
// a package dependency from internal/agent back into internal/tools.
func AsAgentExecutor(reg *Registry) agent.ToolExecutor {
	return agentExecutorAdapter{reg: reg}
}

func (a agentExecutorAdapter) Specs() []llm.ToolSpec {
	return a.reg.Specs()
}

// DeferredSpecs lists what Specs leaves out, for a sub-agent that names its tools.
func (a agentExecutorAdapter) DeferredSpecs() []llm.ToolSpec {
	return a.reg.DeferredSpecs()
}

func (a agentExecutorAdapter) Risk(name string, args json.RawMessage) (agent.ToolRisk, string) {
	lvl, sum := a.reg.Risk(name, args)
	switch lvl {
	case RiskReadOnly:
		return agent.ToolRiskReadOnly, sum
	case RiskEditFile:
		return agent.ToolRiskEditFile, sum
	default:
		return agent.ToolRiskExecShell, sum
	}
}

func (a agentExecutorAdapter) Execute(ctx context.Context, name string, args json.RawMessage) (agent.ToolResult, error) {
	out, err := a.reg.Execute(ctx, name, args)
	if err != nil {
		// Ctrl+C at the question before a call is a no: the call did not start.
		return agent.ToolResult{UserRejected: errors.Is(err, ui.ErrInputInterrupted)}, err
	}
	out = a.reg.withScreenNote(ctx, name, args, out)
	res := agent.ToolResult{
		Content:      out.Content,
		Printed:      out.Printed,
		Screen:       out.Screen,
		Changes:      out.Changes,
		Images:       out.Images,
		Summary:      out.Summary,
		IsError:      out.IsError,
		UserRejected: out.UserRejected,
		Feedback:     out.Feedback,
	}
	if len(out.RewrittenArgs) > 0 {
		res.RewrittenArguments = string(out.RewrittenArgs)
		_, res.RewrittenLabel = a.reg.Risk(name, out.RewrittenArgs)
	}
	return res, nil
}

// BindSubagentScope attaches an isolated ReadTracker and narrowed Authorizer to ctx
// for each spawned sub-agent (explore_codebase or task). A resumed one still
// knows the files it has read.
func BindSubagentScope(ctx context.Context, scope agent.SubagentScope) context.Context {
	reads := NewReadTracker()
	if scope.Carry != nil {
		if kept, ok := (*scope.Carry).(*ReadTracker); ok {
			reads = kept
		}
		*scope.Carry = reads
	}
	parent := scope.Parent
	if parent == "" && scope.IsSubagent {
		if prev, ok := ctx.Value(agentCtxKey{}).(AgentContext); ok {
			parent = cmp.Or(prev.Name, "main")
		} else {
			parent = "main"
		}
	}
	return WithAgentContext(ctx, AgentContext{
		Name:         scope.Name,
		Parent:       parent,
		IsSubagent:   scope.IsSubagent,
		Authorizer:   scope.Authorizer,
		ReadTracker:  reads,
		OnFileChange: scope.OnFileChange,
	})
}
