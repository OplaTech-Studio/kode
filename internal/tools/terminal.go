package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/terminal"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultTerminalCols, defaultTerminalRows = 100, 30
	minTerminalCols, maxTerminalCols         = 20, 200
	minTerminalRows, maxTerminalRows         = 5, 60

	// A screen is looked at once the program has drawn nothing for terminalStill, or when it
	// has not begun to after terminalSilent, or terminalSlow for one that has just started.
	terminalStill  = 150 * time.Millisecond
	terminalEsc    = 1100 * time.Millisecond // an editor waits a second for what may follow Esc
	terminalSilent = 400 * time.Millisecond
	terminalSlow   = 2 * time.Second
	// How long that takes at most, without and with a text to wait for.
	terminalWait     = 3 * time.Second
	terminalWaitText = 30 * time.Second
	terminalWaitMost = 5 * time.Minute

	maxTyped = 8 << 10
	maxKeys  = 50
	// afterEsc keeps a program from taking Esc and the next key for one with Alt.
	afterEsc = 60 * time.Millisecond
	// typingTime is how long a program may take to read what is typed.
	typingTime = 5 * time.Second
	// maxScrolledShown is how many lines that left the screen are shown with it.
	maxScrolledShown = 60
	maxMarkedShown   = 4
)

const terminalStartName = "terminal_start"

// processTag surrounds what a program has written.
const processTag = "untrusted_process_output"

type terminalSize struct{ cols, rows int }

// terminalSession is a terminal with a program in it, and what the agent knows of both.
type terminalSession struct {
	device  *procgroup.Terminal
	screen  *terminal.Screen
	answers chan []byte   // what the program asked its terminal
	drew    chan struct{} // it has written something
	outside bool          // a person let the program out of the sandbox
	owner   *ReadTracker  // of the agent that started it; each has one of its own, and no other types into it

	mu       sync.Mutex
	cols     int
	seen     []string // the rows as the agent saw them last
	scrolled int      // the lines that it saw leave the screen
	typed    typedText
	trusted  trust
}

func newTerminalSession(size terminalSize, owner *ReadTracker, outside bool) (*terminalSession, error) {
	device, err := procgroup.OpenTerminal(size.cols, size.rows)
	if err != nil {
		return nil, err
	}
	s := &terminalSession{device: device, outside: outside, owner: owner, answers: make(chan []byte, 64), drew: make(chan struct{}, 1), cols: size.cols}
	s.screen = terminal.New(size.cols, size.rows, func(p []byte) {
		select {
		case s.answers <- p:
		default: // it asks and does not read
		}
	})
	return s, nil
}

// took gets what the program writes.
func (s *terminalSession) took(p []byte) {
	s.screen.Draw(p)
	select {
	case s.drew <- struct{}{}:
	default:
	}
}

// answer types the answers of the terminal until the program has ended.
func (s *terminalSession) answer(ended <-chan struct{}) {
	for {
		select {
		case p := <-s.answers:
			s.mixed() // a program that ends meanwhile leaves it to the shell that started it
			_, _ = s.device.Write(p)
		case <-ended:
			return
		}
	}
}

// settle waits until the program has drawn what it draws now, or until text stands on the
// screen, and reports whether that came.
func (s *terminalSession) settle(ctx context.Context, ended <-chan struct{}, text string, silent, most time.Duration) bool {
	// Who is silent for longer than usual before the first sign is so before the next, too.
	pause := terminalStill
	if silent == terminalEsc {
		pause = silent
	}
	timeUp, still := time.NewTimer(most), time.NewTimer(silent)
	defer timeUp.Stop()
	defer still.Stop()
	for {
		if text != "" && strings.Contains(s.text(), text) {
			return true
		}
		select {
		case <-s.drew:
			still.Reset(pause)
		case <-still.C:
			if text == "" {
				return true
			}
		case <-ended:
			return text == "" || strings.Contains(s.text(), text)
		case <-timeUp.C:
			return text == ""
		case <-ctx.Done():
			return false
		}
	}
}

