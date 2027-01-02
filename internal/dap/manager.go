package dap

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxAdapterBinaryBytes  = 256 << 20 // 256 MiB cap when hashing an adapter binary
	maxSourceFileBytes     = 1 << 20   // 1 MiB max source file checked for debug_break
	sourceBinarySniffBytes = 8192

	maxLaunchArgs     = 64
	maxLaunchArgBytes = 4096
	maxEvalExprBytes  = 2048
	maxConditionBytes = 512
	maxBreakpoints    = 64

	maxStackFramesShown = 20
	maxScopesInspected  = 3
	maxVarsPerScope     = 25
	maxEvalChildVars    = 12

	maxFrameNameRunes  = 160
	maxSourcePathRunes = 200
	maxVarNameRunes    = 96
	maxVarTypeRunes    = 96
	maxVarValueRunes   = 320
	maxEvalResultRunes = 2048

	disconnectWait       = 1500 * time.Millisecond
	untrustedDebuggerTag = "untrusted_debugger_output"
)

// Approver gates project debug trust, debug target execution, and debug_eval expressions.
type Approver interface {
	CanAnswer() bool
	ApproveDebug(ctx context.Context, req ui.DebugTrustPrompt) (ui.ApprovalResult, error)
	ApproveDebugStart(ctx context.Context, req ui.DebugStartPrompt) (ui.ApprovalResult, error)
	ApproveDebugEval(ctx context.Context, req ui.DebugEvalPrompt) (ui.ApprovalResult, error)
}

// StartRequest specifies a debug_start launch target.
type StartRequest struct {
	Program string
	Test    string
	Args    []string
}

// EvalRequest specifies a debug_eval expression and optional 0-based frame index.
type EvalRequest struct {
	Expr  string
	Frame *int
}

// AdapterInfo is a debug adapter and its binary; Path is empty when it is not
// installed.
type AdapterInfo struct {
	Name string
	Path string
}

// SessionStatus summarizes the debugger manager state for /debug.
type SessionStatus struct {
	Active       bool
	State        string        // "idle", "running", "paused"
	Adapters     []AdapterInfo // of the session, or all when idle
	Mode         string
	Target       string
	Args         []string
	StopReason   string
	StopLocation string
	StopFunction string
	Locals       []ui.DebugVar
	Breakpoints  []BreakpointInfo
}

// ManagerOptions configures a lazy workspace DAP Manager.
type ManagerOptions struct {
	Config           config.Config
	Workspace        config.WorkspacePaths
	WorkspaceRoot    *os.Root
	Authorizer       *agent.Authorizer
	Approver         Approver
	SandboxStatus    sandbox.Status
	SelfExecutable   string
	Adapters         []AdapterSpec
	SearchPath       string
	LookPath         func(string) (string, error)
	Starter          Starter
	Inspect          func(pid int) (procgroup.ProcessInfo, error) // nil: procgroup.Inspect
	CallWait         time.Duration
	LaunchWait       time.Duration
	OnPauseChange    func(ui.DebugPauseState)
	OnApprovalNeeded func(ctx context.Context, message string)
	// MainWorktree is the checkout Workspace is a task worktree of: its trust
	// record counts, and no adapter is taken from it. Empty: Workspace's own.
	MainWorktree string
}

type activeSession struct {
	owner      string // the agent that started it
	adapter    ResolvedAdapter
	mode       string
	target     string
	args       []string
	client     *Client
	root       *Client // the session that asked for client, if one did
	procCtx    context.Context
	cancelProc context.CancelFunc
	pauseState ui.DebugPauseState
	shown      int    // the frame whose variables the last result has; opMu guards it
	binary     string // compiled for this session, "" if none was
	// saidUnplaced says that a result has named the breakpoints without a place; opMu guards it.
	saidUnplaced bool
}

// Manager lazily manages one workspace Debug Adapter Protocol session, queued
// breakpoints, binary verification, trust persistence, and execution gating.
// NewManager performs zero process spawns and zero file opens so startup stays
// well below kode's 30 ms budget.
type Manager struct {
	cfg           config.Config
	ws            config.WorkspacePaths
	wsRoot        *os.Root
	canonWorktree string
	trustRoot     string
	guards        []*pathguard.Guard
	untrusted     []*pathguard.Guard // of the directories no adapter is taken from
	defaultAuth   *agent.Authorizer
	approver      Approver
	trustPath     string
	adapters      []AdapterSpec
	searchPath    string
	lookPath      func(string) (string, error)
	starter       Starter
	inspect       func(pid int) (procgroup.ProcessInfo, error)
	callWait      time.Duration
	launchWait    time.Duration
	buildWait     time.Duration // instead of launchWait for an adapter that compiles
	sandboxed     bool
	onPause       func(ui.DebugPauseState)
	onApproval    func(ctx context.Context, message string)

	opMu        sync.Mutex
	mu          sync.Mutex
	session     *activeSession
	breakpoints map[string][]BreakpointInfo // slashRel -> sorted breakpoints
	exceptions  []string                    // filters that pause; nil: the adapter's default
	closed      bool
}

