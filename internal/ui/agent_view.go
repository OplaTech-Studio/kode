package ui

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// The agent view: `kode agents` shows the background sessions over the whole
// screen, with the input box under them, where a line starts a new session. It
// needs the fullscreen renderer.

// SessionRow is a background session in the agent view. State is one of the
// values of the JSON output: needs_input, working, queued, completed, idle,
// failed or stopped.
type SessionRow struct {
	ID, Name string
	State    string
	Since    time.Time // when it came into State
	Summary  string    // what it does, asks or found, in one line
	Dir      string    // where it works, short
	Model    string
	Usage    string // what it has used, short
	Pinned   bool
	Running  bool // it has a process

	Prompt, Result string
	// Questions are what it asked, for QuestionID, when that is what it waits
	// for.
	QuestionID string
	Questions  []AskQuestion
	// OnlyInside marks what can only be answered in the session, as a permission.
	OnlyInside bool
	Facts      []string // the rest of what the panel says about it
}

// Notable states, which the view tells the user about when a session gets there.
var tellsUser = map[string]bool{"needs_input": true, "completed": true, "failed": true}

// AgentViewOptions are what the agent view shows and what its keys do. All but
// Open and Command run while the view goes on; the notice they return is shown.
type AgentViewOptions struct {
	Rows func(ctx context.Context) ([]SessionRow, error)
	// Next says what a new session will use: its model and permission mode.
	Next func() string
	// Dispatch starts a session and returns its id.
	Dispatch func(ctx context.Context, prompt string, images []llm.Image) (id, notice string, err error)
	// Command runs a / command of the view. handled is false for one that is a
	// session's own, which then starts one.
	Command func(ctx context.Context, line string) (notice string, handled, quit bool, err error)
	// Open shows the session id until the user leaves it. io.EOF says that they leave kode with it.
	Open   func(ctx context.Context, id string) (notice string, err error)
	Reply  func(ctx context.Context, id, text string) (notice string, err error)
	Answer func(ctx context.Context, id, questionID string, answers []AskAnswer) (notice string, err error)
	Stop   func(ctx context.Context, id string) (notice string, err error)
	Remove func(ctx context.Context, id string) (notice string, err error)
	Rename func(ctx context.Context, id, name string) error
	Pin    func(ctx context.Context, id string, pinned bool) error
	Swap   func(ctx context.Context, a, b string) error
	// ByDir groups the sessions by directory instead of by state, and SetByDir
	// keeps the user's choice.
	ByDir    bool
	SetByDir func(byDir bool) error
	Bell     bool   // ring when a session needs the user or is done
	Selected string // the session to begin with
}

// AgentViewKeys are the keys of the agent view, listed by "?" in it.
var AgentViewKeys = []HelpKey{
	{Keys: "enter", Does: "start a session with what is in the box, or open the one that is highlighted"},
	{Keys: "↑/↓ · pgup/pgdn", Does: "move between the sessions; home and end go to the first and the last"},
	{Keys: "space", Does: "look at a session and reply to it without opening it"},
	{Keys: "→", Does: "open the session; ← in its empty input box comes back"},
	{Keys: "ctrl+x", Does: "stop the session; again takes it off the list, and its conversation stays"},
	{Keys: "ctrl+t", Does: "pin it, so that it stays on top and keeps its process"},
	{Keys: "ctrl+r", Does: "rename it"},
	{Keys: "shift+↑/↓", Does: "move it in its group"},
	{Keys: "ctrl+s", Does: "group by state or by directory"},
	{Keys: "ctrl+o", Does: "fold the group of the session, or open it again"},
	{Keys: "ctrl+f", Does: "find by name: n:text · s:state · o:text in the answer, also together"},
	{Keys: "/", Does: "/model, /effort and /mode for new sessions · /resume an old one · /exit"},
	{Keys: "esc", Does: "clear the box, close the panel, or leave; the sessions go on"},
}