// text is the screen without its empty rows, and without what could drive another terminal.
func (s *terminalSession) text() string {
	var rows []string
	for _, row := range s.screen.View(0).Lines {
		if row != "" {
			rows = append(rows, ui.TermSafe(row))
		}
	}
	return strings.Join(rows, "\n")
}

// send types text and then keys.
func (s *terminalSession) send(ctx context.Context, text string, keys []string) error {
	s.remember(text, keys) // before it: a write that takes too long may still come
	if text != "" {
		if err := s.write(ctx, s.asTyped(text)); err != nil {
			return err
		}
	}
	for i, name := range keys {
		sent, err := s.screen.Key(name)
		if err != nil {
			return err
		}
		if i > 0 && sent != "\x1b" && isEsc(keys[i-1]) {
			time.Sleep(afterEsc)
		}
		if err := s.write(ctx, sent); err != nil {
			return err
		}
	}
	return nil
}

// asTyped is text as a terminal sends it: several lines as pasted ones where the program
// tells those from typed ones, or an editor would indent each of them again.
func (s *terminalSession) asTyped(text string) string {
	body, enter := strings.CutSuffix(text, "\n")
	if !strings.Contains(body, "\n") || !s.screen.Pastes() {
		return strings.ReplaceAll(text, "\n", "\r")
	}
	if enter {
		return "\x1b[200~" + body + "\x1b[201~\r"
	}
	return "\x1b[200~" + body + "\x1b[201~"
}

// write does not wait for ever for a program that does not read.
func (s *terminalSession) write(ctx context.Context, text string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, typingTime, errProgramBusy)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		defer crash.Recover()
		_, err := s.device.Write([]byte(text))
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// startInTerminal runs an approved command in a terminal and shows its first screen.
func (t *shellTool) startInTerminal(ctx context.Context, call *shellCall, spec procgroup.Spec, policy *sandbox.Policy, outside bool) (CallOutput, error) {
	failed := func(err error) CallOutput {
		return CallOutput{Content: "terminal_start failed: " + ui.ClipOneLine(err.Error(), 240), Summary: "exec error", IsError: true}
	}
	session, err := newTerminalSession(*call.size, call.ac.ReadTracker, outside)
	if err != nil {
		return failed(err), nil
	}
	if policy != nil {
		policy.Terminal = session.device.Name()
		policy.PrivateLoopback = false
	}
	spec.Env = append(slices.DeleteFunc(slices.Clone(spec.Env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"TERM", "COLORTERM", "NO_COLOR", "COLUMNS", "LINES", "TERM_PROGRAM", "TMUX", "CI"}, name)
	}), "TERM=xterm-256color")
	id, err := t.state.bg.Start(ctx, call.args.Command, spec, policy, 0, session)
	if err != nil {
		session.device.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CallOutput{}, ctxErr
		}
		return failed(err), nil
	}
	e, ok := t.state.bg.lookup(id)
	if !ok {
		return failed(fmt.Errorf("%s ended at once", id)), nil
	}
	go func() {
		defer crash.Recover()
		session.answer(e.proc.Done())
	}()
	session.settle(ctx, e.proc.Done(), "", terminalSlow, terminalWait)
	out := e.look(true)
	out.Content = fmt.Sprintf("started %s in a terminal of %d columns and %d rows; terminal_type types into it and shows the screen, bash_kill ends it\n", id, call.size.cols, call.size.rows) + out.Content
	if !e.proc.State().Running {
		e.tell()
		out = explainOffline(out, policy)
	}
	out.Summary = strings.TrimSuffix("started "+id+", "+out.Summary, ", ")
	return out, nil
}