// NewManager constructs a lazy DAP Manager without spawning processes or
// reading files at startup.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.WorkspaceRoot == nil {
		return nil, errors.New("dap: WorkspaceRoot (*os.Root) is required")
	}
	guards, err := pathguard.NewGuards(opts.Workspace.WorktreeRoot, opts.Workspace.HomeDir, opts.Workspace.UserHomeDir)
	if err != nil {
		return nil, fmt.Errorf("dap: %w", err)
	}
	untrusted, err := pathguard.NewEach(opts.Workspace.HomeDir, append(slices.Clone(opts.Workspace.AddedDirs), opts.Workspace.WorktreeRoot, opts.MainWorktree)...)
	if err != nil {
		return nil, fmt.Errorf("dap: %w", err)
	}
	adapters := slices.Clone(opts.Adapters)
	if len(adapters) == 0 {
		adapters = DefaultAdapters()
	}
	starter := opts.Starter
	if starter == nil {
		starter = newDefaultStarter(sandboxRunnerConfig{
			status:  opts.SandboxStatus,
			selfExe: opts.SelfExecutable,
		})
	}
	if opts.Inspect == nil {
		opts.Inspect = procgroup.Inspect
	}
	canonWT := filepath.Clean(opts.Workspace.WorktreeRoot)
	if resolved, evalErr := filepath.EvalSymlinks(canonWT); evalErr == nil {
		canonWT = resolved
	}

	return &Manager{
		cfg:           opts.Config,
		trustRoot:     cmp.Or(opts.MainWorktree, canonWT),
		ws:            opts.Workspace,
		wsRoot:        opts.WorkspaceRoot,
		canonWorktree: canonWT,
		guards:        guards,
		untrusted:     untrusted,
		defaultAuth:   opts.Authorizer,
		approver:      opts.Approver,
		trustPath:     config.DebugTrustPath(opts.Workspace),
		adapters:      adapters,
		searchPath:    opts.SearchPath,
		lookPath:      opts.LookPath,
		starter:       starter,
		inspect:       opts.Inspect,
		callWait:      cmp.Or(opts.CallWait, defaultCallWait),
		launchWait:    cmp.Or(opts.LaunchWait, defaultLaunchWait),
		buildWait:     cmp.Or(opts.LaunchWait, defaultBuildWait),
		sandboxed:     opts.SandboxStatus.Available,
		onPause:       opts.OnPauseChange,
		onApproval:    opts.OnApprovalNeeded,
		breakpoints:   make(map[string][]BreakpointInfo),
	}, nil
}

// SetOnPauseChange registers or replaces the UI live pause callback.
func (m *Manager) SetOnPauseChange(fn func(ui.DebugPauseState)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onPause = fn
	m.mu.Unlock()
}

// Continue resumes execution of the paused debug session until the next stop or exit. A target
// that runs already, as it did not stop in the time of an earlier call, is waited for.
func (m *Manager) Continue(ctx context.Context) (tools.CallOutput, error) {
	if denied := m.refusal(ctx, "debug_continue"); denied != nil {
		return *denied, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	if sess := m.runningSession(ctx); sess != nil {
		return m.awaitStopAndFormat(ctx, sess, 0, "waited")
	}
	sess, threadID, out := m.requirePausedSession(ctx)
	if out != nil {
		return *out, nil
	}

	return m.resume(ctx, sess, "debug_continue", "continued", func(ctx context.Context) error {
		return sess.client.Continue(ctx, threadID)
	})
}

// Step advances execution of the paused debug session by one step ("over", "in", or "out").
func (m *Manager) Step(ctx context.Context, rawKind string) (tools.CallOutput, error) {
	if denied := m.refusal(ctx, "debug_step"); denied != nil {
		return *denied, nil
	}

	kind := strings.ToLower(strings.TrimSpace(rawKind))
	switch kind {
	case "over", "in", "out":
	default:
		return errorOutput(fmt.Sprintf("debug_step: invalid kind %q (must be over, in, or out)", ui.TermSafe(rawKind))), nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	sess, threadID, out := m.requirePausedSession(ctx)
	if out != nil {
		return *out, nil
	}

	return m.resume(ctx, sess, "debug_step", "step "+kind, func(ctx context.Context) error {
		return sess.client.Step(ctx, kind, threadID)
	})
}

// Stack returns the bounded stack trace and top-frame locals for the paused session.
func (m *Manager) Stack(ctx context.Context) (tools.CallOutput, error) {
	if denied := m.refusal(ctx, "debug_stack"); denied != nil {
		return *denied, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	sess, threadID, out := m.requirePausedSession(ctx)
	if out != nil {
		return *out, nil
	}

	snap, err := m.inspectThreadState(ctx, sess.client, threadID, sess.client.State().Reason)
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return errorOutput("debug_stack failed: " + sanitizeInline(err.Error(), 320)), nil
	}
	m.setSessionPause(sess, snap.pause)
	sess.shown = snap.frame

	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_stack", snap.formattedStack),
		Summary: snap.summary,
	}, nil
}

// Eval authorizes and evaluates req.Expr in the selected frame, by default the one whose
// variables the last result has shown.
func (m *Manager) Eval(ctx context.Context, req EvalRequest) (tools.CallOutput, error) {
	if denied := cmp.Or(m.refusal(ctx, "debug_eval"), m.inUse(ctx)); denied != nil {
		return *denied, nil
	}

	expr, frameIdx, refusal := parseEvalRequest(req)
	if refusal != "" {
		return errorOutput(refusal), nil
	}

	loc := m.pausedEvalLocation()
	authOut, authErr := m.authorizeEvalExpr(ctx, "debug_eval", expr, isPureInspectionExpr(expr), req.Frame, loc)
	if authErr != nil {
		return tools.CallOutput{}, authErr
	}
	if authOut != nil {
		return *authOut, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	sess, threadID, out := m.requirePausedSession(ctx)
	if out != nil {
		return *out, nil
	}
	if req.Frame == nil {
		frameIdx = sess.shown
	}

	callCtx, cancel := context.WithTimeout(ctx, m.callWait)
	defer cancel()

	frames, _, stErr := sess.client.StackTrace(callCtx, threadID, max(frameIdx+1, 1))
	if stErr != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return errorOutput("debug_eval stack lookup failed: " + sanitizeInline(stErr.Error(), 320)), nil
	}
	if len(frames) == 0 {
		return errorOutput("debug_eval: target reported no stack frames"), nil
	}
	if frameIdx >= len(frames) {
		return errorOutput(fmt.Sprintf("debug_eval: frame %d out of range (%d frames available)", frameIdx, len(frames))), nil
	}
	targetFrame := frames[frameIdx]

	evalRes, evalErr := sess.client.Evaluate(callCtx, expr, targetFrame.ID)
	if evalErr != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return tools.CallOutput{
			Content: "debug_eval failed:\n" + wrapUntrustedDebuggerOutput("eval_error", evalErr.Error()),
			Summary: "eval error",
			IsError: true,
		}, nil
	}

	var body strings.Builder
	frameLoc := m.displayFrameLocation(targetFrame)
	_, _ = fmt.Fprintf(&body, "frame #%d (%s at %s)\n", frameIdx, truncateRunes(targetFrame.Name, maxFrameNameRunes), frameLoc)
	writeEvalResult(&body, expr, evalRes)
	if evalRes.VariablesReference > 0 {
		appendEvalChildren(&body, m.evalVariables(ctx, sess, evalRes.VariablesReference))
	}

	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_eval", body.String()),
		Summary: fmt.Sprintf("frame #%d", frameIdx),
	}, nil
}

