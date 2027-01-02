package dap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	maxExceptionFilters    = 16
	maxExceptionFilterName = 64
	maxUnplacedShown       = 8
)

// BreakRequest specifies a debug_break call. Action is set (the default),
// remove, list or exceptions.
type BreakRequest struct {
	Action     string
	File       string
	Line       int
	Condition  string
	Log        string
	Exceptions []string
}

// BreakpointInfo summarizes one queued or active workspace breakpoint. With Log
// it is a logpoint, which prints the message and does not pause.
type BreakpointInfo struct {
	File      string
	Line      int
	Condition string
	Log       string
	Verified  bool
	id        int    // the running adapter's
	note      string // what the adapter says about it
	// outside is set when the user let its code run in a process outside the
	// sandbox.
	outside bool
}

// code returns what the adapter evaluates at the breakpoint, "" for nothing,
// and whether that only reads.
func (b BreakpointInfo) code() (expr string, pure bool) {
	evaluatesLog := strings.ContainsAny(b.Log, "{}")
	if b.Condition == "" && !evaluatesLog {
		return "", true
	}
	pure = b.Condition == "" || isPureInspectionExpr(b.Condition)
	if evaluatesLog {
		// A brace left over means that the adapter may read the message otherwise.
		pure = pure && !strings.ContainsAny(logExpression.ReplaceAllString(b.Log, ""), "{}")
		for _, match := range logExpression.FindAllStringSubmatch(b.Log, -1) {
			pure = pure && isPureInspectionExpr(match[1])
		}
	}
	expr = b.Condition
	if b.Log != "" {
		expr = strings.TrimSpace(expr + " log " + strconv.Quote(b.Log))
	}
	return expr, pure
}

func (b BreakpointInfo) place() string { return fmt.Sprintf("%s:%d", b.File, b.Line) }

func (b BreakpointInfo) kind() string {
	switch {
	case b.Log != "":
		return "logpoint"
	case b.Condition != "":
		return "conditional breakpoint"
	default:
		return "breakpoint"
	}
}

// String is the breakpoint as lists show it.
func (b BreakpointInfo) String() string {
	s := b.place()
	if b.Condition != "" {
		s += " if " + b.Condition
	}
	if b.Log != "" {
		s += " log " + strconv.Quote(b.Log)
	}
	return s
}