const (
	agentViewRefresh = 500 * time.Millisecond
	// removeWindow is how long a second ctrl+x takes the session off the list.
	removeWindow = 4 * time.Second
	// minTaskRunes keeps a slip of the keyboard from starting a session.
	minTaskRunes = 4
)

// agentView is the view while it is shown. The editor's mu guards it.
type agentView struct {
	opts AgentViewOptions
	now  func() time.Time
	ctx  context.Context
	acts sync.Mutex // one action after the other

	rows   []SessionRow
	err    error // why the rows are not up to date
	sel    string
	filter viewFilter
	folded map[string]bool

	peek     bool
	about    string // the name of the session that the panel is about
	renaming string // the session whose new name is in the box
	// given are the answers so far to the questions with the id givenFor.
	given    []AskAnswer
	givenFor string

	armed  string // the session that ctrl+x was pressed on
	armedS time.Time

	// loading lets one load run at a time. An older one would undo what a newer
	// one shows, and find no session that was started since it read the rows.
	loading sync.Mutex

	told   map[string]time.Time // the state of each session that the user knows of
	title  string
	notice string

	// open is the session to open and quit the wish to leave. Both end the read
	// of the input box.
	open string
	quit bool
	wake func()
}

// AgentView shows the agent view until the user leaves it, and reports whether
// they did so with esc.
func (p *Prompter) AgentView(ctx context.Context, opts AgentViewOptions) (esc bool, err error) {
	if !p.CanAnswer() || !p.editor.screen.Active() {
		return false, errors.New("the list of sessions needs a terminal; kode agents --json prints it")
	}
	return p.editor.runAgentView(ctx, opts)
}

func (e *Editor) runAgentView(ctx context.Context, opts AgentViewOptions) (esc bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	v := &agentView{opts: opts, now: e.now, ctx: ctx, sel: opts.Selected, folded: map[string]bool{}, wake: func() { /* the box sets wake once it reads */ }}
	e.screen.signal(saveTitleANSI)
	defer e.screen.signal(restoreTitleANSI)
	v.load(e)
	e.mu.Lock()
	e.view = v
	e.redrawActiveLocked()
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.view = nil
		e.mu.Unlock()
		e.screen.closePage()
	}()
	go v.follow(e)

	for ctx.Err() == nil {
		e.screen.pinPage(true)
		line, err := v.readLine(ctx, e)
		e.mu.Lock()
		open, quit := v.open, v.quit
		v.open = ""
		e.mu.Unlock()
		switch {
		case quit:
			return true, nil
		case open != "":
			notice, err := opts.Open(ctx, open)
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			e.mu.Lock()
			v.say(notice, err)
			e.mu.Unlock()
			v.load(e)
		case errors.Is(err, io.EOF), errors.Is(err, ErrInputInterrupted):
			return false, nil
		case err != nil:
			return false, err
		default:
			if v.submit(ctx, e, line, e.TakeImages()) {
				return false, nil
			}
		}
	}
	return false, ctx.Err()
}

// readLine reads the box until a line is sent or wake ends it. What is in the
// box then stays in it.
func (v *agentView) readLine(ctx context.Context, e *Editor) (string, error) {
	reading, stop := context.WithCancel(ctx)
	defer stop()
	e.mu.Lock()
	v.wake = stop
	if v.quit || v.open != "" {
		stop()
	}
	e.mu.Unlock()
	return e.ReadLine(reading, "❯ ")
}

// follow keeps the rows up to date.
func (v *agentView) follow(e *Editor) {
	defer crash.Recover()
	tick := time.NewTicker(agentViewRefresh)
	defer tick.Stop()
	for {
		select {
		case <-v.ctx.Done():
			return
		case <-tick.C:
			v.load(e)
		}
	}
}

// load reads the rows and shows them.
func (v *agentView) load(e *Editor) { v.loadAt(e, "") }