func parseEvalRequest(req EvalRequest) (string, int, string) {
	expr := strings.TrimSpace(req.Expr)
	if expr == "" {
		return "", 0, "debug_eval: expr is required"
	}
	if strings.ContainsRune(expr, 0) || strings.ContainsAny(expr, "\r\n") {
		return "", 0, "debug_eval: expr must be a single line without NUL bytes"
	}
	if len(expr) > maxEvalExprBytes {
		return "", 0, fmt.Sprintf("debug_eval: expr exceeds %d bytes", maxEvalExprBytes)
	}
	frameIdx := 0
	if req.Frame != nil {
		if *req.Frame < 0 || *req.Frame >= maxStackFramesShown {
			return "", 0, fmt.Sprintf("debug_eval: frame must be between 0 and %d", maxStackFramesShown-1)
		}
		frameIdx = *req.Frame
	}
	return expr, frameIdx, ""
}

func (m *Manager) pausedEvalLocation() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session != nil && m.session.pauseState.Paused {
		return m.session.pauseState.Location
	}
	return ""
}

func writeEvalResult(body *strings.Builder, expr string, res EvaluateResult) {
	if strings.TrimSpace(res.Type) != "" {
		_, _ = fmt.Fprintf(body, "%s (%s) = %s",
			truncateRunes(expr, 160),
			truncateRunes(res.Type, maxVarTypeRunes),
			truncateRunes(res.Result, maxEvalResultRunes),
		)
		return
	}
	_, _ = fmt.Fprintf(body, "%s = %s",
		truncateRunes(expr, 160),
		truncateRunes(res.Result, maxEvalResultRunes),
	)
}

func (m *Manager) evalVariables(ctx context.Context, sess *activeSession, ref int) []Variable {
	childCtx, cancel := context.WithTimeout(ctx, m.callWait)
	defer cancel()
	children, err := sess.client.Variables(childCtx, ref, maxEvalChildVars+1)
	if err != nil {
		return nil
	}
	return children
}

func appendEvalChildren(body *strings.Builder, children []Variable) {
	if len(children) == 0 {
		return
	}
	shown := children[:min(len(children), maxEvalChildVars)]
	for _, ch := range shown {
		_, _ = fmt.Fprintf(body, "\n  %s", formatOneVariable(ch))
	}
	if len(children) > len(shown) {
		_, _ = fmt.Fprintf(body, "\n  ... (%d more fields omitted)", len(children)-len(shown))
	}
}

// Reset stops any active debug session and clears queued breakpoints (for /clear).
func (m *Manager) Reset() {
	if m == nil {
		return
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	sess := m.detachSessionLocked()
	clear(m.breakpoints)
	m.exceptions = nil
	m.mu.Unlock()

	m.publishPause(ui.DebugPauseState{})
	if sess != nil {
		_ = m.teardownSession(sess)
	}
}

// Status snapshots the active or idle debugger state for /debug.
func (m *Manager) Status() SessionStatus {
	if m == nil {
		return SessionStatus{State: "idle"}
	}
	m.mu.Lock()
	sess := m.session
	var pause ui.DebugPauseState
	if sess != nil {
		pause = sess.pauseState
	}
	m.mu.Unlock()

	st := SessionStatus{
		State:       "idle",
		Adapters:    m.knownAdapters(),
		Breakpoints: m.currentBreakpoints(),
	}
	if sess == nil || sess.client.Dead() {
		return st
	}
	rt := sess.client.settledState(sess.procCtx)
	if rt.Terminated || rt.Exited {
		return st
	}

	st.Active = true
	st.Adapters = []AdapterInfo{{Name: sess.adapter.Spec.Name, Path: sess.adapter.BinaryPath}}
	st.Mode = sess.mode
	st.Target = sess.target
	st.Args = slices.Clone(sess.args)
	if pause.Paused || rt.Paused {
		st.State = "paused"
		st.StopReason = cmp.Or(pause.Reason, rt.Reason)
		st.StopLocation = pause.Location
		st.StopFunction = pause.Function
		st.Locals = slices.Clone(pause.Locals)
	} else {
		st.State = "running"
	}
	return st
}

// Close terminates any running debug adapter and debuggee process group.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	sess := m.detachSessionLocked()
	m.mu.Unlock()

	m.publishPause(ui.DebugPauseState{})
	if sess != nil {
		_ = m.teardownSession(sess)
	}
	return nil
}

func (m *Manager) detachSessionLocked() *activeSession {
	sess := m.session
	m.session = nil
	for file, list := range m.breakpoints {
		for i := range list {
			list[i].Verified = false
		}
		m.breakpoints[file] = list
	}
	return sess
}

// teardownSession ends sess. It returns an error when the adapter did not say
// that it let go of the program.
func (m *Manager) teardownSession(sess *activeSession) error {
	if sess == nil {
		return nil
	}
	err := errors.New("the debug adapter had ended")
	if sess.client != nil && !sess.client.Dead() {
		wait := disconnectWait
		if sess.adapter.Attach {
			wait = detachWait
		}
		discCtx, cancelDisc := context.WithTimeout(sess.procCtx, wait)
		err = sess.client.Disconnect(discCtx, !sess.adapter.Attach)
		cancelDisc()
	}
	if sess.cancelProc != nil {
		sess.cancelProc()
	}
	if sess.client != nil {
		_ = sess.client.Close()
	}
	if sess.root != nil {
		_ = sess.root.Close()
	}
	if sess.binary != "" {
		_ = os.Remove(sess.binary) // the adapter does it, unless it was killed
	}
	return err
}

type inspectedStop struct {
	pause          ui.DebugPauseState
	formattedStack string
	summary        string
	frame          int // whose variables are shown
}