// Break sets, removes or lists breakpoints, or chooses the exceptions that
// pause. Without a session the changes wait for the next debug_start. In the program of another
// agent they would stop it, or have it compute something.
func (m *Manager) Break(ctx context.Context, req BreakRequest) (tools.CallOutput, error) {
	if denied := cmp.Or(m.refusal(ctx, "debug_break"), m.inUse(ctx)); denied != nil {
		return *denied, nil
	}
	switch req.Action {
	case "", "set":
		return m.setBreakpoint(ctx, req)
	case "remove", "exceptions", "list":
		if out, err := m.confirmHookAsk(ctx, req.Action); out != nil || err != nil {
			return deref(out), err
		}
	default:
		return errorOutput("debug_break: action must be set, remove, list or exceptions"), nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()
	if used := m.inUse(ctx); used != nil { // since the question
		return *used, nil
	}
	switch req.Action {
	case "remove":
		return m.removeBreakpoints(ctx, req)
	case "exceptions":
		return m.setExceptions(ctx, req.Exceptions)
	default:
		return m.listBreakpoints(), nil
	}
}

func deref(out *tools.CallOutput) tools.CallOutput {
	if out == nil {
		return tools.CallOutput{}
	}
	return *out
}

// confirmHookAsk asks what a PreToolUse hook wants asked about a debug_break
// that has no dialog of its own.
func (m *Manager) confirmHookAsk(ctx context.Context, label string) (*tools.CallOutput, error) {
	hookAsk := tools.HookForceAskFromContext(ctx)
	if hookAsk == "" {
		return nil, nil
	}
	confirmer, _ := m.approver.(tools.HookAskConfirmer)
	return tools.ConfirmHookAsk(ctx, confirmer, func(msg string) { m.notifyApproval(ctx, msg) }, "debug_break", "debug_break "+label, hookAsk)
}

// oneExpression checks text the adapter evaluates.
func oneExpression(what, text string) error {
	if strings.ContainsAny(text, "\x00\r\n") {
		return fmt.Errorf("%s must be a single line without NUL bytes", what)
	}
	if len(text) > maxConditionBytes {
		return fmt.Errorf("%s exceeds %d bytes", what, maxConditionBytes)
	}
	return nil
}

func (m *Manager) setBreakpoint(ctx context.Context, req BreakRequest) (tools.CallOutput, error) {
	if req.Line < 1 {
		return errorOutput("debug_break: line must be >= 1"), nil
	}
	bp := BreakpointInfo{Line: req.Line, Condition: strings.TrimSpace(req.Condition), Log: strings.TrimSpace(req.Log)}
	if err := cmp.Or(oneExpression("condition", bp.Condition), oneExpression("log", bp.Log)); err != nil {
		return errorOutput("debug_break: " + err.Error()), nil
	}
	_, slashRel, lineCount, err := m.resolveBreakpointFile(ctx, req.File)
	if err != nil {
		return errorOutput("debug_break: " + err.Error()), nil
	}
	if req.Line > lineCount {
		return errorOutput(fmt.Sprintf("debug_break: line %d exceeds %s length (%d lines)", req.Line, slashRel, lineCount)), nil
	}
	bp.File = slashRel
	_, pure := bp.code()
	bp.outside = m.outsideReason(pure) != "" // the question below says so
	if out, err := m.authorizeBreakpoint(ctx, bp); out != nil || err != nil {
		return deref(out), err
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()
	if used := m.inUse(ctx); used != nil { // since the question
		return *used, nil
	}
	client := m.liveClient()
	if client != nil && bp.Log != "" && !client.caps.LogPoints {
		return errorOutput("debug_break: this debug adapter has no logpoints"), nil
	}
	if !m.putBreakpoint(bp) {
		return errorOutput(fmt.Sprintf("debug_break: at most %d breakpoints are allowed; take some away with action remove", maxBreakpoints)), nil
	}
	if client == nil {
		return tools.CallOutput{
			Content: fmt.Sprintf("%s queued at %s (applies on debug_start)", bp.kind(), bp.place()),
			Summary: "queued " + bp.place(),
		}, nil
	}

	results, err := m.sendFile(ctx, client, slashRel)
	if err != nil {
		return breakFailed(ctx, err)
	}
	var res BreakpointResult
	m.mu.Lock()
	i := slices.IndexFunc(m.breakpoints[slashRel], func(b BreakpointInfo) bool { return b.Line == bp.Line })
	m.mu.Unlock()
	if i >= 0 && i < len(results) {
		res = results[i]
	}
	statusWord := "set"
	if res.Verified {
		statusWord = "verified"
	}
	body := fmt.Sprintf("%s %s at %s", bp.kind(), statusWord, bp.place())
	if bp.Condition != "" {
		body += fmt.Sprintf(" (condition: %s)", bp.Condition)
	}
	if note := strings.TrimSpace(res.Message); note != "" {
		body += "\nadapter note: " + note
	}
	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_break", body),
		Summary: statusWord + " " + bp.place(),
	}, nil
}

func breakFailed(ctx context.Context, err error) (tools.CallOutput, error) {
	if ctx.Err() != nil {
		return tools.CallOutput{}, ctx.Err()
	}
	return errorOutput("debug_break failed: " + sanitizeInline(err.Error(), 320)), nil
}

// logExpression is one {expression} of a log message, without nested braces.
var logExpression = regexp.MustCompile(`\{([^{}]*)\}`)

// authorizeBreakpoint asks about the code a breakpoint has evaluated: its
// condition and the expressions in its log message.
func (m *Manager) authorizeBreakpoint(ctx context.Context, bp BreakpointInfo) (*tools.CallOutput, error) {
	expr, pure := bp.code()
	if expr == "" {
		return m.confirmHookAsk(ctx, bp.place())
	}
	return m.authorizeEvalExpr(ctx, "debug_break", expr, pure, nil, bp.place())
}

// putBreakpoint stores bp in place of the one on its line. It reports false when
// that would be one too many. The caller holds opMu.
func (m *Manager) putBreakpoint(bp BreakpointInfo) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	byLine := func(b BreakpointInfo, line int) int { return cmp.Compare(b.Line, line) }
	list := m.breakpoints[bp.File]
	i, found := slices.BinarySearchFunc(list, bp.Line, byLine)
	if found {
		list[i] = bp
		return true
	}
	if len(flattenBreakpoints(m.breakpoints)) >= maxBreakpoints {
		return false
	}
	m.breakpoints[bp.File] = slices.Insert(list, i, bp)
	return true
}