// loadAt is load with the highlight on the session id, or where it is for "".
func (v *agentView) loadAt(e *Editor, id string) {
	v.loading.Lock()
	defer v.loading.Unlock()
	rows, err := v.opts.Rows(v.ctx)
	e.mu.Lock()
	defer e.mu.Unlock()
	if v.ctx.Err() != nil {
		return
	}
	v.sel = cmp.Or(id, v.sel)
	if v.err = err; err == nil {
		v.setRows(e, rows)
	}
	if e.view == v {
		e.redrawActiveLocked()
	}
}

func (v *agentView) setRows(e *Editor, rows []SessionRow) {
	v.rows = rows
	news, waiting := false, 0
	told := make(map[string]time.Time, len(rows))
	for _, r := range rows {
		if r.State == "needs_input" {
			waiting++
		}
		if before, known := v.told[r.ID]; !known || !before.Equal(r.Since) {
			news = news || v.told != nil && tellsUser[r.State]
		}
		told[r.ID] = r.Since
	}
	v.told = told
	if news && v.opts.Bell {
		e.screen.signal("\a")
	}
	title := "kode agents"
	if waiting > 0 {
		title = CountStates(slices.Repeat([]string{"needs_input"}, waiting), "") + " · " + title
	}
	if title != v.title {
		v.title = title
		e.screen.signal(titleANSI(title))
	}
	v.keepSelection()
}

// act runs do beside the view and shows what it says.
func (v *agentView) act(e *Editor, do func(ctx context.Context) (string, error)) {
	go func() {
		defer crash.Recover()
		v.acts.Lock()
		defer v.acts.Unlock()
		notice, err := do(v.ctx)
		e.mu.Lock()
		v.say(notice, err)
		e.mu.Unlock()
		v.load(e)
	}()
}

func (v *agentView) say(notice string, err error) {
	if err != nil {
		notice = err.Error()
	}
	if notice, _, _ = strings.Cut(notice, "\n"); notice != "" { // there is one row for it
		v.notice = notice
	}
}

// submit takes a line that was sent from the box and reports whether to leave.
func (v *agentView) submit(ctx context.Context, e *Editor, line string, images []llm.Image) (quit bool) {
	text := strings.TrimSpace(line)
	e.mu.Lock()
	row, selected := v.selected()
	renaming, peek := v.renaming, v.peek
	v.renaming, v.notice = "", ""
	e.mu.Unlock()
	switch {
	case peek && !selected: // it was for a session that is gone
		e.SetDraft(line, images)
	case renaming != "":
		v.act(e, func(ctx context.Context) (string, error) { return "", v.opts.Rename(ctx, renaming, text) })
	case peek:
		v.reply(e, row, text)
	case textutil.IsCommand(text):
		e.screen.pinPage(false) // it may ask something in a dialog
		notice, handled, quit, err := v.opts.Command(ctx, text)
		if handled || err != nil {
			e.mu.Lock()
			v.say(notice, err)
			e.mu.Unlock()
			v.load(e)
			return quit
		}
		v.start(ctx, e, line, images)
	default:
		v.start(ctx, e, line, images)
	}
	return false
}

// start starts a session. A line that starts none goes back into the box.
func (v *agentView) start(ctx context.Context, e *Editor, line string, images []llm.Image) {
	id, notice, err := "", "", errors.New("a session needs a task of a few words")
	if len([]rune(strings.TrimSpace(line))) >= minTaskRunes || len(images) > 0 {
		id, notice, err = v.opts.Dispatch(ctx, line, images)
	}
	if err != nil {
		e.SetDraft(line, images)
	}
	e.mu.Lock()
	v.say(notice, err)
	e.mu.Unlock()
	v.loadAt(e, id)
}

