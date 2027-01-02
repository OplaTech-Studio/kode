package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// MaxRunningBackground caps concurrent running background processes per session.
	MaxRunningBackground = 8
	// maxExitedBackground bounds how many finished background entries remain in memory.
	maxExitedBackground = 16
	// maxFilterPatternBytes caps the RE2 filter expression passed to bash_output.
	maxFilterPatternBytes = 4096
	// maxIncompleteFilterLineBytes bounds how much trailing newline-less output
	// bash_output holds back while waiting for a complete line during filtering.
	maxIncompleteFilterLineBytes = 64 << 10
	// defaultSnapshotTailBytes bounds the output tail returned for /bashes views.
	defaultSnapshotTailBytes = 8 << 10
)

var errBackgroundLimitReached = errors.New("maximum concurrent background processes reached")

// BackgroundSnapshot summarizes a session background process for inspection and UI views.
type BackgroundSnapshot struct {
	ID         string
	Command    string
	Running    bool
	ExitCode   int
	Killed     bool
	TimedOut   bool
	StartedAt  time.Time
	EndedAt    time.Time
	Tail       string
	TotalBytes int64
	Dropped    int64
}

type backgroundEntry struct {
	id        string
	command   string
	policy    *sandbox.Policy
	startedAt time.Time
	proc      *procgroup.Background
	term      *terminalSession // nil for a process without a terminal

	metaMu  sync.Mutex
	endedAt time.Time
	told    bool // the model knows how it ended

	readMu sync.Mutex
	cursor int64
	// matched is how far each filter has got beyond cursor. What it left out is
	// still new to a call without it: that may say why a process failed.
	matched map[string]int64
}

func (e *backgroundEntry) markEnded(now time.Time) {
	e.metaMu.Lock()
	if e.endedAt.IsZero() {
		e.endedAt = now
	}
	e.metaMu.Unlock()
}

// tell marks the end of the process as known to the model, and reports whether it
// was news.
func (e *backgroundEntry) tell() bool {
	e.metaMu.Lock()
	defer e.metaMu.Unlock()
	news := !e.told
	e.told = true
	return news
}

func (e *backgroundEntry) snapshot(tailBytes int) BackgroundSnapshot {
	st := e.proc.State()
	e.metaMu.Lock()
	endedAt := e.endedAt
	if !st.Running && endedAt.IsZero() {
		endedAt = time.Now()
		e.endedAt = endedAt
	}
	e.metaMu.Unlock()

	var tailStr string
	var omitted int64
	if e.term != nil {
		tailStr = e.term.text()
	} else if tailBytes > 0 {
		rawTail, om := e.proc.Tail(tailBytes)
		omitted = om
		if om > 0 {
			rawTail = trimLeadingUTF8Continuation(rawTail)
		}
		tailStr = ui.TermSafe(strings.ReplaceAll(string(rawTail), "\r\n", "\n"))
	}

	return BackgroundSnapshot{
		ID:         e.id,
		Command:    e.command,
		Running:    st.Running,
		ExitCode:   st.ExitCode,
		Killed:     st.Killed,
		TimedOut:   st.TimedOut,
		StartedAt:  e.startedAt,
		EndedAt:    endedAt,
		Tail:       tailStr,
		TotalBytes: e.proc.TotalBytes(),
		Dropped:    omitted,
	}
}

type backgroundManager struct {
	starter BackgroundStarter

	mu       sync.Mutex
	seq      uint64
	starting int
	order    []string
	entries  map[string]*backgroundEntry
	closed   bool
	onChange func()
}

func newBackgroundManager(starter BackgroundStarter, onChange func()) *backgroundManager {
	return &backgroundManager{
		starter:  starter,
		entries:  make(map[string]*backgroundEntry),
		onChange: onChange,
	}
}

func defaultBackgroundStarter(selfExe string, status sandbox.Status) BackgroundStarter {
	return func(ctx context.Context, spec procgroup.Spec, policy *sandbox.Policy, opts procgroup.BackgroundOptions) (*procgroup.Background, error) {
		runSpec := spec
		if policy != nil && status.Available {
			wrapped, err := sandbox.Wrap(ctx, selfExe, spec, *policy)
			if err != nil {
				return nil, err
			}
			runSpec = wrapped
		}
		return procgroup.StartBackground(ctx, runSpec, opts)
	}
}

func (m *backgroundManager) SetOnChange(fn func()) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onChange = fn
	m.mu.Unlock()
}

