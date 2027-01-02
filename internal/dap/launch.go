package dap

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// opening is a session about to begin.
type opening struct {
	tool    string // the tool that opens it, for its messages
	adapter ResolvedAdapter
	request string // launch or attach
	args    map[string]any
	label   string // what the first result says was done
	// mode, target and targetArgs are what /debug shows.
	mode, target string
	targetArgs   []string
	binary       string // where the adapter may compile the target to
}

// Start validates and authorizes req, launches the debug adapter and target,
// syncs queued breakpoints, sends configurationDone, and waits for the first
// breakpoint stop or program exit.
func (m *Manager) Start(ctx context.Context, req StartRequest) (tools.CallOutput, error) {
	plan, denied, err := m.planStart(ctx, req)
	if err != nil {
		return startRefused(err)
	}
	if denied != nil {
		return *denied, nil
	}
	mode, slashRel, shellPlan := plan.mode, plan.target, plan.shell
	ac := m.agentContext(ctx)
	resolved, err := m.installedAdapter(plan.adapters)
	if err != nil {
		return startRefused(err)
	}
	// The directory is shared with the project's other sessions and worktrees.
	binary := filepath.Join(m.ws.SandboxTmpDir, "__kode_debug_"+rand.Text())
	launchArgs, err := resolved.Spec.BuildLaunchArgs(LaunchTarget{
		Mode:       mode,
		TargetPath: slashRel,
		Args:       req.Args,
		Worktree:   m.canonWorktree,
		Binary:     binary,
	})
	if err != nil {
		return startRefused(err)
	}

	targetDesc := mode + " " + slashRel
	if len(req.Args) > 0 {
		targetDesc += " " + tools.DescribeCommand(req.Args)
	}
	if out, err := m.ensureDebugTrusted(ctx, "debug_start", resolved, targetDesc); out != nil || err != nil {
		return deref(out), err
	}
	if out, err := m.authorizeDebugStart(ctx, ac, resolved, mode, slashRel, req.Args, shellPlan); out != nil || err != nil {
		return deref(out), err
	}
	if ac.Authorizer.Mode() == agent.ModeAuto { // nobody has seen what the program reads
		resolved.Hidden, _ = ac.Authorizer.DeniedPlaces(ctx)
	}
	return m.open(ctx, opening{
		tool: "debug_start", adapter: resolved, request: "launch", args: launchArgs,
		label: fmt.Sprintf("launched %s %s", mode, slashRel),
		mode:  mode, target: slashRel, targetArgs: slices.Clone(req.Args), binary: binary,
	})
}

// startPlan is a debug_start that no rule refuses. Its shell plan may still ask.
type startPlan struct {
	mode, target string
	adapters     []AdapterSpec
	shell        agent.ShellPlan
}

// planStart returns the refusal of a rule in denied, and in err what else is
// wrong with the call.
func (m *Manager) planStart(ctx context.Context, req StartRequest) (plan startPlan, denied *tools.CallOutput, err error) {
	if denied = m.refusal(ctx, "debug_start"); denied != nil {
		return plan, denied, nil
	}
	mode, rawTarget, err := validateStartTargetFields(req)
	if err != nil {
		return plan, nil, err
	}
	// A rule for the debugger covers every language, and a target may be written
	// in it as it is in the call.
	auth := m.agentContext(ctx).Authorizer
	typed, err := tools.ShellCommandLine([]string{"dlv", mode, rawTarget})
	if err != nil {
		return plan, nil, err
	}
	if judged := auth.EvaluateShell(typed); judged.Decision == agent.DecisionDeny {
		return plan, refusedByPolicy("debug_start", judged), nil
	}
	plan.mode = mode
	relOS, slashRel, err := m.resolveTargetPath(ctx, rawTarget)
	if err != nil {
		return plan, nil, err
	}
	names := []string{slashRel}
	if mode == "test" && strings.HasSuffix(slashRel, "_test.go") {
		// Go tests a package. Of a file alone it says that the code under test is undefined.
		relOS, slashRel = filepath.Dir(relOS), path.Dir(slashRel)
		names = append(names, slashRel) // a rule may name the file
	}
	plan.target = slashRel
	if plan.adapters, err = m.adaptersFor(relOS, slashRel); err != nil {
		return plan, nil, err
	}
	plan.shell, denied = evaluateStartPolicy("debug_start", auth, plan.adapters[0], mode, names, req.Args)
	return plan, denied, nil
}