// reply sends text to a session: as the answer to what it asked, once every
// question has one, or as a message.
func (v *agentView) reply(e *Editor, row SessionRow, text string) {
	if row.QuestionID == "" || textutil.IsCommand(text) {
		v.act(e, func(ctx context.Context) (string, error) { return v.opts.Reply(ctx, row.ID, text) })
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if v.givenFor != row.QuestionID {
		v.givenFor, v.given = row.QuestionID, nil
	}
	if len(v.given) == len(row.Questions) {
		return // sent already
	}
	v.given = append(v.given, answerFrom(row.Questions[len(v.given)], text))
	if len(v.given) == len(row.Questions) {
		answers := slices.Clone(v.given)
		v.act(e, func(ctx context.Context) (string, error) { return v.opts.Answer(ctx, row.ID, row.QuestionID, answers) })
	}
}

// answerFrom reads what the user typed: the numbers of options, one or with
// MultiSelect several, or an answer of their own.
func answerFrom(q AskQuestion, text string) AskAnswer {
	a := AskAnswer{Header: q.Header, Question: q.Question}
	picks := strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' })
	for _, pick := range picks {
		n, err := strconv.Atoi(pick)
		if err != nil || n < 1 || n > len(q.Options) || len(picks) > 1 && !q.MultiSelect {
			a.Selected, a.Custom = nil, text
			return a
		}
		if label := q.Options[n-1].Label; !slices.Contains(a.Selected, label) {
			a.Selected = append(a.Selected, label)
		}
	}
	return a
}

// viewShown reports whether a view with rows of its own has the keys that
// scroll.
func (e *Editor) viewShown() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.aside.open && e.active != nil || e.view != nil || e.agents.view == boardView && !e.agents.list
}

// showViewLocked draws the list over the box, which has just been drawn in rows
// rows.
func (s *editSession) showViewLocked(rows int) {
	e := s.editor
	if s.transient || rows == 0 || e.view == nil && e.agents.view != boardView {
		return
	}
	cols, height, _ := e.tty.Size()
	cols, height = max(20, cols), max(4, height-rows)
	if e.view != nil {
		e.screen.showPage(e.view.text(e.styles, cols, height))
		return
	}
	e.screen.showPage(e.agents.board.text(e.styles, e.activity, e.now(), cols, height))
}

// keyLocked handles the keys of the view and reports whether ev was one. The
// rest is for the box, so a letter is always text.
func (v *agentView) keyLocked(s *editSession, ev inputEvent) bool {
	if s.showKeys || ev.kind == keyText && ev.text == "" && ev.ctrl == 0 || ev.kind == keyMouse || ev.kind == keyNotice {
		return false
	}
	v.notice = ""
	if ev.kind != keyCtrlX {
		v.armed = "" // only two in a row take a session off the list
	}
	if s.menuOpen() {
		return false
	}
	empty := len(s.clusters) == 0
	switch {
	case ev.ctrl == ctrlS:
		v.byDir(s.editor, !v.opts.ByDir)
	case ev.ctrl == ctrlF:
		if empty {
			s.setEntry("n:", false)
		}
	case v.moveKey(ev, empty):
	case v.sessionKey(s, ev):
	case ev.kind == keyEscape:
		v.escape(s, empty)
	case ev.kind == keyEnter && (empty || v.filter.active()), ev.kind == keyRight && empty:
		v.enter()
	case ev.kind == keyLeft && empty, ev.kind == keyShiftTab:
	case ev.kind == keyText && empty && strings.HasPrefix(ev.text, " "):
		if row, ok := v.selected(); ok || v.peek {
			v.peek, v.about = !v.peek, row.Name
		}
		s.insertText(strings.TrimLeft(ev.text, " ")) // typed right after it
	case (ev.kind == keyText || ev.kind == keyPaste) && empty && strings.HasPrefix(ev.text, BashPrefix):
		s.insertText(ev.text) // text as any other: the view runs no commands
	default:
		return false
	}
	s.redrawLocked(true)
	return true
}