func (m *Manager) awaitStopAndFormat(ctx context.Context, sess *activeSession, sinceSeq uint64, actionLabel string) (tools.CallOutput, error) {
	waitCtx, cancelWait := context.WithTimeout(ctx, m.launchWait)
	rt, waitErr := sess.client.WaitStateSince(waitCtx, sinceSeq)
	cancelWait()

	if waitErr != nil {
		if ctx.Err() != nil {
			// The user sees that the call was stopped, and nobody would know of a program
			// that runs on, perhaps in an endless loop.
			m.cleanupFinishedSession(sess)
			return tools.CallOutput{}, ctx.Err()
		}
		if sess.client.Dead() {
			m.cleanupFinishedSession(sess)
			return tools.CallOutput{
				Content: wrapUntrustedDebuggerOutput("session_ended", sess.client.withOutput(actionLabel+": debug session ended")),
				Summary: "exited",
			}, nil
		}
		running := fmt.Sprintf("%s: target is still running after %s without hitting a breakpoint (debug_continue waits for its next stop, debug_stop ends it)", actionLabel, m.launchWait)
		return tools.CallOutput{
			Content: wrapUntrustedDebuggerOutput("running", sess.client.withOutput(m.withUnplaced(sess, running, false))),
			Summary: "still running",
		}, nil
	}

	if rt.Terminated || rt.Exited {
		return m.finishSession(sess, rt, actionLabel), nil
	}

	threadID := rt.ThreadID
	if threadID <= 0 {
		tCtx, cancelT := context.WithTimeout(ctx, m.callWait)
		threads, tErr := sess.client.Threads(tCtx)
		cancelT()
		if tErr == nil && len(threads) > 0 {
			threadID = threads[0].ID
		} else {
			threadID = 1
		}
	}

	reason := cmp.Or(strings.TrimSpace(rt.Reason), "paused")
	if txt := strings.TrimSpace(rt.Text); txt != "" {
		reason += ": " + txt
	}
	if desc := strings.TrimSpace(rt.Description); desc != "" && rt.Reason == "exception" {
		reason += " (" + desc + ")"
	}
	snap, inspErr := m.inspectThreadState(ctx, sess.client, threadID, reason)
	if inspErr != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		fallbackPause := ui.DebugPauseState{Paused: true, Reason: reason}
		m.setSessionPause(sess, fallbackPause)
		return tools.CallOutput{
			Content: wrapUntrustedDebuggerOutput("stopped", fmt.Sprintf("%s: paused (%s), stack unavailable: %v", actionLabel, reason, inspErr)),
			Summary: "paused",
		}, nil
	}

	m.setSessionPause(sess, snap.pause)
	sess.shown = snap.frame
	body := m.withUnplaced(sess, actionLabel+"\n"+snap.formattedStack, false)
	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("stopped", sess.client.withOutput(body)),
		Summary: snap.summary,
	}, nil
}

func (m *Manager) inspectThreadState(ctx context.Context, client *Client, threadID int, reason string) (inspectedStop, error) {
	stCtx, cancelST := context.WithTimeout(ctx, m.callWait)
	frames, totalFrames, err := client.StackTrace(stCtx, threadID, maxStackFramesShown+1)
	cancelST()
	if err != nil {
		return inspectedStop{}, err
	}

	shownFrames := frames[:min(len(frames), maxStackFramesShown)]
	omittedFrames := max(0, len(frames)-len(shownFrames))
	if totalFrames > len(shownFrames) && totalFrames-len(shownFrames) > omittedFrames {
		omittedFrames = totalFrames - len(shownFrames)
	}

	var locals []ui.DebugVar
	omittedLocals := 0
	topLoc := ""
	topFn := ""

	frame := m.frameToShow(shownFrames, reason)
	if len(shownFrames) > 0 {
		top := shownFrames[frame]
		topLoc = m.displayFrameLocation(top)
		topFn = truncateRunes(top.Name, maxFrameNameRunes)

		locals, omittedLocals = m.localsOf(ctx, client, top.ID)
	}

	cleanReason := truncateRunes(cmp.Or(strings.TrimSpace(reason), "paused"), 80)
	pause := ui.DebugPauseState{
		Paused:        true,
		Reason:        cleanReason,
		Location:      topLoc,
		Function:      topFn,
		Locals:        locals,
		OmittedLocals: omittedLocals,
	}

	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "paused (%s) on thread %d", cleanReason, threadID)
	if topLoc != "" {
		_, _ = fmt.Fprintf(&b, " at %s", topLoc)
	}
	if topFn != "" {
		_, _ = fmt.Fprintf(&b, " in %s", topFn)
	}
	b.WriteString("\nlocals")
	if frame > 0 {
		_, _ = fmt.Fprintf(&b, " of frame #%d", frame)
	}
	b.WriteString(":")
	if len(locals) == 0 {
		b.WriteString("\n  (none)")
	} else {
		for _, v := range locals {
			if v.Type != "" {
				_, _ = fmt.Fprintf(&b, "\n  %s (%s) = %s", v.Name, v.Type, v.Value)
			} else {
				_, _ = fmt.Fprintf(&b, "\n  %s = %s", v.Name, v.Value)
			}
		}
		if omittedLocals > 0 {
			_, _ = fmt.Fprintf(&b, "\n  ... (%d more variables omitted)", omittedLocals)
		}
	}

	b.WriteString("\nstack:")
	if len(shownFrames) == 0 {
		b.WriteString("\n  (no stack frames)")
	} else {
		for i, fr := range shownFrames {
			_, _ = fmt.Fprintf(&b, "\n  #%d %s at %s",
				i,
				truncateRunes(fr.Name, maxFrameNameRunes),
				m.displayFrameLocation(fr),
			)
		}
		if omittedFrames > 0 {
			_, _ = fmt.Fprintf(&b, "\n  ... (%d more frames omitted)", omittedFrames)
		}
	}

	summary := "paused"
	if topLoc != "" {
		summary = "paused at " + sanitizeInline(topLoc, 72)
	}
	return inspectedStop{
		pause:          pause,
		formattedStack: b.String(),
		summary:        summary,
		frame:          frame,
	}, nil
}