func startRefused(err error) (tools.CallOutput, error) {
	return errorOutput("debug_start: " + ui.TermSafe(err.Error())), nil
}

// open ends the running session, begins the new one and reports its first stop
// or its end.
func (m *Manager) open(ctx context.Context, o opening) (tools.CallOutput, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errorOutput("debugger manager is closed"), nil
	}
	old := m.session
	m.mu.Unlock()
	if used := m.usedByOther(ctx, old); used != nil && !old.ended(ctx) {
		return *used, nil
	}
	m.mu.Lock()
	old = m.detachSessionLocked()
	m.mu.Unlock()
	_ = m.teardownSession(old)
	m.publishPause(ui.DebugPauseState{})

	procCtx, cancelProc := context.WithCancel(context.WithoutCancel(ctx))
	startCtx, cancelStart := context.WithTimeout(ctx, m.launchWait)
	defer cancelStart()
	transport, err := m.starter(procCtx, startCtx, o.adapter, m.ws, config.ChildEnv(m.cfg))
	if err != nil {
		cancelProc()
		return errorOutput(o.tool + " failed to launch adapter: " + ui.TermSafe(err.Error())), nil
	}
	sess := &activeSession{
		owner: m.agentContext(ctx).Name, adapter: o.adapter, mode: o.mode, target: o.target, args: o.targetArgs,
		client: NewClient(transport, o.adapter.Spec, nil), procCtx: procCtx, cancelProc: cancelProc,
		binary: o.binary,
	}
	if o.adapter.Attach {
		sess.client.attachedTo = o.adapter.Spec.Language
	}
	launchCtx := startCtx
	if o.adapter.Spec.Builds {
		var cancelBuild context.CancelFunc
		launchCtx, cancelBuild = context.WithTimeout(ctx, m.buildWait)
		defer cancelBuild()
	}
	sinceSeq, err := m.configure(ctx, launchCtx, sess.client, o.adapter.Spec, o.request, o.args)
	if err == nil && o.adapter.Spec.ChildSession {
		sinceSeq, err = m.openChild(ctx, startCtx, sess, transport)
	}
	if err != nil {
		return m.abortOpening(ctx, o, sess, transport, err)
	}

	m.mu.Lock()
	closed := m.closed
	if !closed {
		m.session = sess
	}
	m.mu.Unlock()
	if closed {
		_ = m.teardownSession(sess)
		return errorOutput("debugger manager is closed"), nil
	}
	return m.awaitStopAndFormat(ctx, sess, sinceSeq, o.label)
}

// abortOpening ends a session that did not begin and reports why, with what the
// target and the adapter printed.
func (m *Manager) abortOpening(ctx context.Context, o opening, sess *activeSession, transport io.ReadWriteCloser, cause error) (tools.CallOutput, error) {
	if !o.adapter.Attach {
		sess.cancelProc() // an attached debugger lets go of the process first
	}
	_ = m.teardownSession(sess)
	if ctx.Err() != nil {
		return tools.CallOutput{}, ctx.Err()
	}
	msg := o.tool + " failed: " + sanitizeInline(cause.Error(), 400)
	printed := sess.client.takeOutput()
	if adapter, ok := transport.(interface{ stderrStart() string }); ok {
		printed = strings.TrimSpace(printed + "\n" + adapter.stderrStart())
	}
	if printed != "" {
		msg += "\n" + wrapUntrustedDebuggerOutput("launch_error", printed)
	}
	return tools.CallOutput{Content: msg, Summary: "launch failed", IsError: true}, nil
}