// look is what a tool shows of the terminal: all of its screen, or what is new on it when
// that is little.
func (e *backgroundEntry) look(whole bool) CallOutput {
	st := e.proc.State()
	if !st.Running {
		e.tell()
	}
	s := e.term
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.screen.View(s.scrolled)
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s", e.id, formatBackgroundStatus(st))
	if v.Row > 0 && st.Running {
		fmt.Fprintf(&b, "; the cursor is in row %d, column %d", v.Row, v.Col)
	}
	b.WriteString("\n")
	var shown strings.Builder
	if n := len(v.Scrolled); n > 0 {
		last := v.Scrolled[max(0, n-maxScrolledShown):]
		fmt.Fprintf(&shown, "[lines that left the screen at its top: %d, here the last %d]\n", n, len(last))
		for _, line := range last {
			shown.WriteString(ui.TermSafe(line) + "\n")
		}
	}
	rows, changed := s.rows(v, whole || !st.Running)
	switch {
	case changed && len(rows) == 0:
		shown.WriteString("[nothing has changed on the screen]\n")
	case changed:
		shown.WriteString("[the rows that have changed; the others are as before]\n")
	case len(rows) == 0:
		shown.WriteString("[the screen is empty]\n")
	default:
		shown.WriteString("[the screen, without its empty rows]\n")
	}
	for _, row := range rows {
		shown.WriteString(row + "\n")
	}
	shown.WriteString(markedRows(v))
	fmt.Fprintf(&b, "<%[1]s id=%[2]q>\n%[3]s</%[1]s>", processTag, e.id, textutil.EscapeTag(shown.String(), processTag))
	s.seen, s.scrolled = v.Lines, v.From+len(v.Scrolled)
	return CallOutput{Content: b.String(), Summary: formatBackgroundShortStatus(st), Printed: shownScreen(rows), Screen: true, Text: true}
}

// shownScreen is rows for the user: without their numbers, and without those that an editor
// fills a short file with.
func shownScreen(rows []string) string {
	var out []string
	for _, row := range rows {
		if _, text, _ := strings.Cut(row, "| "); strings.TrimSpace(text) != "~" {
			out = append(out, text)
		}
	}
	return strings.Join(out, "\n")
}

// rows are the rows of the screen with their numbers. changed says that they are only those
// that differ from what the agent saw last, which it gets when they are fewer than the rest.
func (s *terminalSession) rows(v terminal.View, whole bool) (rows []string, changed bool) {
	var all, news []string
	for i, line := range v.Lines {
		row := fmt.Sprintf("%2d| %s", i+1, ui.TermSafe(line))
		if line != "" {
			all = append(all, row)
		}
		if i < len(s.seen) && s.seen[i] != line {
			news = append(news, cmp.Or(strings.TrimRight(row, " "), row))
		}
	}
	if whole || len(s.seen) != len(v.Lines) || 2*len(news) > len(all) {
		return all, false
	}
	return news, true
}

// markedRows says what is drawn in reverse, which is how programs show what is chosen.
func markedRows(v terminal.View) string {
	if len(v.Marked) == 0 || len(v.Marked) > maxMarkedShown {
		return ""
	}
	var out []string
	for i := range v.Lines {
		if text := v.Marked[i+1]; text != "" {
			out = append(out, fmt.Sprintf("row %d %q", i+1, ui.ClipOneLine(text, 60)))
		}
	}
	return "[drawn in reverse, as what is chosen is: " + strings.Join(out, ", ") + "]\n"
}

type terminalStartTool struct{ shell *shellTool }

func newTerminalStartTool(st *sharedFSState) Tool {
	return &terminalStartTool{shell: &shellTool{state: st, inTerminal: true}}
}

type terminalStartArgs struct {
	Command string `json:"command"`
	Cols    int    `json:"cols,omitempty"`
	Rows    int    `json:"rows,omitempty"`
	Network bool   `json:"network,omitempty"`
	Outside bool   `json:"outside,omitempty"`
}