// frameToShow is the frame that a stop is shown at: the top one, or the first of the project
// when the program has stopped by itself in code that it only uses. At a panic of Go the top
// ones are of the runtime, and nobody looks for the fault there.
func (m *Manager) frameToShow(frames []StackFrame, reason string) int {
	if strings.HasPrefix(reason, "step") { // somebody has gone there
		return 0
	}
	own := slices.IndexFunc(frames, func(fr StackFrame) bool {
		_, ok := m.projectFile(fr)
		return ok
	})
	return max(own, 0)
}

// localsOf reads the variables of a frame, without globals and registers, and
// tells how many more there are.
func (m *Manager) localsOf(ctx context.Context, client *Client, frameID int) (locals []ui.DebugVar, omitted int) {
	callCtx, cancel := context.WithTimeout(ctx, m.callWait)
	scopes, err := client.Scopes(callCtx, frameID)
	cancel()
	if err != nil {
		return nil, 0
	}
	seen := make(map[int]bool)
	for _, sc := range scopes {
		name := strings.TrimSpace(sc.Name)
		if sc.Expensive || sc.VariablesReference <= 0 || seen[sc.VariablesReference] || strings.EqualFold(name, "Globals") || strings.EqualFold(name, "Registers") {
			continue
		}
		seen[sc.VariablesReference] = true
		if len(seen) > maxScopesInspected {
			break
		}
		callCtx, cancel := context.WithTimeout(ctx, m.callWait)
		vars, err := client.Variables(callCtx, sc.VariablesReference, maxVarsPerScope+1)
		cancel()
		if err != nil {
			continue
		}
		for _, v := range vars {
			if len(locals) >= maxVarsPerScope {
				omitted++
				continue
			}
			locals = append(locals, ui.DebugVar{
				Name:  truncateRunes(v.Name, maxVarNameRunes),
				Type:  truncateRunes(v.Type, maxVarTypeRunes),
				Value: truncateRunes(v.Value, maxVarValueRunes),
			})
		}
	}
	return locals, omitted
}

func (m *Manager) setSessionPause(sess *activeSession, st ui.DebugPauseState) {
	m.mu.Lock()
	current := m.session == sess
	if current {
		sess.pauseState = st
	}
	m.mu.Unlock()
	if current {
		m.publishPause(st)
	}
}

func (m *Manager) clearSessionPause(sess *activeSession) {
	m.setSessionPause(sess, ui.DebugPauseState{})
}

func (m *Manager) publishPause(st ui.DebugPauseState) {
	m.mu.Lock()
	fn := m.onPause
	m.mu.Unlock()
	if fn != nil {
		fn(st)
	}
}

func (m *Manager) agentContext(ctx context.Context) tools.AgentContext {
	return tools.AgentFromContext(ctx, m.defaultAuth, nil)
}

// refusal says why a tool cannot be used now, or is nil.
func (m *Manager) refusal(ctx context.Context, toolName string) *tools.CallOutput {
	if m == nil {
		out := errorOutput("debugger manager is not initialized")
		return &out
	}
	if denied := m.checkModeAllowed(ctx, toolName); denied != nil {
		return denied
	}
	return nil
}

func (m *Manager) checkModeAllowed(ctx context.Context, toolName string) *tools.CallOutput {
	ac := m.agentContext(ctx)
	if ac.Authorizer == nil {
		out := tools.CallOutput{
			Content: toolName + ": permission authorizer is not configured",
			Summary: "denied",
			IsError: true,
		}
		return &out
	}
	if ac.Authorizer.Mode() == agent.ModePlan {
		out := tools.CallOutput{
			Content: toolName + " is blocked in plan/read-only mode",
			Summary: "denied",
			IsError: true,
		}
		return &out
	}
	return nil
}

func validateStartTargetFields(req StartRequest) (mode, rawTarget string, err error) {
	prog := strings.TrimSpace(req.Program)
	testPkg := strings.TrimSpace(req.Test)
	switch {
	case prog != "" && testPkg != "":
		return "", "", errors.New("specify either program or test, not both")
	case prog == "" && testPkg == "":
		return "", "", errors.New("either program or test is required")
	case prog != "":
		mode, rawTarget = "debug", prog
	default:
		mode, rawTarget = "test", testPkg
	}
	if strings.HasPrefix(rawTarget, "-") {
		return "", "", errors.New("leading '-' flags are not allowed in target path")
	}
	if strings.ContainsRune(rawTarget, 0) {
		return "", "", errors.New("target path must not contain NUL bytes")
	}
	if len(req.Args) > maxLaunchArgs {
		return "", "", fmt.Errorf("at most %d target arguments are allowed", maxLaunchArgs)
	}
	for i, a := range req.Args {
		if strings.ContainsRune(a, 0) {
			return "", "", fmt.Errorf("args[%d] contains a NUL byte", i)
		}
		if len(a) > maxLaunchArgBytes {
			return "", "", fmt.Errorf("args[%d] exceeds %d bytes", i, maxLaunchArgBytes)
		}
	}
	return mode, rawTarget, nil
}

// evaluateStartPolicy judges a launch by the rules for shell commands: as the
// debugger's own, and as the commands it amounts to, for each name that the target has. The
// strictest answer counts.
func evaluateStartPolicy(tool string, auth *agent.Authorizer, spec AdapterSpec, mode string, targets, args []string) (agent.ShellPlan, *tools.CallOutput) {
	var commands [][]string
	for _, target := range targets {
		commands = append(commands, []string{spec.Name, mode, target})
		if spec.Commands != nil {
			commands = append(commands, spec.Commands(mode, target)...)
		}
	}
	var strictest agent.ShellPlan
	for i, command := range commands {
		line, err := tools.ShellCommandLine(slices.Concat(command, args))
		if err != nil {
			out := errorOutput(tool + ": " + ui.TermSafe(err.Error()))
			return agent.ShellPlan{}, &out
		}
		plan := auth.EvaluateShell(line)
		if plan.Decision == agent.DecisionDeny {
			return plan, refusedByPolicy(tool, plan)
		}
		if i == 0 || (plan.Decision == agent.DecisionAsk && strictest.Decision == agent.DecisionAllow) {
			strictest = plan
		}
	}
	return strictest, nil
}