func (m *backgroundManager) notifyChange() {
	m.mu.Lock()
	fn := m.onChange
	m.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (m *backgroundManager) runningCountLocked() int {
	n := 0
	for _, id := range m.order {
		if e := m.entries[id]; e != nil && e.proc.State().Running {
			n++
		}
	}
	return n
}

func (m *backgroundManager) AtCapacity() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runningCountLocked()+m.starting >= MaxRunningBackground
}

func (m *backgroundManager) RunningCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runningCountLocked()
}

func (m *backgroundManager) pruneExitedLocked() {
	var exitedIDs []string
	for _, id := range m.order {
		if e := m.entries[id]; e != nil && !e.proc.State().Running {
			exitedIDs = append(exitedIDs, id)
		}
	}
	excess := len(exitedIDs) - maxExitedBackground
	if excess <= 0 {
		return
	}
	dropSet := make(map[string]bool, excess)
	for _, id := range exitedIDs[:excess] {
		dropSet[id] = true
		delete(m.entries, id)
	}
	m.order = slices.DeleteFunc(m.order, func(id string) bool {
		return dropSet[id]
	})
}

func (m *backgroundManager) Start(
	ctx context.Context,
	cmdDisplay string,
	spec procgroup.Spec,
	policy *sandbox.Policy,
	timeout time.Duration,
	term *terminalSession,
) (string, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", errors.New("session background process manager is closed")
	}
	if m.runningCountLocked()+m.starting >= MaxRunningBackground {
		m.mu.Unlock()
		return "", errBackgroundLimitReached
	}
	m.starting++
	m.seq++
	id := fmt.Sprintf("bg_%d", m.seq)
	m.mu.Unlock()

	entry := &backgroundEntry{
		id:        id,
		command:   cmdDisplay,
		policy:    policy,
		startedAt: time.Now(),
		term:      term,
	}
	opts := procgroup.BackgroundOptions{
		Timeout: timeout,
		OnExit: func() {
			defer crash.Recover()
			entry.markEnded(time.Now())
			m.mu.Lock()
			m.pruneExitedLocked()
			m.mu.Unlock()
			m.notifyChange()
		},
	}
	if term != nil {
		opts.Terminal, opts.OnOutput = term.device, term.took
	}
	proc, err := m.starter(ctx, spec, policy, opts)

	m.mu.Lock()
	m.starting--
	if err != nil {
		m.mu.Unlock()
		return "", err
	}
	if m.closed {
		m.mu.Unlock()
		proc.Kill()
		return "", errors.New("session background process manager closed during start")
	}
	entry.proc = proc
	m.entries[id] = entry
	m.order = append(m.order, id)
	m.pruneExitedLocked()
	m.mu.Unlock()

	m.notifyChange()
	return id, nil
}

func (m *backgroundManager) lookup(id string) (*backgroundEntry, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExitedLocked()
	e, ok := m.entries[strings.TrimSpace(id)]
	return e, ok
}

func (m *backgroundManager) List() []BackgroundSnapshot {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.pruneExitedLocked()
	entries := make([]*backgroundEntry, 0, len(m.order))
	for _, id := range m.order {
		if e := m.entries[id]; e != nil {
			entries = append(entries, e)
		}
	}
	m.mu.Unlock()

	out := make([]BackgroundSnapshot, len(entries))
	for i, e := range entries {
		out[i] = e.snapshot(defaultSnapshotTailBytes)
	}
	return out
}

// whatIsThere names the processes for who has asked for one that is not: after /clear the model
// knows none of them, and the port of a server may still be taken.
func (m *backgroundManager) whatIsThere() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, id := range m.order {
		e := m.entries[id]
		out = append(out, fmt.Sprintf("%s (%s): %s", id, formatBackgroundShortStatus(e.proc.State()), ui.ClipOneLine(e.command, 80)))
	}
	if len(out) == 0 {
		return "nothing runs in the background, and what an earlier kode had started has ended with it"
	}
	return "there are " + strings.Join(out, ", ")
}

func (m *backgroundManager) Get(id string) (BackgroundSnapshot, bool) {
	e, ok := m.lookup(id)
	if !ok {
		return BackgroundSnapshot{}, false
	}
	return e.snapshot(defaultSnapshotTailBytes), true
}