func (*terminalStartTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: terminalStartName,
		Description: "Run a program that needs a terminal, such as an editor, a notebook, a REPL, a debugger or an installer that asks questions, and see its screen. " +
			"For a command that only prints, use bash.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "command": {"type": "string", "description": "Shell command that starts the program, in the workspace root."},
    "cols": {"type": "integer", "description": "Width of the terminal (default 100)."},
    "rows": {"type": "integer", "description": "Height of the terminal (default 30)."},
    "network": {"type": "boolean", "description": "Ask for network access."},
    "outside": {"type": "boolean", "description": "Ask the user to run it outside the sandbox, with their keys and rights, such as for ssh."}
  },
  "required": ["command"]
}`),
	}
}

func (*terminalStartTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a terminalStartArgs
	_ = json.Unmarshal(raw, &a)
	return RiskExecShell, "terminal_start: " + commandLabel(a.Command)
}

func (t *terminalStartTool) check(ctx context.Context, raw json.RawMessage) (shellCall, *CallOutput) {
	args, bad := decodeStrictToolArgs[terminalStartArgs](raw, "terminal_start")
	if bad != nil {
		return shellCall{}, bad
	}
	command, err := json.Marshal(shellArgs{Command: args.Command, RunInBackground: true, Network: args.Network, Outside: args.Outside})
	if err != nil {
		return shellCall{}, &CallOutput{Content: "terminal_start: " + err.Error(), IsError: true}
	}
	call, denied := t.shell.check(ctx, command)
	call.size = &terminalSize{
		cols: min(max(cmp.Or(args.Cols, defaultTerminalCols), minTerminalCols), maxTerminalCols),
		rows: min(max(cmp.Or(args.Rows, defaultTerminalRows), minTerminalRows), maxTerminalRows),
	}
	return call, denied
}

// Deny implements Denier.
func (t *terminalStartTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	_, denied := t.check(ctx, raw)
	return denied
}

func (t *terminalStartTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	call, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	return t.shell.run(ctx, &call)
}

type terminalTypeTool struct{ state *sharedFSState }

func newTerminalTypeTool(st *sharedFSState) Tool { return &terminalTypeTool{state: st} }

type terminalTypeArgs struct {
	ID      string   `json:"id"`
	Text    string   `json:"text,omitempty"`
	Keys    []string `json:"keys,omitempty"`
	WaitFor string   `json:"wait_for,omitempty"`
	WaitMs  int      `json:"wait_ms,omitempty"`
}

func (*terminalTypeTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "terminal_type",
		Description: "Type into a program that terminal_start runs, and see its screen after that; without text and keys only look at it.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "id": {"type": "string", "description": "Id from terminal_start, such as 'bg_1'."},
    "text": {"type": "string", "description": "Text to type as it is; a line break in it is enter."},
    "keys": {"type": "array", "items": {"type": "string"}, "description": "Keys to press after the text, one by one: enter, esc, tab, up, pgdn, f1, ctrl+c, alt+b, or a character."},
    "wait_for": {"type": "string", "description": "Wait until this text stands on the screen."},
    "wait_ms": {"type": "integer", "description": "Wait at most this long (default 3000, with wait_for 30000) for the program to draw."}
  },
  "required": ["id"]
}`),
	}
}

func (*terminalTypeTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a terminalTypeArgs
	_ = json.Unmarshal(raw, &a)
	label := strings.TrimSpace(ui.ClipOneLine(a.ID, 40) + " " + ui.ClipOneLine(typedLabel(a.Text, a.Keys), 100))
	if a.Text == "" && len(a.Keys) == 0 {
		return RiskReadOnly, "terminal_type: " + label
	}
	return RiskExecShell, "terminal_type: " + label
}

// typedLabel is what is typed, as a person reads it.
func typedLabel(text string, keys []string) string {
	parts := make([]string, 0, len(keys)+1)
	if text != "" {
		parts = append(parts, text)
	}
	for _, k := range keys {
		parts = append(parts, "["+strings.TrimSpace(k)+"]")
	}
	return strings.Join(parts, " ")
}