// removeBreakpoints takes away the breakpoint at file and line, all of a file, or
// all. The file is looked up by name: it may be gone.
func (m *Manager) removeBreakpoints(ctx context.Context, req BreakRequest) (tools.CallOutput, error) {
	file := strings.TrimSpace(req.File)
	if file == "" && req.Line != 0 {
		return errorOutput("debug_break: line needs file"), nil
	}
	if file != "" {
		if rel, err := filepath.Rel(m.canonWorktree, file); err == nil && filepath.IsAbs(file) {
			file = rel
		}
		file = filepath.ToSlash(filepath.Clean(file))
	}

	var gone []string
	touched := map[string]bool{}
	m.mu.Lock()
	for name, list := range m.breakpoints {
		if file != "" && name != file {
			continue
		}
		m.breakpoints[name] = slices.DeleteFunc(list, func(b BreakpointInfo) bool {
			if req.Line != 0 && b.Line != req.Line {
				return false
			}
			gone = append(gone, b.place())
			touched[name] = true
			return true
		})
	}
	m.mu.Unlock()
	if len(gone) == 0 {
		return errorOutput("debug_break: no such breakpoint; action list shows them"), nil
	}
	if client := m.liveClient(); client != nil {
		for _, name := range slices.Sorted(maps.Keys(touched)) {
			if _, err := m.sendFile(ctx, client, name); err != nil {
				return breakFailed(ctx, err)
			}
		}
	}
	slices.Sort(gone)
	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_break", "removed "+strings.Join(gone, ", ")),
		Summary: fmt.Sprintf("removed %d", len(gone)),
	}, nil
}

func (m *Manager) listBreakpoints() tools.CallOutput {
	list := m.currentBreakpoints()
	m.mu.Lock()
	chosen := m.exceptions
	m.mu.Unlock()
	client := m.liveClient()

	lines := make([]string, 0, len(list)+2)
	for _, bp := range list {
		line := bp.String()
		if client != nil && !bp.Verified {
			line += " (not verified by the adapter)"
		}
		lines = append(lines, line)
	}
	if len(list) == 0 {
		lines = append(lines, "no breakpoints")
	}
	switch {
	case chosen == nil:
		lines = append(lines, "exceptions that pause: the adapter's default")
	case len(chosen) == 0:
		lines = append(lines, "exceptions that pause: none")
	default:
		lines = append(lines, "exceptions that pause: "+strings.Join(chosen, ", "))
	}
	if client != nil {
		lines = append(lines, "exception filters of this adapter: "+client.caps.filterNames())
	}
	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_break", strings.Join(lines, "\n")),
		Summary: fmt.Sprintf("%d breakpoints", len(list)),
	}
}

func (m *Manager) setExceptions(ctx context.Context, names []string) (tools.CallOutput, error) {
	if len(names) > maxExceptionFilters {
		return errorOutput(fmt.Sprintf("debug_break: at most %d exceptions are allowed", maxExceptionFilters)), nil
	}
	chosen := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" || len(name) > maxExceptionFilterName {
			return errorOutput(fmt.Sprintf("debug_break: an exception filter has 1 to %d bytes", maxExceptionFilterName)), nil
		}
		chosen = append(chosen, name)
	}
	when := " (applies on debug_start)"
	if client := m.liveClient(); client != nil {
		if err := m.sendExceptions(ctx, client, chosen); err != nil {
			return breakFailed(ctx, err)
		}
		when = ""
	}
	m.mu.Lock()
	m.exceptions = chosen
	m.mu.Unlock()
	what := "no exception pauses"
	if len(chosen) > 0 {
		what = "exceptions that pause: " + strings.Join(chosen, ", ")
	}
	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("debug_break", what+when),
		Summary: fmt.Sprintf("%d exception filters", len(chosen)),
	}, nil
}

// liveClient is the adapter of the running session, or nil.
func (m *Manager) liveClient() *Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session == nil || m.session.client.Dead() {
		return nil
	}
	return m.session.client
}

// currentBreakpoints lists the breakpoints with what the adapter says about them
// now: some place one only when its file is loaded.
func (m *Manager) currentBreakpoints() []BreakpointInfo {
	return m.breakpointsOf(m.liveClient())
}

// breakpointsOf lists the breakpoints with what the adapter behind client has said about them;
// nil is for no adapter.
func (m *Manager) breakpointsOf(client *Client) []BreakpointInfo {
	m.mu.Lock()
	list := flattenBreakpoints(m.breakpoints)
	m.mu.Unlock()
	if client == nil {
		return list
	}
	client.stateMu.Lock()
	defer client.stateMu.Unlock()
	for i := range list {
		if verified, known := client.placed[list[i].id]; known {
			list[i].Verified = verified
		}
	}
	return list
}