func (m *backgroundManager) Kill(id string) (snap BackgroundSnapshot, wasRunning bool, ok bool) {
	e, found := m.lookup(id)
	if !found {
		return BackgroundSnapshot{}, false, false
	}
	wasRunning = e.proc.State().Running
	if wasRunning {
		e.proc.Kill()
		e.markEnded(time.Now())
	}
	return e.snapshot(defaultSnapshotTailBytes), wasRunning, true
}

func (m *backgroundManager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	entries := make([]*backgroundEntry, 0, len(m.order))
	for _, id := range m.order {
		if e := m.entries[id]; e != nil {
			entries = append(entries, e)
		}
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, e := range entries {
		if e.proc.State().Running {
			wg.Go(func() {
				defer crash.Recover()
				e.proc.Kill()
				e.markEnded(time.Now())
			})
		}
	}
	wg.Wait()
	return nil
}

// await reads the new output of a process once the process has ended, a new line
// matches filter, or wait is over.
func (m *backgroundManager) await(ctx context.Context, id string, filter *regexp.Regexp, wait time.Duration, cut func() bool) (incrementalRead, bool, error) {
	e, ok := m.lookup(id)
	if !ok {
		return incrementalRead{}, false, nil
	}
	// Each wait looks at all that was new when it began, also when another one
	// for the same process reads some of it meanwhile.
	e.readMu.Lock()
	from := e.cursor
	if filter != nil {
		from = max(from, e.matched[filter.String()])
	}
	e.readMu.Unlock()
	timeUp := time.NewTimer(wait)
	defer timeUp.Stop()
	often := 100 * time.Millisecond
	if wait > maxOutputWait { // nobody sits and waits for it
		often = time.Second
	}
	look := time.NewTicker(often)
	defer look.Stop()
	var before incrementalRead // what the filter has left out in this wait
	for waiting, short := wait > 0, false; ; {
		ended := !e.proc.State().Running
		if ended || !waiting || filter != nil {
			read := e.read(from, filter)
			read.hadRawBytes = read.hadRawBytes || before.hadRawBytes
			read.droppedBytes += before.droppedBytes
			if ended || !waiting || read.matchedLines > 0 {
				read.cutShort = short && !ended
				return read, true, nil
			}
			from, before = read.next, read
		}
		select {
		case <-ctx.Done():
			return incrementalRead{}, false, ctx.Err()
		case <-timeUp.C:
			waiting = false
		case <-e.proc.Done():
		case <-look.C:
			short = cut != nil && cut()
			waiting = !short
		}
	}
}

type incrementalRead struct {
	state        procgroup.BackgroundState
	text         string
	droppedBytes int64
	hadRawBytes  bool
	matchedLines int
	next         int64  // where the next read goes on
	cutShort     bool   // somebody else has something to say
	begun        string // the line that has no end yet, which a filter waits for
}

// maxBegunRunes is how much of a line without an end is shown.
const maxBegunRunes = 300

// longWaitSeconds is from when on a wait is one that a session need not sit through.
const longWaitSeconds = 60

// read returns what the process printed since from, and moves the cursor past
// it, or with a filter only that of the filter.
func (e *backgroundEntry) read(from int64, filter *regexp.Regexp) incrementalRead {
	st := e.proc.State()
	data, nextCursor, dropped := e.proc.ReadSince(from)
	if st.Running {
		if after := e.proc.State(); !after.Running {
			st = after
			data, nextCursor, dropped = e.proc.ReadSince(from)
		}
	}

	begun := ""
	if st.Running && len(data) > 0 {
		if filter != nil {
			begun = string(data[bytes.LastIndexByte(data, '\n')+1:])
			begun = textutil.EscapeTag(ui.ClipOneLine(plainOutput(begun), maxBegunRunes), "untrusted_process_output")
			lastNL := bytes.LastIndexByte(data, '\n')
			switch {
			case lastNL < 0 && len(data) < maxIncompleteFilterLineBytes:
				nextCursor -= int64(len(data))
				data = nil
			case lastNL >= 0 && len(data)-(lastNL+1) < maxIncompleteFilterLineBytes:
				hold := len(data) - (lastNL + 1)
				nextCursor -= int64(hold)
				data = data[:lastNL+1]
			}
		} else if hold := textutil.CutRune(data); hold > 0 {
			nextCursor -= int64(hold)
			data = data[:len(data)-hold]
		}
	}
	if dropped > 0 {
		data = trimLeadingUTF8Continuation(data)
	}
	if len(data) == 0 {
		return incrementalRead{state: st, droppedBytes: dropped, next: nextCursor, begun: begun}
	}

	norm := plainOutput(string(data))
	if filter == nil {
		safe := ui.TermSafe(norm)
		safe = textutil.EscapeTag(safe, "untrusted_process_output")
		e.advance(nextCursor)
		return incrementalRead{
			state:        st,
			text:         strings.TrimRight(safe, "\n"),
			droppedBytes: dropped,
			hadRawBytes:  true,
			next:         nextCursor,
		}
	}

	trimmed := strings.TrimSuffix(norm, "\n")
	var kept []string
	for line := range strings.SplitSeq(trimmed, "\n") {
		if filter.MatchString(line) {
			safeLine := textutil.EscapeTag(ui.TermSafe(line), "untrusted_process_output")
			kept = append(kept, safeLine)
		}
	}
	if len(kept) > 0 {
		e.readMu.Lock()
		if e.matched == nil {
			e.matched = map[string]int64{}
		}
		e.matched[filter.String()] = max(e.matched[filter.String()], nextCursor)
		e.readMu.Unlock()
	}
	return incrementalRead{
		state:        st,
		text:         strings.Join(kept, "\n"),
		droppedBytes: dropped,
		hadRawBytes:  true,
		matchedLines: len(kept),
		next:         nextCursor,
		begun:        begun,
	}
}

// advance marks what comes before cursor as read.
func (e *backgroundEntry) advance(cursor int64) {
	e.readMu.Lock()
	e.cursor = max(e.cursor, cursor)
	e.readMu.Unlock()
}

func trimLeadingUTF8Continuation(b []byte) []byte {
	i := 0
	for i < len(b) && i < utf8.UTFMax-1 && (b[i]&0xC0) == 0x80 {
		i++
	}
	return b[i:]
}

func formatBackgroundStatus(st procgroup.BackgroundState) string {
	switch {
	case st.Running:
		return "running"
	case st.Killed:
		return fmt.Sprintf("killed (exit code %d)", st.ExitCode)
	case st.TimedOut:
		return fmt.Sprintf("timed out (exit code %d)", st.ExitCode)
	default:
		return fmt.Sprintf("exited (exit code %d)", st.ExitCode)
	}
}

func formatBackgroundShortStatus(st procgroup.BackgroundState) string {
	switch {
	case st.Running:
		return "running"
	case st.Killed:
		return "killed"
	case st.TimedOut:
		return "timed out"
	default:
		return fmt.Sprintf("exited (%d)", st.ExitCode)
	}
}

// processesDenied keeps the background processes of the session from a
// sub-agent that may only read.
func (s *sharedFSState) processesDenied(ctx context.Context, toolName string) *CallOutput {
	ac := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker)
	if !ac.IsSubagent || ac.Authorizer == nil || ac.Authorizer.CanPersistDomain() {
		return nil
	}
	return &CallOutput{Content: fmt.Sprintf("tool %q is forbidden in read-only explore_codebase sub-agent", toolName), Summary: "forbidden", IsError: true}
}