// check finds the terminal and refuses what cannot be typed into it.
func (t *terminalTypeTool) check(ctx context.Context, raw json.RawMessage) (args terminalTypeArgs, e *backgroundEntry, denied *CallOutput) {
	refuse := func(summary, format string, a ...any) *CallOutput {
		return &CallOutput{Content: "terminal_type: " + fmt.Sprintf(format, a...), Summary: summary, IsError: true}
	}
	if denied = t.state.processesDenied(ctx, "terminal_type"); denied != nil {
		return args, nil, denied
	}
	if args, denied = decodeStrictToolArgs[terminalTypeArgs](raw, "terminal_type"); denied != nil {
		return args, nil, denied
	}
	e, ok := t.state.bg.lookup(args.ID)
	if !ok || e.term == nil {
		return args, nil, refuse("unknown id", "no terminal has the id %q; terminal_start gives one", ui.ClipOneLine(args.ID, 40))
	}
	if args.Text == "" && len(args.Keys) == 0 {
		return args, e, nil
	}
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	auth := ac.Authorizer
	switch {
	case ac.ReadTracker != e.term.owner:
		return args, nil, refuse("denied", "only the agent that started %s types into it; you can look at its screen", e.id)
	case auth == nil || auth.Mode() == agent.ModePlan:
		return args, nil, refuse("denied", "nothing is typed into a program in plan mode; look at its screen without text and keys")
	case len(args.Text) > maxTyped || len(args.Keys) > maxKeys:
		return args, nil, refuse("too much", "at most %d bytes of text and %d keys go into one call", maxTyped, maxKeys)
	case strings.ContainsFunc(args.Text, func(r rune) bool { return r < ' ' && r != '\n' && r != '\t' || r == 0x7f }):
		return args, nil, refuse("invalid text", "the text has a control character; name it in keys, such as esc or ctrl+c")
	}
	for _, k := range args.Keys {
		if _, err := e.term.screen.Key(k); err != nil {
			return args, nil, refuse("unknown key", "%v", err)
		}
	}
	if plan := t.rules(ctx, auth, e, args); plan.Decision == agent.DecisionDeny {
		return args, nil, refuse("denied", "denied by policy: %s", plan.Reason)
	}
	return args, e, nil
}

// Deny implements Denier.
func (t *terminalTypeTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *terminalTypeTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, e, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	if args.Text != "" || len(args.Keys) > 0 {
		if !e.proc.State().Running {
			const ended = "nothing was typed, as the program has ended"
			if !e.tell() { // the agent has seen its last screen
				return CallOutput{Content: ended + ": " + formatBackgroundStatus(e.proc.State()), Summary: "ended", IsError: true}, nil
			}
			out := e.look(true)
			out.Content, out.IsError = ended+"\n"+out.Content, true
			return out, nil
		}
		denied, err := t.mayType(ctx, e, args)
		if err != nil {
			return CallOutput{}, err
		}
		if denied != nil {
			return *denied, nil
		}
		if err := e.term.send(ctx, args.Text, args.Keys); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return CallOutput{}, ctxErr
			}
			out := e.look(true)
			out.Content, out.IsError = "terminal_type: "+err.Error()+"\n"+out.Content, true
			return out, nil
		}
	}
	most := terminalWait
	if args.WaitFor != "" {
		most = terminalWaitText
	}
	if args.WaitMs > 0 {
		most = atMost(args.WaitMs, time.Millisecond, terminalWaitMost)
	}
	silent := terminalSilent
	if n := len(args.Keys); n > 0 && isEsc(args.Keys[n-1]) {
		silent = terminalEsc
	}
	came := e.term.settle(ctx, e.proc.Done(), args.WaitFor, silent, most)
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	out := e.look(false)
	if !came {
		out.Content = fmt.Sprintf("[%q did not come within %s]\n", ui.ClipOneLine(args.WaitFor, 80), most) + out.Content
	}
	return out, nil
}