// withUnplaced adds to body, once in a session, the breakpoints that are at no code of the
// program. It runs past them, and without a word it looks as if it had never got there. An
// adapter that places some later is believed only once the program has ended.
func (m *Manager) withUnplaced(sess *activeSession, body string, ended bool) string {
	if sess.saidUnplaced || sess.adapter.Spec.PlacesLate && !ended {
		return body
	}
	sess.saidUnplaced = true
	var lines []string
	for _, bp := range m.breakpointsOf(sess.client) {
		if !bp.Verified {
			lines = append(lines, strings.TrimSuffix(bp.place()+": "+sanitizeInline(bp.note, 160), ": "))
		}
	}
	if len(lines) == 0 {
		return body
	}
	shown := lines[:min(len(lines), maxUnplacedShown)]
	body += "\nbreakpoints without a place in this program, which it does not stop at:\n  " + strings.Join(shown, "\n  ")
	if more := len(lines) - len(shown); more > 0 {
		body += fmt.Sprintf("\n  ... (%d more)", more)
	}
	return body
}

// runsOutside reports whether the code of b may do more than read when the
// session is attached to a running process of that language, "" if it is not.
func runsOutside(attachedTo string, b BreakpointInfo) bool {
	expr, pure := b.code()
	return expr != "" && mayRunCode(attachedTo, pure)
}

// allowOutside lists the queued breakpoints whose code may run in a process of
// that language and returns what marks them as allowed to.
func (m *Manager) allowOutside(language string) (list []string, allow func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	asked := map[BreakpointInfo]bool{}
	for _, b := range flattenBreakpoints(m.breakpoints) {
		if runsOutside(language, b) {
			asked[b] = true
			list = append(list, b.String())
		}
	}
	return list, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, queued := range m.breakpoints {
			for i := range queued {
				queued[i].outside = queued[i].outside || asked[queued[i]]
			}
		}
	}
}

// sendAll gives a new session the queued breakpoints and exceptions.
func (m *Manager) sendAll(ctx context.Context, client *Client) error {
	m.mu.Lock()
	queued := flattenBreakpoints(m.breakpoints)
	files := slices.Sorted(maps.Keys(m.breakpoints))
	chosen := m.exceptions
	m.mu.Unlock()
	if i := slices.IndexFunc(queued, func(b BreakpointInfo) bool { return b.Log != "" }); i >= 0 && !client.caps.LogPoints {
		return fmt.Errorf("this debug adapter has no logpoints; remove the one at %s", queued[i].place())
	}
	for _, slashRel := range files {
		if _, err := m.sendFile(ctx, client, slashRel); err != nil {
			return fmt.Errorf("setBreakpoints %s: %w", slashRel, err)
		}
	}
	return m.sendExceptions(ctx, client, chosen)
}

// sendFile gives the adapter the breakpoints of one file, which replace those it
// had there, and records which it could place.
func (m *Manager) sendFile(ctx context.Context, client *Client, slashRel string) ([]BreakpointResult, error) {
	m.mu.Lock()
	queued := slices.Clone(m.breakpoints[slashRel])
	m.mu.Unlock()
	if i := slices.IndexFunc(queued, func(b BreakpointInfo) bool { return !b.outside && runsOutside(client.attachedTo, b) }); i >= 0 {
		return nil, fmt.Errorf("the breakpoint at %s may run code in the attached process and was not allowed to; set it again", queued[i].place())
	}
	list := toSourceBreakpoints(queued)
	ctx, cancel := context.WithTimeout(ctx, m.callWait)
	defer cancel()
	results, err := client.SetBreakpoints(ctx, filepath.Join(m.canonWorktree, filepath.FromSlash(slashRel)), list)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.breakpoints[slashRel]
	for i := range min(len(cur), len(results)) {
		cur[i].Verified, cur[i].id, cur[i].note = results[i].Verified, results[i].ID, strings.TrimSpace(results[i].Message)
	}
	return results, nil
}

// sendExceptions chooses the exceptions that pause; nil leaves the choice to
// the adapter, which expects to be told its own defaults.
func (m *Manager) sendExceptions(ctx context.Context, client *Client, chosen []string) error {
	offered := client.caps.ExceptionFilters
	if chosen == nil {
		for _, f := range offered {
			if f.Default {
				chosen = append(chosen, f.Filter)
			}
		}
	}
	for _, name := range chosen {
		if !slices.ContainsFunc(offered, func(f ExceptionFilter) bool { return f.Filter == name }) {
			return fmt.Errorf("this debug adapter has no exception filter %q; it has: %s", name, client.caps.filterNames())
		}
	}
	if len(offered) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, m.callWait)
	defer cancel()
	if err := client.SetExceptionBreakpoints(ctx, chosen); err != nil {
		return errors.Join(errors.New("choose the exceptions that pause"), err)
	}
	return nil
}

func toSourceBreakpoints(list []BreakpointInfo) []SourceBreakpoint {
	out := make([]SourceBreakpoint, len(list))
	for i, bp := range list {
		out[i] = SourceBreakpoint{Line: bp.Line, Condition: bp.Condition, LogMessage: bp.Log}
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