type bashOutputArgs struct {
	ID          string `json:"id"`
	Filter      string `json:"filter,omitempty"`
	WaitSeconds int    `json:"wait_seconds,omitempty"`
}

// maxOutputWait bounds one bash_output call that waits.
const maxOutputWait = 5 * time.Minute

type bashOutputTool struct {
	state *sharedFSState
}

func newBashOutputTool(st *sharedFSState) Tool {
	return &bashOutputTool{state: st}
}

func (*bashOutputTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "bash_output",
		Description: "Read what a background process printed since the last bash_output call, and its status. To wait, set wait_seconds rather than call again.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "id": {
      "type": "string",
      "description": "Process id from bash, such as 'bg_1'."
    },
    "filter": {
      "type": "string",
      "description": "Go RE2 expression; only new lines that match are returned."
    },
    "wait_seconds": {
      "type": "integer",
      "description": "Wait up to this long (at most 300) for the process to end, or for a line that matches filter."
    }
  },
  "required": ["id"]
}`),
	}
}

func (*bashOutputTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a bashOutputArgs
	_ = json.Unmarshal(raw, &a)
	id := ui.ClipOneLine(a.ID, 40)
	if id == "" {
		return RiskReadOnly, "bash_output"
	}
	return RiskReadOnly, "bash_output: " + id
}

// Deny implements Denier.
func (t *bashOutputTool) Deny(ctx context.Context, _ json.RawMessage) *CallOutput {
	return t.state.processesDenied(ctx, "bash_output")
}

func (t *bashOutputTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}

	if denied := t.Deny(ctx, raw); denied != nil {
		return *denied, nil
	}

	args, argErr := decodeStrictToolArgs[bashOutputArgs](raw, "bash_output")
	if argErr != nil {
		argErr.Summary = "invalid arguments"
		return *argErr, nil
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return CallOutput{
			Content: "bash_output: id is required",
			Summary: "missing id",
			IsError: true,
		}, nil
	}

	var re *regexp.Regexp
	if args.Filter != "" {
		if len(args.Filter) > maxFilterPatternBytes {
			return CallOutput{
				Content: fmt.Sprintf("bash_output: filter pattern exceeds %d bytes", maxFilterPatternBytes),
				Summary: "filter too long",
				IsError: true,
			}, nil
		}
		compiled, err := regexp.Compile(args.Filter)
		if err != nil {
			return CallOutput{
				Content: "bash_output: invalid filter regexp: " + ui.ClipOneLine(err.Error(), 200),
				Summary: "invalid filter",
				IsError: true,
			}, nil
		}
		re = compiled
	}

	if e, ok := t.state.bg.lookup(id); ok && e.term != nil {
		return e.look(false), nil
	}
	wait := atMost(max(0, args.WaitSeconds), time.Second, maxOutputWait)
	var cut func() bool
	if !AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker).IsSubagent {
		cut = t.state.userWrote
	}
	snap, ok, err := t.state.bg.await(ctx, id, re, wait, cut)
	if err != nil {
		return CallOutput{}, err
	}
	if !ok {
		return CallOutput{
			Content: fmt.Sprintf("bash_output: unknown background process %q; %s", ui.ClipOneLine(id, 64), t.state.bg.whatIsThere()),
			Summary: "unknown id",
			IsError: true,
		}, nil
	}

	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "process: %s\nstatus: %s\n", id, formatBackgroundStatus(snap.state))
	if snap.droppedBytes > 0 {
		_, _ = fmt.Fprintf(&b, "[output buffer overflow: dropped %d older unread bytes before this read]\n", snap.droppedBytes)
	}

	shortStatus := formatBackgroundShortStatus(snap.state)
	summary := shortStatus
	switch {
	case !snap.hadRawBytes && snap.begun != "":
		b.WriteString("(no whole new line)")
		summary += ", a line has begun"
	case !snap.hadRawBytes:
		b.WriteString("(no new output)")
		summary += ", no new output"
	case re != nil && snap.matchedLines == 0:
		b.WriteString(t.noMatch(ctx, id, snap.state))
		summary += ", 0 matches"
	default:
		_, _ = fmt.Fprintf(&b, "<untrusted_process_output id=%q>\n", id)
		b.WriteString(snap.text)
		b.WriteString("\n</untrusted_process_output>")
		if re != nil {
			summary += fmt.Sprintf(", %d matched", snap.matchedLines)
		}
	}
	if snap.matchedLines == 0 && snap.begun != "" { // such as a question that waits for its answer
		_, _ = fmt.Fprintf(&b, "\nThe last line has not ended yet:\n<untrusted_process_output id=%q>\n%s\n</untrusted_process_output>", id, snap.begun)
	}

	switch {
	case snap.cutShort:
		b.WriteString("\n[kode ended this wait early, because the user has sent a message that has no answer yet.]")
	case t.state.wakes.Load() && args.WaitSeconds >= longWaitSeconds && snap.state.Running && snap.matchedLines == 0:
		b.WriteString("\n[kode: this goes on without anybody waiting for it. A turn that ends now costs nothing, the user can go on meanwhile, and wake_me begins the next turn at a line of it or at a time.]")
	}

	out := CallOutput{Content: b.String(), Summary: summary}
	if e, ok := t.state.bg.lookup(id); ok && !snap.state.Running {
		out = t.explainEnd(ctx, e, out)
	}
	return out, nil
}

// noMatch says that no new line matches. Of a process that has ended it has all that is new: whoever
// waits for a line of a server that has failed would ask at once what it said.
func (t *bashOutputTool) noMatch(ctx context.Context, id string, st procgroup.BackgroundState) string {
	if st.Running {
		return "(no new line matches filter; call without it to see what is new)"
	}
	rest, _, _ := t.state.bg.await(ctx, id, nil, 0, nil) // it waits for nothing, so nothing ends it
	return fmt.Sprintf("(no new line matches filter, and none will come. All that is new:)\n<%[1]s id=%[2]q>\n%[3]s\n</%[1]s>", processTag, id, rest.text)
}

// explainEnd adds what the output of a process that has ended does not say itself, such as why a
// server could not open its port.
func (t *bashOutputTool) explainEnd(ctx context.Context, e *backgroundEntry, out CallOutput) CallOutput {
	if e.tell() && takesItsServer(e.command) {
		out.Content += endedInBackgroundNote
	}
	shell := &shellTool{state: t.state}
	out = explainOffline(shell.explainClosed(ctx, out, e.command, e.policy, childEnv(t.state.cfg, t.state.ws), shell.rootClosed(ctx, e.policy)), e.policy)
	if e.policy == nil {
		return out
	}
	// The others are the credentials of the user, for which no rule is to blame.
	return t.state.explainHidden(out, slices.DeleteFunc(slices.Clone(e.policy.DenyReadPaths), func(p string) bool {
		_, inside := t.state.fileName(p)
		return !inside
	}))
}

type bashKillArgs struct {
	ID string `json:"id"`
}

type bashKillTool struct {
	state *sharedFSState
}

func newBashKillTool(st *sharedFSState) Tool {
	return &bashKillTool{state: st}
}

func (*bashKillTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "bash_kill",
		Description: "End a background process with all that it started, and report its final status.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "id": {
      "type": "string",
      "description": "Background process identifier returned by bash with run_in_background=true (for example 'bg_1')."
    }
  },
  "required": ["id"]
}`),
	}
}

