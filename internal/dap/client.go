// Package dap implements kode's Debug Adapter Protocol (DAP) client, adapter
// process-group/sandbox management, debug_* tools, and /debug session status.
package dap

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	// maxDAPFrameBytes caps incoming and outgoing DAP Content-Length payloads
	// so a hostile or malfunctioning debug adapter cannot trigger huge memory
	// allocations.
	maxDAPFrameBytes    = 4 << 20 // 4 MiB
	maxDAPHeaderLines   = 24
	maxDAPHeaderLineLen = 4096
	defaultCallWait     = 10 * time.Second
	defaultLaunchWait   = 30 * time.Second
	writeQueueFrames    = 64

	maxCapturedOutputLines = 64
	maxCapturedOutputBytes = 16 << 10
	maxCapturedLineBytes   = 512

	// exitProbeInterval is how often a wait for the target asks whether it
	// has exited without the adapter saying so.
	exitProbeInterval = 200 * time.Millisecond
)

// exitedRefusal is how Delve refuses a request about a process that has exited.
var exitedRefusal = regexp.MustCompile(`has exited with status (-?\d+)`)

var errClientClosed = errors.New("dap client is closed")

// Message is the Debug Adapter Protocol base wire envelope.
type Message struct {
	Seq        int64           `json:"seq"`
	Type       string          `json:"type"` // "request", "response", "event"
	Command    string          `json:"command,omitempty"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	RequestSeq int64           `json:"request_seq,omitempty"`
	Success    bool            `json:"success,omitempty"`
	Message    string          `json:"message,omitempty"`
	Event      string          `json:"event,omitempty"`
	Body       json.RawMessage `json:"body,omitempty"`
}

type outgoingMessage struct {
	Seq        int64  `json:"seq"`
	Type       string `json:"type"`
	Command    string `json:"command,omitempty"`
	Arguments  any    `json:"arguments,omitempty"`
	RequestSeq int64  `json:"request_seq,omitempty"`
	Success    bool   `json:"success"`
	Message    string `json:"message,omitempty"`
	Body       any    `json:"body,omitempty"`
}

type dapReply struct {
	body json.RawMessage
	err  error
}

// AdapterError represents a DAP response with success=false.
type AdapterError struct {
	Command string
	Message string
	Detail  string
}

func (e *AdapterError) Error() string {
	msg := strings.TrimSpace(e.Message)
	detail := strings.TrimSpace(e.Detail)
	switch {
	case detail != "" && msg != "" && !strings.Contains(detail, msg):
		return fmt.Sprintf("dap %s: %s (%s)", e.Command, msg, detail)
	case detail != "":
		return fmt.Sprintf("dap %s: %s", e.Command, detail)
	case msg != "":
		return fmt.Sprintf("dap %s: %s", e.Command, msg)
	default:
		return fmt.Sprintf("dap %s failed", e.Command)
	}
}

// SourceBreakpoint is one 1-based line breakpoint sent in setBreakpoints.
type SourceBreakpoint struct {
	Line       int    `json:"line"`
	Condition  string `json:"condition,omitempty"`
	LogMessage string `json:"logMessage,omitempty"`
}

// ExceptionFilter is one kind of exception the adapter can pause at.
type ExceptionFilter struct {
	Filter  string `json:"filter"`
	Default bool   `json:"default"`
}

// Capabilities is what kode uses of an adapter's answer to initialize.
type Capabilities struct {
	LogPoints        bool              `json:"supportsLogPoints"`
	ExceptionFilters []ExceptionFilter `json:"exceptionBreakpointFilters"`
}

func (c Capabilities) filterNames() string {
	names := make([]string, len(c.ExceptionFilters))
	for i, f := range c.ExceptionFilters {
		names[i] = f.Filter
	}
	return cmp.Or(strings.Join(names, ", "), "none")
}

// BreakpointResult is one verified/unverified breakpoint returned by the adapter.
type BreakpointResult struct {
	ID       int    `json:"id,omitempty"`
	Verified bool   `json:"verified"`
	Message  string `json:"message,omitempty"`
	Line     int    `json:"line,omitempty"`
}

// Thread describes one target execution thread (goroutine in Delve).
type Thread struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// Source identifies a source file in a DAP stack frame.
type Source struct {
	Name string `json:"name,omitempty"`
	Path string `json:"path,omitempty"`
}

// StackFrame is one frame returned by stackTrace.
type StackFrame struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Source Source `json:"source"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// Scope groups variables in a stack frame (Arguments, Locals, Globals).
type Scope struct {
	Name               string `json:"name"`
	VariablesReference int    `json:"variablesReference"`
	Expensive          bool   `json:"expensive"`
}

// Variable is one inspected variable or struct/slice member.
type Variable struct {
	Name               string `json:"name"`
	Value              string `json:"value"`
	Type               string `json:"type,omitempty"`
	EvaluateName       string `json:"evaluateName,omitempty"`
	VariablesReference int    `json:"variablesReference"`
}

// EvaluateResult holds the result of a DAP evaluate request.
type EvaluateResult struct {
	Result             string `json:"result"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
}

// RuntimeState snapshots the target's execution state tracked from DAP events.
type RuntimeState struct {
	Seq         uint64
	Paused      bool
	ThreadID    int
	Reason      string
	Description string
	Text        string
	Terminated  bool
	Exited      bool
	ExitCode    int
}

// childSession is what an adapter wants the client to start with startDebugging.
type childSession struct {
	Request       string         `json:"request"`
	Configuration map[string]any `json:"configuration"`
}

// outputTail is the recent output of the target.
type outputTail struct {
	mu    sync.Mutex
	lines []string
	size  int
	// open says that no newline has ended the last line yet.
	open     bool
	category string
	dropped  int
}

// Client multiplexes Debug Adapter Protocol requests, responses, and lifecycle
// events over a single framed byte stream.
type Client struct {
	transport io.ReadWriteCloser
	reader    *bufio.Reader

	writeCh    chan []byte
	writerDone chan struct{}
	nextSeq    atomic.Int64
	caps       Capabilities // set by Initialize, before the client is shared

	pendingMu sync.Mutex
	pending   map[int64]chan dapReply
	closed    bool
	closeErr  error

	initOnce      sync.Once
	initializedCh chan struct{}

	stateMu     sync.Mutex
	state       RuntimeState
	stateNotify chan struct{}
	// placed is what the adapter said about breakpoints after it answered.
	placed map[int]bool

	out *outputTail
	// evalContext and holdsExitBack come from the adapter's spec.
	evalContext   string
	holdsExitBack bool
	// attachedTo is the language of the running process the session is attached
	// to, "" when it started its program itself, in the sandbox.
	attachedTo string
	// children gets the session an adapter asks for; nil refuses all.
	children chan childSession

	closeOnce sync.Once
	done      chan struct{}
}

// NewClient wraps transport and starts its DAP frame reader and writer goroutines.
// parent is the client whose adapter asked for this session, or nil; the output
// of the two is one.
func NewClient(transport io.ReadWriteCloser, spec AdapterSpec, parent *Client) *Client {
	c := &Client{
		transport:     transport,
		reader:        bufio.NewReaderSize(transport, 32*1024),
		writeCh:       make(chan []byte, writeQueueFrames),
		writerDone:    make(chan struct{}),
		pending:       make(map[int64]chan dapReply),
		initializedCh: make(chan struct{}),
		stateNotify:   make(chan struct{}),
		done:          make(chan struct{}),
		out:           &outputTail{},
		placed:        make(map[int]bool),
		evalContext:   spec.EvalContext,
		holdsExitBack: spec.HoldsExitBack,
	}
	switch {
	case parent != nil:
		c.out = parent.out
	case spec.ChildSession:
		c.children = make(chan childSession, 1)
	}
	go c.readLoop()
	go c.writeLoop()
	return c
}

// Dead reports whether the underlying DAP stream has closed.
func (c *Client) Dead() bool {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return c.closed // set before a waiting call returns, and done only after
}

// State returns a snapshot of the target's latest stop/termination state.
func (c *Client) State() RuntimeState {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.state
}

// takeOutput returns the lines printed since it was last called, the recent ones
// with long ones cut, after a note of how many older ones were dropped.
func (c *Client) takeOutput() string {
	c.out.mu.Lock()
	lines := c.out.lines
	dropped := c.out.dropped
	c.out.lines, c.out.size, c.out.dropped, c.out.open = nil, 0, 0, false
	c.out.mu.Unlock()
	for i, line := range lines {
		if len(line) > maxCapturedLineBytes {
			lines[i] = textutil.TruncateUTF8(line, maxCapturedLineBytes) + "..."
		}
	}
	tail := strings.TrimSpace(strings.Join(lines, "\n"))
	if dropped > 0 {
		tail = fmt.Sprintf("[%d earlier line(s) dropped]\n%s", dropped, tail)
	}
	return tail
}

// withOutput appends the output no result has shown yet, if any, to body.
func (c *Client) withOutput(body string) string {
	if tail := c.takeOutput(); tail != "" {
		return body + "\nrecent output:\n" + tail
	}
	return body
}

// MarkRunning clears Paused before sending a resume/step/configurationDone
// request and returns the event sequence watermark to pass to WaitStateSince.
func (c *Client) MarkRunning() uint64 {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.state.Paused = false
	c.state.Reason = ""
	c.state.Description = ""
	c.state.Text = ""
	return c.state.Seq
}

// resume marks the target running, sends the request that lets it run and
// returns the watermark for WaitStateSince. A target whose adapter refuses is
// still paused where it was, unless it refuses because the target has exited.
func (c *Client) resume(ctx context.Context, request func(context.Context) error) (uint64, error) {
	before := c.State()
	seq := c.MarkRunning()
	err := request(ctx)
	if _, refused := errors.AsType[*AdapterError](err); refused && !exitedRefusal.MatchString(err.Error()) {
		c.stateMu.Lock()
		if c.state.Seq == seq {
			c.state = before
		}
		c.stateMu.Unlock()
	}
	return seq, err
}

// WaitStateSince blocks until a stopped, terminated, or exited event arrives
// with Seq > sinceSeq, or until ctx expires or the adapter disconnects.
func (c *Client) WaitStateSince(ctx context.Context, sinceSeq uint64) (RuntimeState, error) {
	probe := time.NewTicker(exitProbeInterval)
	defer probe.Stop()
	sawExit := false
	for {
		c.stateMu.Lock()
		st := c.state
		ch := c.stateNotify
		c.stateMu.Unlock()

		if st.Seq > sinceSeq && (st.Paused || st.Terminated || st.Exited) {
			return st, nil
		}
		if st.Terminated || st.Exited {
			return st, nil
		}

		select {
		case <-ch:
		case <-probe.C:
			if code, exited := c.heldBackExit(ctx); exited {
				// Recorded on the second sighting, which leaves the last
				// output time to arrive.
				if sawExit {
					c.noteExit(code)
				}
				sawExit = true
			}
		case <-c.done:
			c.stateMu.Lock()
			final := c.state
			c.stateMu.Unlock()
			if final.Paused || final.Terminated || final.Exited {
				return final, nil
			}
			return final, c.streamErr()
		case <-ctx.Done():
			return st, ctx.Err()
		}
	}
}

// heldBackExit asks for a stack to learn whether the target has exited while
// the adapter still holds its exited event back: Delve sends that event only
// once every process holding the target's output, a child of it for one, has
// closed it.
func (c *Client) heldBackExit(ctx context.Context) (int, bool) {
	if !c.holdsExitBack {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, _, err := c.StackTrace(ctx, 1, 1)
	if err == nil {
		return 0, false
	}
	match := exitedRefusal.FindStringSubmatch(err.Error())
	if match == nil {
		return 0, false
	}
	code, err := strconv.Atoi(match[1])
	return code, err == nil
}

// settledState is State, asking the adapter about a program that looks running:
// when a held back exit comes after the last wait, nothing else records it.
func (c *Client) settledState(ctx context.Context) RuntimeState {
	st := c.State()
	if st.Paused || st.Terminated || st.Exited {
		return st
	}
	if _, exited := c.heldBackExit(ctx); !exited {
		return st
	}
	// The wait records it, once the last output had time to arrive.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	st, _ = c.WaitStateSince(ctx, st.Seq)
	return st
}

// noteExit records that the target exited with code and wakes the waiters.
func (c *Client) noteExit(code int) {
	c.stateMu.Lock()
	c.state.Seq++
	c.state.Paused = false
	c.state.Exited = true
	c.state.ExitCode = code
	oldCh := c.stateNotify
	c.stateNotify = make(chan struct{})
	c.stateMu.Unlock()
	close(oldCh)
}

// Initialize sends the DAP initialize request and waits for capabilities.
func (c *Client) Initialize(ctx context.Context, adapterID string) error {
	if strings.TrimSpace(adapterID) == "" {
		adapterID = "dlv"
	}
	args := map[string]any{
		"clientID":        "kode",
		"clientName":      "kode",
		"adapterID":       adapterID,
		"pathFormat":      "path",
		"linesStartAt1":   true,
		"columnsStartAt1": true,
	}
	if err := c.Call(ctx, "initialize", args, &c.caps); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	return nil
}

// AsyncCall queues a DAP request without blocking for its response yet. Used
// for "launch", because DAP adapters emit the "initialized" event (and expect
// setBreakpoints + configurationDone) before completing the launch response.
func (c *Client) AsyncCall(ctx context.Context, command string, arguments any) (<-chan dapReply, func(), error) {
	seq := c.nextSeq.Add(1)
	replyCh := make(chan dapReply, 1)

	c.pendingMu.Lock()
	if c.closed {
		err := c.closeErr
		c.pendingMu.Unlock()
		if err == nil {
			err = errClientClosed
		}
		return nil, func() { /* no request was queued */ }, err
	}
	c.pending[seq] = replyCh
	c.pendingMu.Unlock()

	cleanup := func() {
		c.pendingMu.Lock()
		delete(c.pending, seq)
		c.pendingMu.Unlock()
	}

	req := map[string]any{
		"seq":     seq,
		"type":    "request",
		"command": command,
	}
	if arguments != nil {
		req["arguments"] = arguments
	}
	if err := c.send(ctx, req); err != nil {
		cleanup()
		return nil, func() { /* the request was never sent, so nothing is pending */ }, err
	}
	return replyCh, cleanup, nil
}

// WaitInitialized waits for the adapter's "initialized" event, or an early
// failure on launchReplyCh (for example a compiler build error in dlv dap).
func (c *Client) WaitInitialized(ctx context.Context, launchReplyCh <-chan dapReply) (*dapReply, error) {
	var earlyLaunch *dapReply
	for {
		select {
		case <-c.initializedCh:
			return earlyLaunch, nil
		case rep := <-launchReplyCh:
			if rep.err != nil {
				return &rep, rep.err
			}
			// Some adapters reply to launch before emitting initialized; keep
			// the launch reply and continue waiting for initialized.
			earlyLaunch = &rep
			launchReplyCh = nil
		case <-c.done:
			return earlyLaunch, c.streamErr()
		case <-ctx.Done():
			return earlyLaunch, ctx.Err()
		}
	}
}

// SetBreakpoints replaces all breakpoints for absFilePath on the adapter.
func (c *Client) SetBreakpoints(ctx context.Context, absFilePath string, bps []SourceBreakpoint) ([]BreakpointResult, error) {
	if bps == nil {
		bps = []SourceBreakpoint{}
	}
	args := map[string]any{
		"source":      map[string]any{"path": absFilePath},
		"breakpoints": bps,
	}
	var resp struct {
		Breakpoints []BreakpointResult `json:"breakpoints"`
	}
	if err := c.Call(ctx, "setBreakpoints", args, &resp); err != nil {
		return nil, err
	}
	return resp.Breakpoints, nil
}

// SetExceptionBreakpoints replaces the exception filters that pause the target.
func (c *Client) SetExceptionBreakpoints(ctx context.Context, filters []string) error {
	return c.Call(ctx, "setExceptionBreakpoints", map[string]any{"filters": append([]string{}, filters...)}, nil)
}

// ConfigurationDone signals the end of initial breakpoint configuration.
func (c *Client) ConfigurationDone(ctx context.Context) error {
	return c.Call(ctx, "configurationDone", map[string]any{}, nil)
}

// Threads queries active target threads.
func (c *Client) Threads(ctx context.Context) ([]Thread, error) {
	var resp struct {
		Threads []Thread `json:"threads"`
	}
	if err := c.Call(ctx, "threads", map[string]any{}, &resp); err != nil {
		return nil, err
	}
	return resp.Threads, nil
}

// StackTrace fetches up to levels stack frames for threadID.
func (c *Client) StackTrace(ctx context.Context, threadID, levels int) ([]StackFrame, int, error) {
	args := map[string]any{
		"threadId":   threadID,
		"startFrame": 0,
		"levels":     levels,
	}
	var resp struct {
		StackFrames []StackFrame `json:"stackFrames"`
		TotalFrames int          `json:"totalFrames"`
	}
	if err := c.Call(ctx, "stackTrace", args, &resp); err != nil {
		return nil, 0, err
	}
	return resp.StackFrames, resp.TotalFrames, nil
}

// Scopes fetches variable scopes for frameID.
func (c *Client) Scopes(ctx context.Context, frameID int) ([]Scope, error) {
	var resp struct {
		Scopes []Scope `json:"scopes"`
	}
	if err := c.Call(ctx, "scopes", map[string]any{"frameId": frameID}, &resp); err != nil {
		return nil, err
	}
	return resp.Scopes, nil
}

// Variables fetches child variables for variablesRef, asking for at most count items.
func (c *Client) Variables(ctx context.Context, variablesRef, count int) ([]Variable, error) {
	args := map[string]any{
		"variablesReference": variablesRef,
	}
	if count > 0 {
		args["start"] = 0
		args["count"] = count
	}
	var resp struct {
		Variables []Variable `json:"variables"`
	}
	if err := c.Call(ctx, "variables", args, &resp); err != nil {
		return nil, err
	}
	return resp.Variables, nil
}

// Continue resumes execution of threadID.
func (c *Client) Continue(ctx context.Context, threadID int) error {
	return c.Call(ctx, "continue", map[string]any{"threadId": threadID}, nil)
}

// Step performs a single step ("over" -> next, "in" -> stepIn, "out" -> stepOut) on threadID.
func (c *Client) Step(ctx context.Context, kind string, threadID int) error {
	var cmd string
	switch kind {
	case "over":
		cmd = "next"
	case "in":
		cmd = "stepIn"
	case "out":
		cmd = "stepOut"
	default:
		return fmt.Errorf("unknown step kind %q (want over, in, or out)", kind)
	}
	return c.Call(ctx, cmd, map[string]any{"threadId": threadID}, nil)
}

// Evaluate evaluates expr in frameID.
func (c *Client) Evaluate(ctx context.Context, expr string, frameID int) (EvaluateResult, error) {
	args := map[string]any{
		"expression": expr,
		"context":    cmp.Or(c.evalContext, "repl"),
	}
	if frameID >= 0 {
		args["frameId"] = frameID
	}
	var resp EvaluateResult
	if err := c.Call(ctx, "evaluate", args, &resp); err != nil {
		return EvaluateResult{}, err
	}
	return resp, nil
}

// Disconnect politely asks the adapter to terminate the debuggee and shut down.
func (c *Client) Disconnect(ctx context.Context, terminateDebuggee bool) error {
	return c.Call(ctx, "disconnect", map[string]any{
		"restart":           false,
		"terminateDebuggee": terminateDebuggee,
	}, nil)
}

// Call sends a synchronous DAP request and awaits its matching response.
func (c *Client) Call(ctx context.Context, command string, arguments any, out any) error {
	replyCh, cleanup, err := c.AsyncCall(ctx, command, arguments)
	if err != nil {
		return err
	}
	defer cleanup()

	select {
	case rep := <-replyCh:
		if rep.err != nil {
			return rep.err
		}
		if out != nil && len(rep.body) > 0 && string(rep.body) != "null" {
			if err := json.Unmarshal(rep.body, out); err != nil {
				return fmt.Errorf("decode %s body: %w", command, err)
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close closes the underlying transport, wakes blocked callers, and waits for
// reader and writer goroutines to exit.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.transport.Close()
		c.failAllPending(errClientClosed)
		<-c.done
		<-c.writerDone
	})
	return err
}

func (c *Client) streamErr() error {
	c.pendingMu.Lock()
	err := c.closeErr
	c.pendingMu.Unlock()
	if err == nil {
		return errClientClosed
	}
	return err
}

func encodeDAPFrame(msg any) ([]byte, error) {
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal dap message: %w", err)
	}
	if len(payload) > maxDAPFrameBytes {
		return nil, fmt.Errorf("dap frame exceeds %d MiB limit", maxDAPFrameBytes>>20)
	}
	frame := make([]byte, 0, len(payload)+32)
	frame = fmt.Appendf(frame, "Content-Length: %d\r\n\r\n", len(payload))
	return append(frame, payload...), nil
}

func (c *Client) send(ctx context.Context, msg any) error {
	frame, err := encodeDAPFrame(msg)
	if err != nil {
		return err
	}
	select {
	case c.writeCh <- frame:
		return nil
	case <-c.writerDone:
		return errClientClosed
	case <-c.done:
		return errClientClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) writeLoop() {
	defer crash.Recover()
	defer close(c.writerDone)
	for {
		select {
		case frame := <-c.writeCh:
			if _, err := c.transport.Write(frame); err != nil {
				// A peer that takes no more requests is gone: ending the
				// stream fails every waiting call and marks the client dead.
				_ = c.transport.Close()
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *Client) readLoop() {
	defer crash.Recover()
	defer close(c.done)
	for {
		payload, err := readOneDAPFrame(c.reader)
		if err != nil {
			c.failAllPending(err)
			c.wakeStateWaiters()
			return
		}
		var msg Message
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "response":
			c.dispatchResponse(msg)
		case "event":
			c.dispatchEvent(msg)
		case "request":
			go c.answerAdapterRequest(msg)
		}
	}
}

func (c *Client) dispatchResponse(msg Message) {
	c.pendingMu.Lock()
	ch, ok := c.pending[msg.RequestSeq]
	if ok {
		delete(c.pending, msg.RequestSeq)
	}
	c.pendingMu.Unlock()
	if !ok {
		return
	}
	if !msg.Success {
		detail := extractErrorBodyFormat(msg.Body)
		ch <- dapReply{err: &AdapterError{
			Command: msg.Command,
			Message: msg.Message,
			Detail:  detail,
		}}
		return
	}
	ch <- dapReply{body: msg.Body}
}

func extractErrorBodyFormat(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var body struct {
		Error struct {
			Format    string            `json:"format"`
			Variables map[string]string `json:"variables"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Error.Format == "" {
		return ""
	}
	out := body.Error.Format
	for k, v := range body.Error.Variables {
		out = strings.ReplaceAll(out, "{"+k+"}", v)
	}
	return out
}

func (c *Client) dispatchEvent(msg Message) {
	switch msg.Event {
	case "initialized":
		c.initOnce.Do(func() { close(c.initializedCh) })

	case "stopped":
		var body struct {
			Reason      string `json:"reason"`
			Description string `json:"description"`
			ThreadID    int    `json:"threadId"`
			Text        string `json:"text"`
		}
		_ = json.Unmarshal(msg.Body, &body)

		c.stateMu.Lock()
		c.state.Seq++
		c.state.Paused = true
		c.state.ThreadID = body.ThreadID
		c.state.Reason = body.Reason
		c.state.Description = body.Description
		c.state.Text = body.Text
		oldCh := c.stateNotify
		c.stateNotify = make(chan struct{})
		c.stateMu.Unlock()
		close(oldCh)

	case "continued":
		c.stateMu.Lock()
		c.state.Seq++
		c.state.Paused = false
		oldCh := c.stateNotify
		c.stateNotify = make(chan struct{})
		c.stateMu.Unlock()
		close(oldCh)

	case "terminated":
		c.stateMu.Lock()
		c.state.Seq++
		c.state.Paused = false
		c.state.Terminated = true
		oldCh := c.stateNotify
		c.stateNotify = make(chan struct{})
		c.stateMu.Unlock()
		close(oldCh)

	case "exited":
		var body struct {
			ExitCode int `json:"exitCode"`
		}
		_ = json.Unmarshal(msg.Body, &body)
		c.noteExit(body.ExitCode)

	case "breakpoint":
		var body struct {
			Breakpoint BreakpointResult `json:"breakpoint"`
		}
		c.stateMu.Lock()
		if json.Unmarshal(msg.Body, &body) == nil && len(c.placed) < 4*maxBreakpoints {
			c.placed[body.Breakpoint.ID] = body.Breakpoint.Verified
		}
		c.stateMu.Unlock()

	case "output":
		var body struct {
			Category string `json:"category"`
			Output   string `json:"output"`
		}
		if json.Unmarshal(msg.Body, &body) == nil && body.Output != "" && body.Category != "telemetry" {
			c.out.record(body.Category, body.Output)
		}
	}
}

// record keeps the tail of the output. A line may arrive in several events, so
// text goes on with the last line of its category until a newline ends it.
func (o *outputTail) record(category, raw string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for piece := range strings.SplitAfterSeq(raw, "\n") {
		if piece == "" {
			continue
		}
		line, ended := strings.CutSuffix(piece, "\n")
		if o.open && o.category == category {
			last := len(o.lines) - 1
			line = o.lines[last] + line
			o.size -= len(o.lines[last])
			o.lines = o.lines[:last]
		}
		if ended {
			line = strings.TrimSuffix(line, "\r")
		}
		// Room to spare, so takeOutput still sees that a long line was cut.
		line = textutil.TruncateUTF8(line, maxCapturedLineBytes+utf8.UTFMax)
		o.lines = append(o.lines, line)
		o.size += len(line)
		o.open, o.category = !ended, category
		for len(o.lines) > maxCapturedOutputLines || (o.size > maxCapturedOutputBytes && len(o.lines) > 1) {
			o.size -= len(o.lines[0])
			o.lines = o.lines[1:]
			o.dropped++
		}
	}
}

// answerAdapterRequest takes the one child session an adapter with such sessions
// asks for. It fails closed on every other reverse request, such as
// runInTerminal, so a hostile adapter can neither stall nor trigger host commands.
func (c *Client) answerAdapterRequest(msg Message) {
	defer crash.Recover()
	accepted := false
	var child childSession
	if msg.Command == "startDebugging" && json.Unmarshal(msg.Arguments, &child) == nil && (child.Request == "launch" || child.Request == "attach") {
		select {
		case c.children <- child:
			accepted = true
		default: // nil, or full
		}
	}
	resp := outgoingMessage{
		Seq:        c.nextSeq.Add(1),
		Type:       "response",
		Command:    msg.Command,
		RequestSeq: msg.Seq,
		Success:    accepted,
	}
	if !accepted {
		resp.Message = "reverse request not supported by kode client"
	}
	frame, err := encodeDAPFrame(resp)
	if err != nil {
		return
	}
	select {
	case c.writeCh <- frame:
	case <-c.writerDone:
	case <-c.done:
	}
}

func (c *Client) wakeStateWaiters() {
	c.stateMu.Lock()
	oldCh := c.stateNotify
	c.stateNotify = make(chan struct{})
	c.stateMu.Unlock()
	close(oldCh)
}

func (c *Client) failAllPending(err error) {
	c.pendingMu.Lock()
	c.closed = true
	if c.closeErr == nil {
		c.closeErr = err
	}
	pending := c.pending
	c.pending = make(map[int64]chan dapReply)
	c.pendingMu.Unlock()

	for _, ch := range pending {
		ch <- dapReply{err: err}
	}
}

func readOneDAPFrame(r *bufio.Reader) ([]byte, error) {
	contentLen := -1
	terminated := false
	for range maxDAPHeaderLines {
		line, err := r.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				return nil, errors.New("dap header line exceeds buffer limit")
			}
			return nil, err
		}
		if len(line) > maxDAPHeaderLineLen {
			return nil, errors.New("dap header line too long")
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			if contentLen >= 0 {
				terminated = true
				break
			}
			continue
		}
		if after, ok := strings.CutPrefix(strings.ToLower(trimmed), "content-length:"); ok {
			n, convErr := strconv.Atoi(strings.TrimSpace(after))
			if convErr != nil || n < 0 || n > maxDAPFrameBytes {
				return nil, fmt.Errorf("invalid dap Content-Length %q (max %d bytes)", strings.TrimSpace(after), maxDAPFrameBytes)
			}
			contentLen = n
		}
	}
	if contentLen < 0 {
		return nil, errors.New("missing dap Content-Length header")
	}
	if !terminated {
		return nil, errors.New("dap header does not end with a blank line")
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
