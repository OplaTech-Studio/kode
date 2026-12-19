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
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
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
	ApproveDebug(ctx context.Context, req ui.DebugTrustPrompt) (bool, error)
	ApproveDebugStart(ctx context.Context, req ui.DebugStartPrompt) (ui.ApprovalResult, error)
	ApproveDebugEval(ctx context.Context, req ui.DebugEvalPrompt) (ui.ApprovalResult, error)
}

// StartRequest specifies a debug_start launch target.
type StartRequest struct {
	Program string
	Test    string
	Args    []string
}

// BreakRequest specifies a debug_break line breakpoint.
type BreakRequest struct {
	File      string
	Line      int
	Condition string
}

// EvalRequest specifies a debug_eval expression and optional 0-based frame index.
type EvalRequest struct {
	Expr  string
	Frame *int
}

// BreakpointInfo summarizes one queued or active workspace breakpoint.
type BreakpointInfo struct {
	File      string
	Line      int
	Condition string
	Verified  bool
}

// SessionStatus summarizes the debugger manager state for /debug.
type SessionStatus struct {
	Active       bool
	State        string // "idle", "running", "paused"
	Adapter      string
	AdapterPath  string
	Installed    bool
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
	CallWait         time.Duration
	LaunchWait       time.Duration
	OnPauseChange    func(ui.DebugPauseState)
	OnApprovalNeeded func(ctx context.Context, message string)
	DisabledReason   string
}

type activeSession struct {
	adapter    ResolvedAdapter
	mode       string
	target     string
	args       []string
	client     *Client
	procCtx    context.Context
	cancelProc context.CancelFunc
	pauseState ui.DebugPauseState
}

// Manager lazily manages one workspace Debug Adapter Protocol session, queued
// breakpoints, binary verification, trust persistence, and execution gating.
// NewManager performs zero process spawns and zero file opens so startup stays
// well below kode's 30 ms budget.
type Manager struct {
	cfg           config.Config
	disabled      string
	ws            config.WorkspacePaths
	wsRoot        *os.Root
	canonWorktree string
	guards        []*pathguard.Guard
	defaultAuth   *agent.Authorizer
	approver      Approver
	trustPath     string
	adapters      []AdapterSpec
	searchPath    string
	lookPath      func(string) (string, error)
	starter       Starter
	callWait      time.Duration
	launchWait    time.Duration
	onPause       func(ui.DebugPauseState)
	onApproval    func(ctx context.Context, message string)

	opMu        sync.Mutex
	mu          sync.Mutex
	session     *activeSession
	breakpoints map[string][]BreakpointInfo // slashRel -> sorted breakpoints
	closed      bool
}