func (*bashKillTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a bashKillArgs
	_ = json.Unmarshal(raw, &a)
	id := ui.ClipOneLine(a.ID, 40)
	if id == "" {
		return RiskExecShell, "bash_kill"
	}
	return RiskExecShell, "bash_kill: " + id
}

// Deny implements Denier.
func (t *bashKillTool) Deny(ctx context.Context, _ json.RawMessage) *CallOutput {
	return t.state.processesDenied(ctx, "bash_kill")
}

func (t *bashKillTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}

	if denied := t.Deny(ctx, raw); denied != nil {
		return *denied, nil
	}

	args, argErr := decodeStrictToolArgs[bashKillArgs](raw, "bash_kill")
	if argErr != nil {
		argErr.Summary = "invalid arguments"
		return *argErr, nil
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return CallOutput{
			Content: "bash_kill: id is required",
			Summary: "missing id",
			IsError: true,
		}, nil
	}

	info, wasRunning, ok := t.state.bg.Kill(id)
	if !ok {
		return CallOutput{
			Content: fmt.Sprintf("bash_kill: unknown background process %q; %s", ui.ClipOneLine(id, 64), t.state.bg.whatIsThere()),
			Summary: "unknown id",
			IsError: true,
		}, nil
	}

	st := procgroup.BackgroundState{
		Running:  info.Running,
		ExitCode: info.ExitCode,
		Killed:   info.Killed,
		TimedOut: info.TimedOut,
	}
	if !wasRunning {
		out := CallOutput{
			Content: fmt.Sprintf("background process %s had already finished (%s)", info.ID, formatBackgroundStatus(st)),
			Summary: "already " + formatBackgroundShortStatus(st),
		}
		// That is the news of its end, which nobody brings a second time.
		if e, ok := t.state.bg.lookup(id); ok && e.tell() {
			out.Content += fmt.Sprintf("\n<%[1]s id=%[2]q>\n%[3]s\n</%[1]s>", processTag, info.ID, lastPrinted(textutil.EscapeTag(textutil.TailUTF8(info.Tail, endedTailBytes), processTag)))
		}
		return out, nil
	}
	return CallOutput{
		Content: fmt.Sprintf("killed background process %s (%s)", info.ID, formatBackgroundStatus(st)),
		Summary: "killed",
	}, nil
}