func (m *Manager) ensureDebugTrusted(ctx context.Context, tool string, resolved ResolvedAdapter, targetDesc string) (*tools.CallOutput, error) {
	if m.trustPath != "" {
		if ok, err := config.IsDebugAdapterTrusted(m.trustPath, m.trustRoot, resolved.BinaryPath, resolved.BinarySHA256); err == nil && ok {
			return nil, nil
		}
	}
	untrustedOut := func(detail string) *tools.CallOutput {
		msg := fmt.Sprintf(
			"%s refused: project %s is not trusted to run %s (%s)",
			tool,
			ui.TermSafe(m.trustRoot),
			ui.TermSafe(resolved.Spec.Name),
			ui.TermSafe(resolved.BinaryPath),
		)
		if detail != "" {
			msg += ": " + detail
		}
		return &tools.CallOutput{
			Content: msg,
			Summary: "untrusted",
			IsError: true,
		}
	}
	if !ui.CanAsk(ctx, m.approver) {
		return untrustedOut("trust it once from an interactive session"), nil
	}
	m.notifyApproval(ctx, fmt.Sprintf("Trust debugger %s (%s) in %s", resolved.Spec.Name, resolved.BinaryPath, m.trustRoot))
	res, err := m.approver.ApproveDebug(ctx, ui.DebugTrustPrompt{
		Adapter:      resolved.Spec.Name,
		Binary:       resolved.BinaryPath,
		BinarySHA256: resolved.BinarySHA256,
		Target:       targetDesc,
		WorktreeRoot: m.trustRoot,
	})
	if err != nil {
		return nil, err
	}
	if !res.Approved {
		out := untrustedOut(cmp.Or(ui.TermSafe(res.Feedback), "user declined debugger trust"))
		out.UserRejected, out.Feedback = true, res.Feedback // with a feedback the turn goes on
		return out, nil
	}
	if m.trustPath != "" {
		_ = config.SaveDebugAdapterTrust(m.trustPath, m.trustRoot, resolved.BinaryPath, resolved.BinarySHA256)
	}
	return nil, nil
}

func (m *Manager) authorizeDebugStart(
	ctx context.Context,
	ac tools.AgentContext,
	resolved ResolvedAdapter,
	mode, slashRel string,
	args []string,
	shellPlan agent.ShellPlan,
) (*tools.CallOutput, error) {
	curMode := ac.Authorizer.Mode()

	needsAsk := false
	reason := ""
	switch {
	case curMode == agent.ModeBypass && shellPlan.Decision != agent.DecisionAsk:
	case curMode == agent.ModeDefault || curMode == agent.ModeAcceptEdits:
		needsAsk = true
		reason = fmt.Sprintf("launching debug target in %s mode executes repository code", curMode)
	case curMode == agent.ModeAuto && !ac.Authorizer.SandboxAvailable():
		needsAsk = true
		reason = "OS sandbox is unavailable on this host"
	case shellPlan.Decision == agent.DecisionAsk:
		needsAsk = true
		reason = shellPlan.Reason
	}
	// A PreToolUse "ask" shares this dialog, so one answer covers both.
	hookAsk := tools.HookForceAskFromContext(ctx)
	if !needsAsk && hookAsk == "" {
		return nil, nil
	}
	reason = tools.HookAskReason(hookAsk, reason)

	return m.askToStart(ctx, "debug_start", ui.DebugStartPrompt{
		AgentName:  ac.Name,
		IsSubagent: ac.IsSubagent,
		Mode:       mode,
		Target:     slashRel,
		Args:       tools.DescribeCommand(args),
		Adapter:    resolved.Spec.Name,
		Binary:     resolved.BinaryPath,
		Reason:     reason,
	})
}

func (m *Manager) authorizeEvalExpr(
	ctx context.Context,
	toolName, expr string,
	pure bool,
	frame *int,
	location string,
) (*tools.CallOutput, error) {
	ac := m.agentContext(ctx)
	curMode := ac.Authorizer.Mode()

	needsAsk := false
	reason := ""
	outside := m.outsideReason(pure)
	switch {
	case curMode == agent.ModeBypass:
	case outside != "":
		needsAsk = true
		reason = outside
	case curMode == agent.ModeDefault || curMode == agent.ModeAcceptEdits:
		needsAsk = true
		reason = fmt.Sprintf("debugger expression evaluation in %s mode can execute code or mutate target state", curMode)
	case !pure:
		needsAsk = true
		reason = "expression may invoke a function call or mutate debuggee state"
	case !ac.Authorizer.SandboxAvailable():
		needsAsk = true
		reason = "OS sandbox is unavailable on this host"
	}
	// A PreToolUse "ask" shares this dialog, so one answer covers both.
	hookAsk := tools.HookForceAskFromContext(ctx)
	if !needsAsk && hookAsk == "" {
		return nil, nil
	}
	reason = tools.HookAskReason(hookAsk, reason)

	if !ui.CanAsk(ctx, m.approver) {
		return &tools.CallOutput{
			Content: fmt.Sprintf("%s requires interactive approval (%s)", toolName, ui.TermSafe(reason)),
			Summary: "approval required",
			IsError: true,
		}, nil
	}
	req := ui.DebugEvalPrompt{
		AgentName:  ac.Name,
		IsSubagent: ac.IsSubagent,
		Tool:       toolName,
		Expression: ui.TermSafe(expr),
		Location:   location,
		Reason:     reason,
	}
	if frame != nil {
		req.Frame = *frame
		req.HasFrame = true
	}
	m.notifyApproval(ctx, fmt.Sprintf("Approve %s: %s", toolName, sanitizeInline(expr, 80)))
	res, err := m.approver.ApproveDebugEval(ctx, req)
	if err != nil {
		return nil, err
	}
	if !res.Approved {
		msg := toolName + " declined by user"
		if note := strings.TrimSpace(res.Feedback); note != "" {
			msg += ": " + ui.TermSafe(note)
		}
		return &tools.CallOutput{
			Content:      msg,
			Summary:      "declined",
			IsError:      true,
			UserRejected: true,
			Feedback:     res.Feedback,
		}, nil
	}
	return nil, nil
}