// NewManager constructs a lazy DAP Manager without spawning processes or
// reading files at startup.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.WorkspaceRoot == nil {
		return nil, errors.New("dap: WorkspaceRoot (*os.Root) is required")
	}
	guards, err := buildDAPGuards(opts.Workspace)
	if err != nil {
		return nil, err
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
	canonWT := filepath.Clean(opts.Workspace.WorktreeRoot)
	if resolved, evalErr := filepath.EvalSymlinks(canonWT); evalErr == nil {
		canonWT = resolved
	}

	return &Manager{
		cfg:           opts.Config,
		disabled:      strings.TrimSpace(opts.DisabledReason),
		ws:            opts.Workspace,
		wsRoot:        opts.WorkspaceRoot,
		canonWorktree: canonWT,
		guards:        guards,
		defaultAuth:   opts.Authorizer,
		approver:      opts.Approver,
		trustPath:     config.DebugTrustPath(opts.Workspace),
		adapters:      adapters,
		searchPath:    opts.SearchPath,
		lookPath:      opts.LookPath,
		starter:       starter,
		callWait:      cmp.Or(opts.CallWait, defaultCallWait),
		launchWait:    cmp.Or(opts.LaunchWait, defaultLaunchWait),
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

// Start validates and authorizes req, launches the debug adapter and target,
// syncs queued breakpoints, sends configurationDone, and waits for the first
// breakpoint stop or program exit.
func (m *Manager) Start(ctx context.Context, req StartRequest) (tools.CallOutput, error) {
	if m == nil {
		return errorOutput("debugger manager is not initialized"), nil
	}
	if denied := m.checkModeAllowed(ctx, "debug_start"); denied != nil {
		return *denied, nil
	}
	if m.disabled != "" {
		return errorOutput(m.disabled), nil
	}

	mode, rawTarget, valErr := validateStartTargetFields(req)
	if valErr != nil {
		return errorOutput("debug_start: " + valErr.Error()), nil
	}
	relOS, slashRel, pathErr := m.resolveTargetPath(ctx, rawTarget)
	if pathErr != nil {
		return errorOutput("debug_start: " + pathErr.Error()), nil
	}

	ac := m.agentContext(ctx)
	spec, specErr := m.selectAdapter(relOS, slashRel)
	if specErr != nil {
		return errorOutput("debug_start: " + specErr.Error()), nil
	}

	shellPlan, denyOut := m.evaluateStartPolicy(ac.Authorizer, spec, mode, slashRel, req.Args)
	if denyOut != nil {
		return *denyOut, nil
	}

	resolved, findErr := m.findSafeBinary(spec, true)
	if findErr != nil {
		return errorOutput("debug_start: " + findErr.Error()), nil
	}

	targetDesc := mode + " " + slashRel
	if len(req.Args) > 0 {
		targetDesc += " " + strings.Join(req.Args, " ")
	}
	trustOut, err := m.ensureDebugTrusted(ctx, resolved, targetDesc)
	if err != nil {
		return tools.CallOutput{}, err
	}
	if trustOut != nil {
		return *trustOut, nil
	}

	authOut, err := m.authorizeDebugStart(ctx, ac, resolved, mode, slashRel, req.Args, shellPlan)
	if err != nil {
		return tools.CallOutput{}, err
	}
	if authOut != nil {
		return *authOut, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errorOutput("debugger manager is closed"), nil
	}
	oldSess := m.detachSessionLocked()
	queuedBPs := cloneBreakpointMap(m.breakpoints)
	m.mu.Unlock()

	if oldSess != nil {
		m.teardownSession(oldSess)
	}
	m.publishPause(ui.DebugPauseState{})

	scratchDir := m.ws.SandboxTmpDir
	if strings.TrimSpace(scratchDir) == "" && strings.TrimSpace(m.ws.ProjectStateDir) != "" {
		scratchDir = filepath.Join(m.ws.ProjectStateDir, "tmp", "sandbox")
	}
	launchArgs, lErr := spec.BuildLaunchArgs(LaunchTarget{
		Mode:       mode,
		TargetPath: filepath.ToSlash(relOS),
		Args:       req.Args,
		Worktree:   m.canonWorktree,
		ScratchDir: scratchDir,
	})
	if lErr != nil {
		return errorOutput("debug_start: " + lErr.Error()), nil
	}

	procCtx, cancelProc := context.WithCancel(context.WithoutCancel(ctx))
	startCtx, cancelStart := context.WithTimeout(ctx, m.launchWait)
	defer cancelStart()

	transport, startErr := m.starter(procCtx, startCtx, resolved, m.ws, config.ChildEnv(m.cfg))
	if startErr != nil {
		cancelProc()
		return errorOutput("debug_start failed to launch adapter: " + ui.TermSafe(startErr.Error())), nil
	}
	client := NewClient(transport)
	abortLaunch := func(cause error) tools.CallOutput {
		tail := client.OutputTail()
		cancelProc()
		_ = client.Close()
		msg := "debug_start failed: " + sanitizeInline(cause.Error(), 400)
		if tail != "" {
			msg += "\n" + wrapUntrustedDebuggerOutput("launch_error", tail)
		}
		return tools.CallOutput{
			Content: msg,
			Summary: "launch failed",
			IsError: true,
		}
	}

	initCtx, cancelInit := context.WithTimeout(ctx, m.callWait)
	initErr := client.Initialize(initCtx, spec.AdapterID)
	cancelInit()
	if initErr != nil {
		if ctx.Err() != nil {
			cancelProc()
			_ = client.Close()
			return tools.CallOutput{}, ctx.Err()
		}
		return abortLaunch(initErr), nil
	}

	sinceSeq := client.MarkRunning()
	launchReplyCh, cleanupLaunch, launchSendErr := client.AsyncCall(startCtx, "launch", launchArgs)
	if launchSendErr != nil {
		if ctx.Err() != nil {
			cancelProc()
			_ = client.Close()
			return tools.CallOutput{}, ctx.Err()
		}
		return abortLaunch(launchSendErr), nil
	}
	defer cleanupLaunch()

	earlyLaunch, waitInitErr := client.WaitInitialized(startCtx, launchReplyCh)
	if waitInitErr != nil {
		if ctx.Err() != nil {
			cancelProc()
			_ = client.Close()
			return tools.CallOutput{}, ctx.Err()
		}
		return abortLaunch(waitInitErr), nil
	}

	verifiedMap, bpSyncErr := m.syncAllBreakpoints(ctx, client, queuedBPs)
	if bpSyncErr != nil {
		if ctx.Err() != nil {
			cancelProc()
			_ = client.Close()
			return tools.CallOutput{}, ctx.Err()
		}
		return abortLaunch(bpSyncErr), nil
	}

	cfgCtx, cancelCfg := context.WithTimeout(ctx, m.callWait)
	cfgErr := client.ConfigurationDone(cfgCtx)
	cancelCfg()
	if cfgErr != nil {
		if ctx.Err() != nil {
			cancelProc()
			_ = client.Close()
			return tools.CallOutput{}, ctx.Err()
		}
		return abortLaunch(cfgErr), nil
	}

	if earlyLaunch == nil {
		select {
		case rep := <-launchReplyCh:
			if rep.err != nil {
				return abortLaunch(rep.err), nil
			}
		case <-startCtx.Done():
			if ctx.Err() != nil {
				cancelProc()
				_ = client.Close()
				return tools.CallOutput{}, ctx.Err()
			}
			return abortLaunch(fmt.Errorf("%s did not finish launch within %s", spec.Name, m.launchWait)), nil
		}
	}

	sess := &activeSession{
		adapter:    resolved,
		mode:       mode,
		target:     slashRel,
		args:       slices.Clone(req.Args),
		client:     client,
		procCtx:    procCtx,
		cancelProc: cancelProc,
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.teardownSession(sess)
		return errorOutput("debugger manager is closed"), nil
	}
	m.applyVerifiedLocked(verifiedMap)
	m.session = sess
	m.mu.Unlock()

	return m.awaitStopAndFormat(ctx, sess, sinceSeq, fmt.Sprintf("launched %s %s", mode, slashRel))
}

// Break queues a workspace breakpoint or applies it immediately to an active session.
func (m *Manager) Break(ctx context.Context, req BreakRequest) (tools.CallOutput, error) {
	if m == nil {
		return errorOutput("debugger manager is not initialized"), nil
	}
	if denied := m.checkModeAllowed(ctx, "debug_break"); denied != nil {
		return *denied, nil
	}
	if m.disabled != "" {
		return errorOutput(m.disabled), nil
	}

	if req.Line < 1 {
		return errorOutput("debug_break: line must be >= 1"), nil
	}
	cond := strings.TrimSpace(req.Condition)
	if strings.ContainsRune(cond, 0) || strings.ContainsAny(cond, "\r\n") {
		return errorOutput("debug_break: condition must be a single line without NUL bytes"), nil
	}
	if len(cond) > maxConditionBytes {
		return errorOutput(fmt.Sprintf("debug_break: condition exceeds %d bytes", maxConditionBytes)), nil
	}

	_, slashRel, lineCount, err := m.resolveBreakpointFile(ctx, req.File)
	if err != nil {
		return errorOutput("debug_break: " + err.Error()), nil
	}
	if req.Line > lineCount {
		return errorOutput(fmt.Sprintf("debug_break: line %d exceeds %s length (%d lines)", req.Line, slashRel, lineCount)), nil
	}

	loc := fmt.Sprintf("%s:%d", slashRel, req.Line)
	var authOut *tools.CallOutput
	var authErr error
	if cond != "" {
		authOut, authErr = m.authorizeEvalExpr(ctx, "debug_break", cond, nil, loc)
	} else if hookAsk := tools.HookForceAskFromContext(ctx); hookAsk != "" {
		// No condition, so no dialog of our own: the hook's ask gets the generic one.
		confirmer, _ := m.approver.(tools.HookAskConfirmer)
		authOut, authErr = tools.ConfirmHookAsk(ctx, confirmer, func(msg string) { m.notifyApproval(ctx, msg) }, "debug_break", "debug_break "+loc, hookAsk)
	}
	if authErr != nil {
		return tools.CallOutput{}, authErr
	}
	if authOut != nil {
		return *authOut, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	list := slices.Clone(m.breakpoints[slashRel])
	replaced := false
	for i := range list {
		if list[i].Line == req.Line {
			list[i] = BreakpointInfo{File: slashRel, Line: req.Line, Condition: cond}
			replaced = true
			break
		}
	}
	if !replaced {
		total := 0
		for _, l := range m.breakpoints {
			total += len(l)
		}
		if total >= maxBreakpoints {
			m.mu.Unlock()
			return errorOutput(fmt.Sprintf("debug_break: at most %d breakpoints are allowed; restart the session with /clear or debug_stop and fewer breakpoints", maxBreakpoints)), nil
		}
		list = append(list, BreakpointInfo{File: slashRel, Line: req.Line, Condition: cond})
		slices.SortFunc(list, func(a, b BreakpointInfo) int {
			return cmp.Compare(a.Line, b.Line)
		})
	}
	m.breakpoints[slashRel] = list
	sess := m.session
	m.mu.Unlock()

	if sess == nil || sess.client.Dead() {
		msg := fmt.Sprintf("breakpoint queued at %s:%d (applies on debug_start)", slashRel, req.Line)
		if cond != "" {
			msg = fmt.Sprintf("conditional breakpoint queued at %s:%d (applies on debug_start)", slashRel, req.Line)
		}
		return tools.CallOutput{
			Content: msg,
			Summary: fmt.Sprintf("queued %s:%d", slashRel, req.Line),
		}, nil
	}

	callCtx, cancel := context.WithTimeout(ctx, m.callWait)
	defer cancel()
	absFile := filepath.Join(m.canonWorktree, filepath.FromSlash(slashRel))
	results, setErr := sess.client.SetBreakpoints(callCtx, absFile, toSourceBreakpoints(list))
	if setErr != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return errorOutput("debug_break failed: " + sanitizeInline(setErr.Error(), 320)), nil
	}

	verified := false
	note := ""
	m.mu.Lock()
	cur := m.breakpoints[slashRel]
	for i := range cur {
		if i < len(results) {
			cur[i].Verified = results[i].Verified
			if cur[i].Line == req.Line {
				verified = results[i].Verified
				note = results[i].Message
			}
		}
	}
	m.breakpoints[slashRel] = cur
	m.mu.Unlock()

	statusWord := "set"
	if verified {
		statusWord = "verified"
	}
	var body strings.Builder
	_, _ = fmt.Fprintf(&body, "breakpoint %s at %s:%d", statusWord, slashRel, req.Line)
	if cond != "" {
		_, _ = fmt.Fprintf(&body, " (condition: %s)", cond)
	}
	if strings.TrimSpace(note) != "" {
		_, _ = fmt.Fprintf(&body, "\nadapter note: %s", note)
	}
	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_break", body.String()),
		Summary: fmt.Sprintf("%s %s:%d", statusWord, slashRel, req.Line),
	}, nil
}

// Continue resumes execution of the paused debug session until the next stop or exit.
func (m *Manager) Continue(ctx context.Context) (tools.CallOutput, error) {
	if m == nil {
		return errorOutput("debugger manager is not initialized"), nil
	}
	if denied := m.checkModeAllowed(ctx, "debug_continue"); denied != nil {
		return *denied, nil
	}
	if m.disabled != "" {
		return errorOutput(m.disabled), nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	sess, threadID, out := m.requirePausedSession(ctx)
	if out != nil {
		return *out, nil
	}

	sinceSeq := sess.client.MarkRunning()
	m.clearSessionPause(sess)

	callCtx, cancel := context.WithTimeout(ctx, m.callWait)
	err := sess.client.Continue(callCtx, threadID)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return errorOutput("debug_continue failed: " + sanitizeInline(err.Error(), 320)), nil
	}
	return m.awaitStopAndFormat(ctx, sess, sinceSeq, "continued")
}

// Step advances execution of the paused debug session by one step ("over", "in", or "out").
func (m *Manager) Step(ctx context.Context, rawKind string) (tools.CallOutput, error) {
	if m == nil {
		return errorOutput("debugger manager is not initialized"), nil
	}
	if denied := m.checkModeAllowed(ctx, "debug_step"); denied != nil {
		return *denied, nil
	}
	if m.disabled != "" {
		return errorOutput(m.disabled), nil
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

	sinceSeq := sess.client.MarkRunning()
	m.clearSessionPause(sess)

	callCtx, cancel := context.WithTimeout(ctx, m.callWait)
	err := sess.client.Step(callCtx, kind, threadID)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return errorOutput("debug_step failed: " + sanitizeInline(err.Error(), 320)), nil
	}
	return m.awaitStopAndFormat(ctx, sess, sinceSeq, "step "+kind)
}

// Stack returns the bounded stack trace and top-frame locals for the paused session.
func (m *Manager) Stack(ctx context.Context) (tools.CallOutput, error) {
	if m == nil {
		return errorOutput("debugger manager is not initialized"), nil
	}
	if denied := m.checkModeAllowed(ctx, "debug_stack"); denied != nil {
		return *denied, nil
	}
	if m.disabled != "" {
		return errorOutput(m.disabled), nil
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

	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_stack", snap.formattedStack),
		Summary: snap.summary,
	}, nil
}

// Eval authorizes and evaluates req.Expr in the selected frame (default top frame 0).
func (m *Manager) Eval(ctx context.Context, req EvalRequest) (tools.CallOutput, error) {
	if m == nil {
		return errorOutput("debugger manager is not initialized"), nil
	}
	if denied := m.checkModeAllowed(ctx, "debug_eval"); denied != nil {
		return *denied, nil
	}
	if m.disabled != "" {
		return errorOutput(m.disabled), nil
	}

	expr := strings.TrimSpace(req.Expr)
	if expr == "" {
		return errorOutput("debug_eval: expr is required"), nil
	}
	if strings.ContainsRune(expr, 0) || strings.ContainsAny(expr, "\r\n") {
		return errorOutput("debug_eval: expr must be a single line without NUL bytes"), nil
	}
	if len(expr) > maxEvalExprBytes {
		return errorOutput(fmt.Sprintf("debug_eval: expr exceeds %d bytes", maxEvalExprBytes)), nil
	}
	frameIdx := 0
	if req.Frame != nil {
		if *req.Frame < 0 || *req.Frame >= maxStackFramesShown {
			return errorOutput(fmt.Sprintf("debug_eval: frame must be between 0 and %d", maxStackFramesShown-1)), nil
		}
		frameIdx = *req.Frame
	}

	m.mu.Lock()
	var loc string
	if m.session != nil && m.session.pauseState.Paused {
		loc = m.session.pauseState.Location
	}
	m.mu.Unlock()

	authOut, authErr := m.authorizeEvalExpr(ctx, "debug_eval", expr, req.Frame, loc)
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
	if strings.TrimSpace(evalRes.Type) != "" {
		_, _ = fmt.Fprintf(&body, "%s (%s) = %s",
			truncateRunes(expr, 160),
			truncateRunes(evalRes.Type, maxVarTypeRunes),
			truncateRunes(evalRes.Result, maxEvalResultRunes),
		)
	} else {
		_, _ = fmt.Fprintf(&body, "%s = %s",
			truncateRunes(expr, 160),
			truncateRunes(evalRes.Result, maxEvalResultRunes),
		)
	}

	if evalRes.VariablesReference > 0 {
		childCtx, cancelChild := context.WithTimeout(ctx, m.callWait)
		children, cErr := sess.client.Variables(childCtx, evalRes.VariablesReference, maxEvalChildVars+1)
		cancelChild()
		if cErr == nil && len(children) > 0 {
			shown := children[:min(len(children), maxEvalChildVars)]
			for _, ch := range shown {
				_, _ = fmt.Fprintf(&body, "\n  %s", formatOneVariable(ch))
			}
			if len(children) > len(shown) {
				_, _ = fmt.Fprintf(&body, "\n  ... (%d more fields omitted)", len(children)-len(shown))
			}
		}
	}

	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_eval", body.String()),
		Summary: fmt.Sprintf("frame #%d", frameIdx),
	}, nil
}