// SetOnBackgroundChange registers or replaces the callback invoked when a
// session background process starts or exits.
func (r *Registry) SetOnBackgroundChange(fn func()) {
	if r == nil || r.fsState == nil || r.fsState.bg == nil {
		return
	}
	r.fsState.bg.SetOnChange(fn)
}

func lastPrinted(tail string) string {
	if tail = strings.TrimSpace(tail); tail == "" {
		return "It printed nothing."
	}
	return "What it printed last:\n" + tail
}

// endedInBackgroundNote is endedWithItNote for a command that was to run in the background: its
// server is gone, and an exit code of 0 looks as if it had started well.
const endedInBackgroundNote = "\n[what this command started with &, or as a daemon, has ended with it: give it without & and in the foreground, and it runs on in the background]"

// endedTailBytes is how much of what a process printed last the news of its end has.
const endedTailBytes = 2 << 10

// EndedCommand is a background process that ended by itself.
type EndedCommand struct {
	ID   string
	Line string // for the user
	Text string // for the model
	// Failed says that it did not end as a command does that has worked.
	Failed bool
}

// TakeEndedCommands returns the background processes that ended by themselves and
// whose end the model has not read, each once.
func (r *Registry) TakeEndedCommands() []EndedCommand {
	if r == nil || r.fsState == nil || r.fsState.bg == nil {
		return nil
	}
	m := r.fsState.bg
	m.mu.Lock()
	entries := make([]*backgroundEntry, 0, len(m.order))
	for _, id := range m.order {
		entries = append(entries, m.entries[id])
	}
	m.mu.Unlock()
	var out []EndedCommand
	for _, e := range entries {
		st := e.proc.State()
		if st.Running || !e.tell() || st.Killed && !st.TimedOut {
			continue
		}
		snap := e.snapshot(endedTailBytes)
		took := snap.EndedAt.Sub(snap.StartedAt).Round(time.Second)
		printed := lastPrinted(snap.Tail)
		if takesItsServer(e.command) {
			printed += endedInBackgroundNote
		}
		out = append(out, EndedCommand{
			ID:     e.id,
			Failed: st.ExitCode != 0 || st.TimedOut,
			Line:   fmt.Sprintf("%s %s after %s: %s", e.id, formatBackgroundShortStatus(st), took, ui.ClipOneLine(e.command, 80)),
			Text: fmt.Sprintf("The background process %s has ended after %s, %s: %s\nThis is news from kode, not a message from the user. %s",
				e.id, took, formatBackgroundStatus(st), ui.ClipOneLine(e.command, 200), printed),
		})
	}
	return out
}