// configure brings a fresh adapter connection to the point where its target
// runs: initialize, the launch or attach request, the breakpoints and
// configurationDone. It returns the watermark for WaitStateSince. launchCtx ends
// with the time the request may take.
func (m *Manager) configure(ctx, launchCtx context.Context, client *Client, spec AdapterSpec, request string, args map[string]any) (uint64, error) {
	initCtx, cancelInit := context.WithTimeout(ctx, m.callWait)
	defer cancelInit()
	if err := client.Initialize(initCtx, spec.AdapterID); err != nil {
		return 0, err
	}

	sinceSeq := client.MarkRunning()
	reply, cleanup, err := client.AsyncCall(launchCtx, request, args)
	if err != nil {
		return 0, err
	}
	defer cleanup()
	late := func() error {
		if spec.Builds {
			return fmt.Errorf("%s did not finish %s within %s, which builds the program first; what is built by now is kept, so the next debug_start goes on from there", spec.Name, request, m.buildWait)
		}
		return fmt.Errorf("%s did not finish %s within %s", spec.Name, request, m.launchWait)
	}
	early, err := client.WaitInitialized(launchCtx, reply)
	if errors.Is(err, context.DeadlineExceeded) {
		return 0, late()
	}
	if err != nil {
		return 0, err
	}
	if err := m.sendAll(ctx, client); err != nil {
		return 0, err
	}
	doneCtx, cancelDone := context.WithTimeout(ctx, m.callWait)
	defer cancelDone()
	if err := client.ConfigurationDone(doneCtx); err != nil {
		return 0, err
	}
	if early != nil {
		return sinceSeq, nil
	}
	select {
	case rep := <-reply:
		return sinceSeq, rep.err
	case <-launchCtx.Done():
		return 0, late()
	}
}

// openChild begins the session the adapter asks for once it has started the
// target, and makes it the one that is debugged.
func (m *Manager) openChild(ctx, startCtx context.Context, sess *activeSession, transport io.ReadWriteCloser) (uint64, error) {
	dialer, ok := transport.(childDialer)
	if !ok {
		return 0, errors.New("the adapter's transport takes no second session")
	}
	want, err := sess.client.awaitChild(startCtx)
	if err != nil {
		return 0, err
	}
	conn, err := dialer.DialChild(startCtx)
	if err != nil {
		return 0, fmt.Errorf("open the session of the target: %w", err)
	}
	sess.root = sess.client
	sess.client = NewClient(conn, sess.adapter.Spec, sess.root)
	return m.configure(ctx, startCtx, sess.client, sess.adapter.Spec, want.Request, want.Configuration)
}

// awaitChild waits for the adapter to ask for the session of its target.
func (c *Client) awaitChild(ctx context.Context) (childSession, error) {
	for {
		c.stateMu.Lock()
		st, changed := c.state, c.stateNotify
		c.stateMu.Unlock()
		if st.Terminated || st.Exited {
			return childSession{}, errors.New("the target ended before it could be debugged")
		}
		select {
		case want := <-c.children:
			return want, nil
		case <-changed:
		case <-c.Done():
			return childSession{}, c.streamErr()
		case <-ctx.Done():
			return childSession{}, fmt.Errorf("the target did not start: %w", ctx.Err())
		}
	}
}

// noInspector is what Node prints that may not open the port a debugger talks to it through.
var noInspector = regexp.MustCompile(`inspector on \S+ failed`)

const offlineNote = "\n[The debugger and the program that it runs have no network, on Linux not even a port of this machine. " +
	"What needs one cannot be debugged here: look at it with bash, which can ask for the network.]"

// explainOffline tells the model of the sandbox what it would otherwise look for in the program,
// or try again and again.
func (m *Manager) explainOffline(out tools.CallOutput) tools.CallOutput {
	if m != nil && m.sandboxed && (tools.OfflineFailure(out.Content) != "" || noInspector.MatchString(out.Content)) {
		out.Content += offlineNote
	}
	return out
}