// isPureInspectionExpr returns true only when expr parses as a side-effect-free
// Go expression tree containing zero function calls, zero assignments/statements,
// and zero channel receive/send operations. Anything ambiguous fails closed.
func isPureInspectionExpr(expr string) bool {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n;`") {
		return false
	}
	// The parser drops Go comments, which are code in Python and end earlier
	// than in Go in JavaScript.
	if strings.Contains(trimmed, "//") || strings.Contains(trimmed, "/*") {
		return false
	}
	low := strings.ToLower(trimmed)
	if strings.HasPrefix(low, "call ") || strings.HasPrefix(low, "call\t") || strings.HasPrefix(low, "call(") {
		return false
	}
	parsed, err := parser.ParseExpr(trimmed)
	if err != nil {
		return false
	}
	pure := true
	ast.Inspect(parsed, func(n ast.Node) bool {
		if n == nil || !pure {
			return false
		}
		switch node := n.(type) {
		case *ast.Ident, *ast.BasicLit, *ast.ParenExpr, *ast.SelectorExpr,
			*ast.IndexExpr, *ast.IndexListExpr, *ast.SliceExpr, *ast.StarExpr,
			*ast.TypeAssertExpr, *ast.BinaryExpr:
			return true
		case *ast.UnaryExpr:
			if node.Op == token.ARROW {
				pure = false
				return false
			}
			return true
		default:
			pure = false
			return false
		}
	})
	return pure
}

func (m *Manager) notifyApproval(ctx context.Context, msg string) {
	if m.onApproval != nil {
		m.onApproval(ctx, msg)
	}
}

// findSafeBinary searches PATH for spec.Binary, skipping any candidate or
// symlink target that resolves inside the untrusted worktree or ~/.kode, or any
// non-regular, non-executable, or world-writable file. It resolves symlinks to
// the canonical absolute binary path and optionally computes its SHA-256.
func (m *Manager) findSafeBinary(spec AdapterSpec, withHash bool) (ResolvedAdapter, error) {
	if m.lookPath != nil {
		cand, err := m.lookPath(spec.Binary)
		if err != nil || strings.TrimSpace(cand) == "" {
			return ResolvedAdapter{}, fmt.Errorf("%s not found in PATH", spec.Binary)
		}
		return m.validateAdapterCandidate(spec, cand, withHash)
	}

	pathList := m.effectiveSearchPath()
	var lastReason error
	for _, dir := range filepath.SplitList(pathList) {
		trimmedDir := strings.TrimSpace(dir)
		if trimmedDir == "" || trimmedDir == "." {
			continue
		}
		cand := filepath.Join(trimmedDir, spec.Binary)
		resolved, err := m.validateAdapterCandidate(spec, cand, withHash)
		if err == nil {
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			lastReason = err
		}
	}
	if lastReason != nil {
		return ResolvedAdapter{}, fmt.Errorf("no safe %s binary found in PATH (%w)", spec.Binary, lastReason)
	}
	return ResolvedAdapter{}, fmt.Errorf("%s not found in PATH", spec.Binary)
}

func (m *Manager) effectiveSearchPath() string {
	if m.searchPath != "" {
		return m.searchPath
	}
	for _, kv := range config.ChildEnv(m.cfg) {
		if val, ok := strings.CutPrefix(kv, "PATH="); ok {
			dirs := append(filepath.SplitList(val), adapterDirs(m.ws.UserHomeDir)...)
			return strings.Join(dirs, string(filepath.ListSeparator))
		}
	}
	return ""
}

func (m *Manager) validateAdapterCandidate(spec AdapterSpec, cand string, withHash bool) (ResolvedAdapter, error) {
	absCand, err := filepath.Abs(cand)
	if err != nil {
		return ResolvedAdapter{}, err
	}
	if m.insideWorktreeOrKodeHome(filepath.Dir(absCand)) || m.insideWorktreeOrKodeHome(absCand) {
		return ResolvedAdapter{}, errors.New("skipping binary inside workspace or kode home")
	}
	canonBin, err := filepath.EvalSymlinks(absCand)
	if err != nil {
		return ResolvedAdapter{}, err
	}
	if m.insideWorktreeOrKodeHome(filepath.Dir(canonBin)) || m.insideWorktreeOrKodeHome(canonBin) {
		return ResolvedAdapter{}, errors.New("skipping symlink pointing inside workspace or kode home")
	}

	f, err := os.OpenFile(canonBin, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ResolvedAdapter{}, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return ResolvedAdapter{}, err
	}
	if !info.Mode().IsRegular() {
		return ResolvedAdapter{}, errors.New("adapter candidate is not a regular file")
	}
	if info.Mode()&0o111 == 0 {
		return ResolvedAdapter{}, errors.New("adapter candidate is not executable")
	}
	if info.Mode().Perm()&0o002 != 0 {
		return ResolvedAdapter{}, errors.New("refusing world-writable adapter binary")
	}
	if info.Size() <= 0 || info.Size() > maxAdapterBinaryBytes {
		return ResolvedAdapter{}, errors.New("adapter binary size out of bounds")
	}

	var hexSum string
	if withHash {
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(f, maxAdapterBinaryBytes+1))
		if copyErr != nil {
			return ResolvedAdapter{}, copyErr
		}
		if n > maxAdapterBinaryBytes {
			return ResolvedAdapter{}, errors.New("adapter binary exceeds size limit")
		}
		hexSum = hex.EncodeToString(h.Sum(nil))
	}
	return ResolvedAdapter{
		Spec:         spec,
		BinaryPath:   canonBin,
		BinarySHA256: hexSum,
	}, nil
}

func (m *Manager) insideWorktreeOrKodeHome(p string) bool {
	for _, g := range slices.Concat(m.guards, m.untrusted) {
		loc, err := g.Locate(p)
		if err != nil || loc.InKodeHome || loc.InWorktree || loc.InGitMetadata {
			return true
		}
	}
	return false
}

func (m *Manager) resolveTargetPath(ctx context.Context, rawTarget string) (relOS, slashRel string, err error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return "", "", errors.New("target path is required")
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", "", errors.New("leading '-' flags are not allowed in target path")
	}

	candidate := trimmed
	if filepath.IsAbs(candidate) {
		cleanAbs := filepath.Clean(candidate)
		if eval, evalErr := filepath.EvalSymlinks(cleanAbs); evalErr == nil {
			cleanAbs = eval
		}
		rel, relErr := filepath.Rel(m.canonWorktree, cleanAbs)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", "", fmt.Errorf("path %s is outside workspace root", ui.TermSafe(rawTarget))
		}
		candidate = rel
	}

	cleaned := filepath.Clean(candidate)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %s escapes workspace root", ui.TermSafe(rawTarget))
	}
	if strings.HasPrefix(cleaned, "-") {
		return "", "", errors.New("leading '-' flags are not allowed in target path")
	}

	slash := filepath.ToSlash(cleaned)
	for seg := range strings.SplitSeq(slash, "/") {
		if strings.EqualFold(seg, ".git") {
			return "", "", errors.New("access to .git metadata is blocked")
		}
	}

	switch gErr := pathguard.CheckAll(m.guards, cleaned); {
	case errors.Is(gErr, pathguard.ErrGitMetadata), errors.Is(gErr, pathguard.ErrOutsideWorktree):
		return "", "", errors.New("path escapes workspace confinement")
	case gErr != nil:
		return "", "", errors.New("access to protected path (~/.kode or outside workspace) is blocked")
	}

	if ac := m.agentContext(ctx); ac.Authorizer != nil {
		if dec, reason := ac.Authorizer.CheckReadThroughLinks(m.canonWorktree, slash); dec == agent.DecisionDeny {
			return "", "", errors.New(ui.TermSafe(reason))
		}
	}
	if _, statErr := m.wsRoot.Stat(cleaned); statErr != nil {
		return "", "", fmt.Errorf("workspace target %s: %w", ui.TermSafe(slash), statErr)
	}
	return cleaned, slash, nil
}

func (m *Manager) resolveBreakpointFile(ctx context.Context, rawFile string) (relOS, slashRel string, lineCount int, err error) {
	relOS, slashRel, err = m.resolveTargetPath(ctx, rawFile)
	if err != nil {
		return "", "", 0, err
	}
	if relOS == "." {
		return "", "", 0, errors.New("breakpoint target must be a source file, not a directory")
	}

	f, err := m.wsRoot.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", "", 0, fmt.Errorf("open %s: %w", ui.TermSafe(slashRel), err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", "", 0, fmt.Errorf("stat %s: %w", ui.TermSafe(slashRel), err)
	}
	if !info.Mode().IsRegular() {
		return "", "", 0, fmt.Errorf("%s is not a regular file", ui.TermSafe(slashRel))
	}
	if info.Size() > maxSourceFileBytes {
		return "", "", 0, fmt.Errorf("%s exceeds 1 MiB source limit", ui.TermSafe(slashRel))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSourceFileBytes+1))
	if err != nil {
		return "", "", 0, fmt.Errorf("read %s: %w", ui.TermSafe(slashRel), err)
	}
	if int64(len(data)) > maxSourceFileBytes {
		return "", "", 0, fmt.Errorf("%s exceeds 1 MiB source limit", ui.TermSafe(slashRel))
	}
	sniff := data[:min(len(data), sourceBinarySniffBytes)]
	if bytes.IndexByte(sniff, 0) >= 0 {
		return "", "", 0, fmt.Errorf("%s appears to be a binary file", ui.TermSafe(slashRel))
	}
	norm := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	return relOS, slashRel, max(1, len(lines)), nil
}

// projectFile returns the file of a frame relative to the project, if it is one of it.
func (m *Manager) projectFile(fr StackFrame) (rel string, ok bool) {
	clean := filepath.Clean(strings.TrimSpace(fr.Source.Path))
	if !filepath.IsAbs(clean) {
		return "", false
	}
	if eval, err := filepath.EvalSymlinks(clean); err == nil {
		clean = eval
	}
	return pathguard.LexicalRel(m.canonWorktree, clean)
}

func (m *Manager) displayFrameLocation(fr StackFrame) string {
	rawPath := strings.TrimSpace(fr.Source.Path)
	if rawPath == "" {
		rawPath = strings.TrimSpace(fr.Source.Name)
	}
	if rawPath == "" {
		if fr.Line > 0 {
			return fmt.Sprintf("<unknown>:%d", fr.Line)
		}
		return "<unknown>"
	}
	display := rawPath
	if rel, ok := m.projectFile(fr); ok {
		display = rel
	}
	display = truncateRunes(filepath.ToSlash(display), maxSourcePathRunes)
	if fr.Line > 0 {
		return fmt.Sprintf("%s:%d", display, fr.Line)
	}
	return display
}

func formatOneVariable(v Variable) string {
	name := truncateRunes(v.Name, maxVarNameRunes)
	val := truncateRunes(v.Value, maxVarValueRunes)
	if typ := truncateRunes(strings.TrimSpace(v.Type), maxVarTypeRunes); typ != "" {
		return fmt.Sprintf("%s (%s) = %s", name, typ, val)
	}
	return fmt.Sprintf("%s = %s", name, val)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxRunes]) + "..."
}

func sanitizeInline(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	safe := ui.TermSafe(collapsed)
	safe = textutil.EscapeTag(safe, untrustedDebuggerTag)
	return truncateRunes(safe, maxRunes)
}

func sanitizeUntrustedDebuggerBody(raw string) string {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	safe := ui.TermSafe(norm)
	return textutil.EscapeTag(safe, untrustedDebuggerTag)
}

func wrapUntrustedDebuggerOutput(source, raw string) string {
	safeAttr := sanitizeInline(source, 48)
	safeBody := sanitizeUntrustedDebuggerBody(raw)
	return fmt.Sprintf("<%s source=%q>\n%s\n</%s>", untrustedDebuggerTag, safeAttr, safeBody, untrustedDebuggerTag)
}

func errorOutput(msg string) tools.CallOutput {
	return tools.CallOutput{
		Content: msg,
		IsError: true,
	}
}