// StopTool handles the debug_stop tool call.
func (m *Manager) StopTool(ctx context.Context) (tools.CallOutput, error) {
	if m == nil {
		return errorOutput("debugger manager is not initialized"), nil
	}
	if denied := m.checkModeAllowed(ctx, "debug_stop"); denied != nil {
		return *denied, nil
	}
	if m.disabled != "" {
		return errorOutput(m.disabled), nil
	}
	stopped, err := m.Stop(ctx)
	if err != nil {
		return tools.CallOutput{}, err
	}
	if !stopped {
		return tools.CallOutput{
			Content: "no active debug session",
			Summary: "already stopped",
		}, nil
	}
	return tools.CallOutput{
		Content: "debug session stopped and debuggee process group terminated",
		Summary: "stopped",
	}, nil
}

// Stop disconnects and kills the active debug session (if any) and clears the
// UI pause block. It returns true when an active session was stopped.
func (m *Manager) Stop(_ context.Context) (bool, error) {
	if m == nil {
		return false, nil
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	sess := m.detachSessionLocked()
	m.mu.Unlock()

	m.publishPause(ui.DebugPauseState{})
	if sess == nil {
		return false, nil
	}
	m.teardownSession(sess)
	return true, nil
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
	m.mu.Unlock()

	m.publishPause(ui.DebugPauseState{})
	if sess != nil {
		m.teardownSession(sess)
	}
}

// Status snapshots the active or idle debugger state for /debug.
func (m *Manager) Status() SessionStatus {
	if m == nil {
		return SessionStatus{State: "idle"}
	}
	m.mu.Lock()
	sess := m.session
	bps := flattenBreakpoints(m.breakpoints)
	var pause ui.DebugPauseState
	if sess != nil {
		pause = sess.pauseState
	}
	m.mu.Unlock()

	st := SessionStatus{
		State:       "idle",
		Breakpoints: bps,
	}
	if len(m.adapters) > 0 {
		st.Adapter = m.adapters[0].Name
		if resolved, err := m.findSafeBinary(m.adapters[0], false); err == nil {
			st.Installed = true
			st.AdapterPath = resolved.BinaryPath
		}
	}
	if sess == nil || sess.client.Dead() {
		return st
	}
	rt := sess.client.State()
	if rt.Terminated || rt.Exited {
		return st
	}

	st.Active = true
	st.Installed = true
	st.Adapter = sess.adapter.Spec.Name
	st.AdapterPath = sess.adapter.BinaryPath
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
		m.teardownSession(sess)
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

func (m *Manager) teardownSession(sess *activeSession) {
	if sess == nil {
		return
	}
	if sess.client != nil && !sess.client.Dead() {
		discCtx, cancelDisc := context.WithTimeout(sess.procCtx, disconnectWait)
		_ = sess.client.Disconnect(discCtx, true)
		cancelDisc()
	}
	if sess.cancelProc != nil {
		sess.cancelProc()
	}
	if sess.client != nil {
		_ = sess.client.Close()
	}
}

type inspectedStop struct {
	pause          ui.DebugPauseState
	formattedStack string
	summary        string
}

func (m *Manager) awaitStopAndFormat(ctx context.Context, sess *activeSession, sinceSeq uint64, actionLabel string) (tools.CallOutput, error) {
	waitCtx, cancelWait := context.WithTimeout(ctx, m.launchWait)
	rt, waitErr := sess.client.WaitStateSince(waitCtx, sinceSeq)
	cancelWait()

	if waitErr != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		if sess.client.Dead() {
			m.cleanupFinishedSession(sess)
			tail := sess.client.OutputTail()
			body := actionLabel + ": debug session ended"
			if tail != "" {
				body += "\noutput:\n" + tail
			}
			return tools.CallOutput{
				Content: wrapUntrustedDebuggerOutput("session_ended", body),
				Summary: "exited",
			}, nil
		}
		return tools.CallOutput{
			Content: fmt.Sprintf("%s: target is still running after %s without hitting a breakpoint (use debug_stop to terminate)", actionLabel, m.launchWait),
			Summary: "running (timeout)",
			IsError: true,
		}, nil
	}

	if rt.Terminated || rt.Exited {
		m.cleanupFinishedSession(sess)
		exitMsg := fmt.Sprintf("%s: target exited", actionLabel)
		if rt.Exited {
			exitMsg = fmt.Sprintf("%s: target exited with code %d", actionLabel, rt.ExitCode)
		}
		if tail := sess.client.OutputTail(); tail != "" {
			exitMsg += "\noutput:\n" + tail
		}
		return tools.CallOutput{
			Content: wrapUntrustedDebuggerOutput("exited", exitMsg),
			Summary: fmt.Sprintf("exited (%d)", rt.ExitCode),
		}, nil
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
	body := actionLabel + "\n" + snap.formattedStack
	if tail := sess.client.OutputTail(); tail != "" {
		body += "\nrecent output:\n" + tail
	}
	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("stopped", body),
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

	if len(shownFrames) > 0 {
		top := shownFrames[0]
		topLoc = m.displayFrameLocation(top)
		topFn = truncateRunes(top.Name, maxFrameNameRunes)

		scCtx, cancelSC := context.WithTimeout(ctx, m.callWait)
		scopes, scErr := client.Scopes(scCtx, top.ID)
		cancelSC()
		if scErr == nil {
			visitedRefs := make(map[int]bool)
			inspectedScopes := 0
			for _, sc := range scopes {
				if sc.Expensive || sc.VariablesReference <= 0 || visitedRefs[sc.VariablesReference] {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(sc.Name), "Globals") {
					continue
				}
				visitedRefs[sc.VariablesReference] = true
				inspectedScopes++
				if inspectedScopes > maxScopesInspected {
					break
				}

				vCtx, cancelV := context.WithTimeout(ctx, m.callWait)
				vars, vErr := client.Variables(vCtx, sc.VariablesReference, maxVarsPerScope+1)
				cancelV()
				if vErr != nil {
					continue
				}
				for _, v := range vars {
					if len(locals) >= maxVarsPerScope {
						omittedLocals++
						continue
					}
					locals = append(locals, ui.DebugVar{
						Name:  truncateRunes(v.Name, maxVarNameRunes),
						Type:  truncateRunes(v.Type, maxVarTypeRunes),
						Value: truncateRunes(v.Value, maxVarValueRunes),
					})
				}
			}
		}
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
	b.WriteString("\nlocals:")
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
	}, nil
}

func (m *Manager) requirePausedSession(ctx context.Context) (*activeSession, int, *tools.CallOutput) {
	m.mu.Lock()
	sess := m.session
	m.mu.Unlock()
	if sess == nil || sess.client.Dead() {
		out := errorOutput("no active debug session (call debug_start first)")
		return nil, 0, &out
	}
	rt := sess.client.State()
	if rt.Terminated || rt.Exited {
		m.cleanupFinishedSession(sess)
		out := errorOutput("debug session has already exited")
		return nil, 0, &out
	}
	if !rt.Paused {
		out := errorOutput("debug target is not paused at a breakpoint or step")
		return nil, 0, &out
	}
	threadID := rt.ThreadID
	if threadID <= 0 {
		tCtx, cancel := context.WithTimeout(ctx, m.callWait)
		threads, err := sess.client.Threads(tCtx)
		cancel()
		if err == nil && len(threads) > 0 {
			threadID = threads[0].ID
		} else {
			threadID = 1
		}
	}
	return sess, threadID, nil
}

func (m *Manager) cleanupFinishedSession(sess *activeSession) {
	m.mu.Lock()
	current := m.session == sess
	if current {
		_ = m.detachSessionLocked()
	}
	m.mu.Unlock()
	if current {
		m.publishPause(ui.DebugPauseState{})
	}
	m.teardownSession(sess)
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

func (m *Manager) syncAllBreakpoints(ctx context.Context, client *Client, bpMap map[string][]BreakpointInfo) (map[string][]BreakpointResult, error) {
	if len(bpMap) == 0 {
		return nil, nil
	}
	verified := make(map[string][]BreakpointResult, len(bpMap))
	for _, slashRel := range slices.Sorted(maps.Keys(bpMap)) {
		list := bpMap[slashRel]
		if len(list) == 0 {
			continue
		}
		bpCtx, cancel := context.WithTimeout(ctx, m.callWait)
		absFile := filepath.Join(m.canonWorktree, filepath.FromSlash(slashRel))
		res, err := client.SetBreakpoints(bpCtx, absFile, toSourceBreakpoints(list))
		cancel()
		if err != nil {
			return nil, fmt.Errorf("setBreakpoints %s: %w", slashRel, err)
		}
		verified[slashRel] = res
	}
	return verified, nil
}

func (m *Manager) applyVerifiedLocked(verified map[string][]BreakpointResult) {
	for slashRel, results := range verified {
		list := m.breakpoints[slashRel]
		for i := range list {
			if i < len(results) {
				list[i].Verified = results[i].Verified
			}
		}
		m.breakpoints[slashRel] = list
	}
}

func toSourceBreakpoints(list []BreakpointInfo) []SourceBreakpoint {
	out := make([]SourceBreakpoint, len(list))
	for i, bp := range list {
		out[i] = SourceBreakpoint{
			Line:      bp.Line,
			Condition: bp.Condition,
		}
	}
	return out
}

func cloneBreakpointMap(in map[string][]BreakpointInfo) map[string][]BreakpointInfo {
	out := make(map[string][]BreakpointInfo, len(in))
	for k, v := range in {
		out[k] = slices.Clone(v)
	}
	return out
}

func flattenBreakpoints(in map[string][]BreakpointInfo) []BreakpointInfo {
	var out []BreakpointInfo
	for _, file := range slices.Sorted(maps.Keys(in)) {
		out = append(out, in[file]...)
	}
	return out
}

func (m *Manager) agentContext(ctx context.Context) tools.AgentContext {
	return tools.AgentFromContext(ctx, m.defaultAuth, nil)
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

func (m *Manager) evaluateStartPolicy(auth *agent.Authorizer, spec AdapterSpec, mode, slashRel string, args []string) (agent.ShellPlan, *tools.CallOutput) {
	cmdLine, quoteErr := shellCommandLine(append([]string{spec.Binary, mode, slashRel}, args...))
	if quoteErr != nil {
		out := errorOutput("debug_start: " + ui.TermSafe(quoteErr.Error()))
		return agent.ShellPlan{}, &out
	}
	plan := auth.EvaluateShell(cmdLine)
	if plan.Decision == agent.DecisionDeny {
		out := tools.CallOutput{
			Content: "debug_start denied by policy: " + ui.TermSafe(plan.Reason),
			Summary: "denied",
			IsError: true,
		}
		return plan, &out
	}
	if mode == "test" {
		goTestLine, _ := shellCommandLine([]string{"go", "test", slashRel})
		goTestPlan := auth.EvaluateShell(goTestLine)
		if goTestPlan.Decision == agent.DecisionDeny {
			out := tools.CallOutput{
				Content: "debug_start denied by policy: " + ui.TermSafe(goTestPlan.Reason),
				Summary: "denied",
				IsError: true,
			}
			return goTestPlan, &out
		}
		if goTestPlan.Decision == agent.DecisionAsk && plan.Decision == agent.DecisionAllow {
			plan = goTestPlan
		}
	}
	return plan, nil
}

// shellCommandLine renders argv as one shell-quoted command line so the
// authorizer judges exactly the words the debugger receives: an argument
// holding shell syntax cannot split into extra commands or redirections.
func shellCommandLine(argv []string) (string, error) {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		q, err := syntax.Quote(a, syntax.LangBash)
		if err != nil {
			return "", fmt.Errorf("argument %d cannot be shell-quoted: %w", i, err)
		}
		quoted[i] = q
	}
	return strings.Join(quoted, " "), nil
}

func (m *Manager) ensureDebugTrusted(ctx context.Context, resolved ResolvedAdapter, targetDesc string) (*tools.CallOutput, error) {
	if m.trustPath != "" {
		if ok, err := config.IsDebugAdapterTrusted(m.trustPath, m.canonWorktree, resolved.BinaryPath, resolved.BinarySHA256); err == nil && ok {
			return nil, nil
		}
	}
	untrustedOut := func(detail string) *tools.CallOutput {
		msg := fmt.Sprintf(
			"debug_start refused: project %s is not trusted to run %s (%s)",
			ui.TermSafe(m.ws.WorktreeRoot),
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
	if m.approver == nil || !m.approver.CanAnswer() {
		return untrustedOut("trust it once from an interactive session"), nil
	}
	m.notifyApproval(ctx, fmt.Sprintf("Trust debugger %s (%s) in %s", resolved.Spec.Name, resolved.BinaryPath, m.ws.WorktreeRoot))
	ok, err := m.approver.ApproveDebug(ctx, ui.DebugTrustPrompt{
		Adapter:      resolved.Spec.Name,
		Binary:       resolved.BinaryPath,
		BinarySHA256: resolved.BinarySHA256,
		Target:       targetDesc,
		WorktreeRoot: m.ws.WorktreeRoot,
	})
	if err != nil {
		return nil, err
	}
	if !ok {
		out := untrustedOut("user declined debugger trust")
		out.UserRejected = true
		return out, nil
	}
	if m.trustPath != "" {
		_ = config.SaveDebugAdapterTrust(m.trustPath, m.canonWorktree, resolved.BinaryPath, resolved.BinarySHA256)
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

	if m.approver == nil || !m.approver.CanAnswer() {
		return &tools.CallOutput{
			Content: fmt.Sprintf("debug_start requires interactive approval (%s)", ui.TermSafe(reason)),
			Summary: "approval required",
			IsError: true,
		}, nil
	}
	m.notifyApproval(ctx, fmt.Sprintf("Approve debug_start %s %s", mode, slashRel))
	res, err := m.approver.ApproveDebugStart(ctx, ui.DebugStartPrompt{
		AgentName:  ac.Name,
		IsSubagent: ac.IsSubagent,
		Mode:       mode,
		Target:     slashRel,
		Args:       slices.Clone(args),
		Adapter:    resolved.Spec.Name,
		Binary:     resolved.BinaryPath,
		Reason:     reason,
	})
	if err != nil {
		return nil, err
	}
	if !res.Approved {
		msg := "debug_start declined by user"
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

func (m *Manager) authorizeEvalExpr(
	ctx context.Context,
	toolName, expr string,
	frame *int,
	location string,
) (*tools.CallOutput, error) {
	ac := m.agentContext(ctx)
	curMode := ac.Authorizer.Mode()
	pure := isPureInspectionExpr(expr)

	needsAsk := false
	reason := ""
	switch {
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

	if m.approver == nil || !m.approver.CanAnswer() {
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

func (m *Manager) selectAdapter(relOS, slashRel string) (AdapterSpec, error) {
	if len(m.adapters) == 0 {
		return AdapterSpec{}, errors.New("no debug adapters registered")
	}
	if info, err := m.wsRoot.Stat(relOS); err == nil && info.IsDir() {
		return m.adapters[0], nil
	}
	ext := strings.ToLower(path.Ext(slashRel))
	if ext != "" && ext != "." {
		for _, spec := range m.adapters {
			if slices.Contains(spec.Extensions, ext) {
				return spec, nil
			}
		}
		return AdapterSpec{}, fmt.Errorf("no debug adapter registered for %q files", ui.TermSafe(ext))
	}
	return m.adapters[0], nil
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
			return val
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
	for i, g := range m.guards {
		loc, err := g.Locate(p)
		if err != nil || loc.InKodeHome {
			return true
		}
		if i == 0 && (loc.InWorktree || loc.InGitMetadata) {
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

	if _, statErr := m.wsRoot.Stat(cleaned); statErr != nil {
		return "", "", fmt.Errorf("workspace target %s: %w", ui.TermSafe(slash), statErr)
	}
	ac := m.agentContext(ctx)
	if ac.Authorizer != nil {
		if dec, reason := ac.Authorizer.CheckRead(slash); dec == agent.DecisionDeny {
			return "", "", errors.New(ui.TermSafe(reason))
		}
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
	if filepath.IsAbs(rawPath) {
		clean := filepath.Clean(rawPath)
		if eval, err := filepath.EvalSymlinks(clean); err == nil {
			clean = eval
		}
		if rel, err := filepath.Rel(m.canonWorktree, clean); err == nil &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			display = rel
		}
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
	safe = neutralizeClosingTag(safe, untrustedDebuggerTag)
	return truncateRunes(safe, maxRunes)
}

func sanitizeUntrustedDebuggerBody(raw string) string {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	safe := ui.TermSafe(norm)
	return neutralizeClosingTag(safe, untrustedDebuggerTag)
}

func wrapUntrustedDebuggerOutput(source, raw string) string {
	safeAttr := sanitizeInline(source, 48)
	safeBody := sanitizeUntrustedDebuggerBody(raw)
	return fmt.Sprintf("<%s source=%q>\n%s\n</%s>", untrustedDebuggerTag, safeAttr, safeBody, untrustedDebuggerTag)
}

func neutralizeClosingTag(s, tagName string) string {
	lowerTag := strings.ToLower(tagName)
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		lt := strings.IndexByte(s[i:], '<')
		if lt < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+lt])
		pos := i + lt
		rest := s[pos+1:]
		trimmed := strings.TrimLeft(rest, " \t/")
		if len(trimmed) >= len(lowerTag) && strings.EqualFold(trimmed[:len(lowerTag)], lowerTag) {
			b.WriteString("&lt;")
		} else {
			b.WriteByte('<')
		}
		i = pos + 1
	}
	return b.String()
}

func buildDAPGuards(ws config.WorkspacePaths) ([]*pathguard.Guard, error) {
	g, err := pathguard.New(ws.WorktreeRoot, ws.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("dap: %w", err)
	}
	guards := []*pathguard.Guard{g}
	if ws.UserHomeDir != "" {
		userKode := filepath.Join(ws.UserHomeDir, ".kode")
		if userKode != filepath.Clean(ws.HomeDir) {
			if info, statErr := os.Stat(userKode); statErr == nil && info.IsDir() {
				ug, uErr := pathguard.New(ws.WorktreeRoot, userKode)
				if uErr != nil {
					return nil, fmt.Errorf("dap: %w", uErr)
				}
				guards = append(guards, ug)
			}
		}
	}
	return guards, nil
}

func errorOutput(msg string) tools.CallOutput {
	return tools.CallOutput{
		Content: msg,
		IsError: true,
	}
}