// sessionKey handles the keys that do something with the highlighted session.
func (v *agentView) sessionKey(s *editSession, ev inputEvent) bool {
	row, ok := v.selected()
	switch ev.kind {
	case keyCtrlT:
		if ok {
			v.act(s.editor, func(ctx context.Context) (string, error) { return "", v.opts.Pin(ctx, row.ID, !row.Pinned) })
		}
	case keyCtrlR:
		if ok {
			v.renaming = row.ID
			s.setEntry(row.Name, false)
		}
	case keyShiftUp, keyShiftDown:
		if other, found := v.neighbour(row, ev.kind == keyShiftUp); ok && found {
			v.act(s.editor, func(ctx context.Context) (string, error) { return "", v.opts.Swap(ctx, row.ID, other) })
		}
	case keyCtrlX:
		if ok {
			v.stopOrRemove(s.editor, row)
		}
	case keyCtrlO:
		if !v.filter.active() { // which shows every group
			v.fold()
		}
	default:
		return false
	}
	return true
}

func (v *agentView) stopOrRemove(e *Editor, row SessionRow) {
	if v.armed == row.ID && v.now().Sub(v.armedS) < removeWindow {
		v.armed = ""
		v.act(e, func(ctx context.Context) (string, error) { return v.opts.Remove(ctx, row.ID) })
		return
	}
	v.armed, v.armedS = row.ID, v.now()
	if !row.Running {
		v.notice = "ctrl+x again takes " + row.Name + " off the list; its conversation stays"
		return
	}
	v.act(e, func(ctx context.Context) (string, error) {
		notice, err := v.opts.Stop(ctx, row.ID)
		return notice + " · ctrl+x again takes it off the list", err
	})
}

func (v *agentView) escape(s *editSession, empty bool) {
	switch {
	case v.renaming != "" || !empty:
		v.renaming = ""
		s.clearLocked()
	case v.peek:
		v.peek = false
	default:
		v.quit = true
		v.wake()
	}
}

// enter opens the highlighted session, or the group whose heading is highlighted.
func (v *agentView) enter() {
	if strings.HasPrefix(v.sel, groupPrefix) {
		v.fold()
		return
	}
	if row, ok := v.selected(); ok {
		v.open = row.ID
		v.wake()
	}
}

func (v *agentView) byDir(e *Editor, on bool) {
	v.opts.ByDir = on
	v.act(e, func(context.Context) (string, error) { return "", v.opts.SetByDir(on) })
}

// placeholder is drawn in the empty box.
func (v *agentView) placeholder() string {
	row, ok := v.selected()
	switch {
	case v.renaming != "":
		return "a new name"
	case v.peek && !ok:
		return ""
	case !v.peek:
		return "describe a task for a new session"
	case row.QuestionID != "":
		return "a number, or an answer in your own words"
	}
	return "reply to " + row.Name
}

// hintLocked is the line under the box. It reads the filter from the box first,
// which is drawn from top to bottom.
func (v *agentView) hintLocked(s *editSession) string {
	empty := len(s.clusters) == 0
	v.filter = viewFilter{}
	if v.renaming == "" && !v.peek {
		v.filter = parseViewFilter(strings.Join(s.clusters, ""))
	}
	v.keepSelection()
	row, ok := v.selected()
	switch {
	case v.notice != "":
		return ellipsize(oneLine(v.notice), max(20, s.lastCols-1))
	case v.err != nil:
		return "the list is not up to date: " + oneLine(v.err.Error())
	case v.renaming != "":
		return "enter to rename · esc to cancel"
	case v.filter.active():
		return v.filter.hint()
	case v.peek && !ok:
		return "esc clears the box, then closes the panel · ↑/↓ for another session"
	case v.peek && ok && !empty:
		return "enter to send · esc to clear"
	case v.peek && ok:
		what := "remove" // from the list, once it has ended
		if row.Running {
			what = "stop"
		}
		return "enter to open · space to close · ↑/↓ for the next session · ctrl+x to " + what
	case !empty:
		return "enter to start a new session · esc to clear"
	case strings.HasPrefix(v.sel, groupPrefix):
		return "enter to unfold the group · ↑/↓ to move · ? for shortcuts"
	case !ok:
		return "enter to start a session · ? for shortcuts"
	case row.Running:
		return "enter to open · space to reply · ctrl+x to stop · ? for shortcuts"
	}
	return "enter to open · space to reply · ctrl+x to remove · ? for shortcuts"
}