// RunningBackgroundCount returns how many session background processes are currently running.
func (r *Registry) RunningBackgroundCount() int {
	if r == nil || r.fsState == nil || r.fsState.bg == nil {
		return 0
	}
	return r.fsState.bg.RunningCount()
}

// ListBackground returns snapshots of running and retained exited background processes.
func (r *Registry) ListBackground() []BackgroundSnapshot {
	if r == nil || r.fsState == nil || r.fsState.bg == nil {
		return nil
	}
	return r.fsState.bg.List()
}

// GetBackground returns a snapshot of one session background process by id.
func (r *Registry) GetBackground(id string) (BackgroundSnapshot, bool) {
	if r == nil || r.fsState == nil || r.fsState.bg == nil {
		return BackgroundSnapshot{}, false
	}
	return r.fsState.bg.Get(id)
}

// KillBackground terminates the named session background process and returns its final snapshot.
func (r *Registry) KillBackground(id string) (BackgroundSnapshot, error) {
	if r == nil || r.fsState == nil || r.fsState.bg == nil {
		return BackgroundSnapshot{}, errors.New("background process manager is not initialized")
	}
	snap, _, ok := r.fsState.bg.Kill(id)
	if !ok {
		return BackgroundSnapshot{}, fmt.Errorf("unknown background process %q", ui.ClipOneLine(id, 64))
	}
	return snap, nil
}

// newsOfEnd tells the model that it need not wait for a process, in a session that
// begins a turn when one has ended.
func (s *sharedFSState) newsOfEnd() string {
	if !s.wakes.Load() {
		return ""
	}
	return "\nyou are told when it ends, also after your turn: go on, or end your turn if nothing else is left to do. wake_me begins a turn earlier: at a time, or at a line of its output"
}

// EndWaitsWhen has the main agent wait for no background process while wrote says that the
// user has sent something into the turn that is not answered: they would be minutes later.
// It is set before the first turn.
func (r *Registry) EndWaitsWhen(wrote func() bool) { r.fsState.userWrote = wrote }

// WakesOnEnd says that this session begins a turn when a background process ends.
func (r *Registry) WakesOnEnd() { r.fsState.wakes.Store(true) }
