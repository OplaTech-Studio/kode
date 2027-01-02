package ui

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// ToolCall identifies one tool call for Activity. Index is the call's position
// among the Count calls its agent made in Step.
type ToolCall struct {
	Agent string
	Label string
	Step  int
	Index int
	Count int
	// Declined, passed to Done, marks a call whose approval the user declined.
	Declined bool
	// Printed, passed to Done, is what a command printed. Its last lines are shown.
	Printed string
	// Screen says that Printed is what stands on the screen of a program, of which more
	// is shown.
	Screen bool
	// Images, passed to Done, are what the tool gave the model to look at.
	Images [][]byte
	// Changes, passed to Done, are the files that the call changed.
	Changes []FileDiff
}

const (
	spinnerFrames = "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏"
	spinnerCols   = 2 // of one, and the blank behind it
)

const spinnerInterval = 100 * time.Millisecond

// Activity is the single writer for progress output during a turn. While the
// model works or tools run it keeps a transient status zone at the bottom: a
// block per running sub-agent with its latest tool calls, then a spinner line
// saying what is happening and for how long, with the pet beside it on a wide
// enough terminal. It is hidden while the reply streams, since the text itself
// shows progress. Each finished call becomes a done entry, printed in call
// order within its agent's step; a sub-agent's calls stay in its block and its
// call prints as one entry with its totals. The Prompter holds the same lock
// for as long as an approval prompt is open, so no status line or spinner
// frame lands inside a prompt, and that wait does not count as tool time.
type Activity struct {
	r       *Renderer
	animate bool
	width   func() int
	height  func() int
	now     func() time.Time
	pet     *Pet

	mu         outputLock
	held       bool // a dialog stands where the status zone is drawn
	running    map[callKey]runningCall
	steps      map[stepKey]*stepLines
	phase      activityPhase
	turnStart  time.Time
	step       int
	toolsDone  int
	detail     string    // replaces the running label while set (Detail)
	again      *askAgain // the wait that detail is about, if it is about one
	heard      time.Time // when something last came of the answer, or it was asked for
	unfinished []string  // the rows of the line that the model writes, see unfinishedLine
	stands     bool      // under them it says that nothing more comes
	// afterEntry is set while the last thing printed is a finished tool call.
	afterEntry bool
	shownRows  int           // rows of the status zone on screen
	stop       chan struct{} // non-nil while the ticker runs
	frame      int

	// Sub-agents running now, by agent name and by the call that started
	// them, in start order in live; expanded shows all their calls (ctrl+o).
	subs     map[string]*subRun
	byParent map[callKey]*subRun
	live     []*subRun
	expanded bool

	// runsMu guards runs, the sub-agents that run and the latest that ended,
	// thoughts, what the model thought last, and turn. The input box shows them, and
	// it must not wait for mu, which a dialog holds. It is taken after mu.
	runsMu   sync.Mutex
	printed  string // what ctrl+o or ctrl+t printed last in this turn
	runs     []*subRun
	thoughts []passage
	thinking string // what the model thinks now, as far as it has come
	folds    foldStore
	turn     turnNote
	// agentsChanged tells the input box that a sub-agent started or ended.
	agentsChanged func()

	// todos holds the main agent's current checklist; pendingTodoText queues
	// a changed classic checklist to print right under the active tool entry.
	todos           []TodoItem
	pendingTodoText string

	// debugPause holds the active debugger pause state; pendingDebugText queues
	// a classic pause summary to print right under the active tool entry.
	debugPause       DebugPauseState
	pendingDebugText string

	// aboveInput prints a line above the input box, if kode waits there for
	// the user; set by setInput.
	aboveInput func(text string) bool
	input      *Editor         // the box below, nil without one
	beside     []func() string // to be printed after the reply, see Beside
	waited     time.Duration   // see Waited
}

// activityPhase is what the turn is doing, for the status zone.
type activityPhase uint8

const (
	phaseIdle      activityPhase = iota // no turn
	phaseThinking                       // waiting for the model
	phaseStreaming                      // the reply is being printed
	phaseTools                          // tools are running
)

type stepKey struct {
	agent string
	step  int
}

type callKey struct {
	stepKey
	index int
}

type runningCall struct {
	label   string
	started time.Time
}

type stepLines struct {
	next, count int
	done        map[int]string
}

// NewActivity writes through r. animate turns the spinner line on; pass false
// when the output is not a terminal or colors are off. width reports the
// terminal width (nil means 80 columns).
func NewActivity(r *Renderer, animate bool, width func() int) *Activity {
	a := &Activity{
		r:        r,
		animate:  animate,
		width:    width,
		now:      time.Now,
		running:  map[callKey]runningCall{},
		steps:    map[stepKey]*stepLines{},
		subs:     map[string]*subRun{},
		byParent: map[callKey]*subRun{},
	}
	r.keepThought, r.thinksNow = a.keepThought, a.thinksNow
	if animate {
		r.unfinished = a.unfinishedLine
	}
	return a
}

// SetHeight tells the status zone the terminal height, so sub-agent blocks
// never grow taller than the screen (nil means 24 rows).
func (a *Activity) SetHeight(height func() int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.height = height
}

// setInput gives the activity the input box it prints above and keeps informed.
func (a *Activity) setInput(e *Editor) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.aboveInput, a.input = e.printAbove, e
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	a.agentsChanged = e.RefreshFooter
}

// AttachPet shows p beside the status line. A nil pet shows the line alone.
func (a *Activity) AttachPet(p *Pet) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pet = p
}

// Thinking marks the model as working on step; the first call of a turn
// starts the turn clock.
func (a *Activity) Thinking(step int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.beginLocked()
	a.step, a.detail, a.heard = max(a.step, step), "", a.now()
	a.noteTurn("thinking", step > 0)
	a.setPhaseLocked(phaseThinking)
	a.clearLocked()
	a.drawLocked()
}

// Streaming hides the status zone while the reply is printed. Call it before
// writing each delta; only the first one of a step does anything.
func (a *Activity) Streaming() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.afterEntry = false
	if a.phase == phaseStreaming {
		return
	}
	a.beginLocked()
	a.noteTurn("answers", true)
	a.unfinished = nil
	a.clearLocked()
	a.setPhaseLocked(phaseStreaming)
}

// Start marks c as running. A call of a running sub-agent joins its block.
func (a *Activity) Start(c ToolCall) {
	key := callKey{stepKey{c.Agent, c.Step}, c.Index}
	if a.inBackground(c.Agent, func(run *subRun) { run.startCall(key, c.Label, a.now()) }) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if run := a.subs[c.Agent]; run != nil {
		a.changeRunLocked(func() { run.startCall(key, c.Label, a.now()) })
		return
	}
	a.beginLocked()
	if a.phase != phaseTools {
		a.detail = "" // it was about the answer that asked for c
	}
	a.running[key] = runningCall{label: toolHead(c.Agent, c.Label), started: a.now()}
	a.noteTurn(a.running[key].label, true)
	a.setPhaseLocked(phaseTools)
	a.clearLocked()
	a.drawLocked()
}

// beginLocked starts the turn clock if no turn is in progress.
func (a *Activity) beginLocked() {
	if a.phase == phaseIdle {
		a.turnStart, a.step, a.toolsDone = a.now(), 1, 0
		if s, ok := a.r.statusOut().(*Screen); ok {
			s.SetTurnRunning(true)
		}
	}
}

// setPhaseLocked switches phase, the pet's pose and the spinner ticker.
func (a *Activity) setPhaseLocked(ph activityPhase) {
	a.phase = ph
	if ph != phaseStreaming {
		a.printBesideLocked()
	}
	if a.pet != nil {
		switch ph {
		case phaseThinking:
			a.pet.SetState("thinking")
		case phaseStreaming, phaseTools:
			a.pet.SetState("typing")
		default:
			a.pet.SetState("")
		}
	}
	animated := ph != phaseIdle
	switch {
	case animated && a.animate && a.stop == nil:
		a.stop = make(chan struct{})
		go a.tick(a.stop)
	case !animated && a.stop != nil:
		close(a.stop)
		a.stop = nil
	}
}

// Detail shows text, such as indexing progress, in place of the running
// tools' label until the next call finishes. It only stores the text; the
// spinner shows it on its next frame, so frequent calls stay cheap.
func (a *Activity) Detail(text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.phase == phaseIdle {
		return // it comes from the work of another agent, and nothing would take it away
	}
	a.detail = text
	a.noteTurn(text, false)
}

// Writing shows that the model writes a long call of tool, n bytes so far: a file or
// a plan takes minutes, and nothing else moves until it is whole.
func (a *Activity) Writing(tool string, n int) {
	text := writingText(tool, n)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.detail == text {
		return
	}
	a.beginLocked()
	a.detail = text
	a.noteTurn(text, false)
	if a.phase != phaseThinking {
		a.setPhaseLocked(phaseThinking)
		a.clearLocked()
		a.drawLocked()
	}
}

func writingText(tool string, n int) string {
	what := "a call of " + tool
	switch tool {
	case "write_file", "edit_file":
		what = "a file"
	case "notebook_edit":
		what = "a cell"
	case "artifact_write":
		what = "a document"
	case "bash":
		what = "a command"
	case "task":
		what = "a task for a sub-agent"
	}
	return fmt.Sprintf("Writing %s… %d KB", what, n>>10)
}

// Done records c's result and prints every done entry whose earlier calls in
// the same step have finished too. A sub-agent's call only updates its block;
// the call that ran a sub-agent prints the sub-agent's totals.
func (a *Activity) Done(c ToolCall, result string, isError bool) {
	sk := stepKey{c.Agent, c.Step}
	key := callKey{sk, c.Index}
	if a.inBackground(c.Agent, func(run *subRun) { run.endCall(key, c, result, isError, a.now()) }) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if run := a.subs[c.Agent]; run != nil {
		a.changeRunLocked(func() { run.endCall(key, c, result, isError, a.now()) })
		return
	}
	elapsed := time.Duration(-1)
	if rc, ok := a.running[key]; ok {
		elapsed = a.now().Sub(rc.started)
	}
	delete(a.running, key)
	a.toolsDone++
	a.detail = ""

	var entry string
	if run := a.byParent[key]; run != nil {
		if run.failure == "" && isError {
			a.runsMu.Lock()
			run.failure = firstNonEmpty(flatten(result), "failed")
			a.runsMu.Unlock()
		}
		entry = a.endRunLocked(run)
	} else {
		entry = a.callEntry(c, result, outcomeOf(c, isError), elapsed) + a.imageRows(c)
	}

	st := a.steps[sk]
	if st == nil {
		st = &stepLines{count: c.Count, done: map[int]string{}}
		a.steps[sk] = st
	}
	st.done[c.Index] = entry
	var ready []string
	for line, ok := st.done[st.next]; ok; line, ok = st.done[st.next] {
		ready = append(ready, line)
		delete(st.done, st.next)
		st.next++
	}
	if st.next >= st.count {
		delete(a.steps, sk)
	}

	a.clearLocked()
	if len(ready) > 0 {
		markBlock(a.r.statusOut(), true)
	}
	for _, line := range ready {
		a.writeEntryLocked(line)
	}
	if len(ready) > 0 && a.pendingTodoText != "" {
		_, _ = io.WriteString(a.r.out, a.pendingTodoText)
		a.pendingTodoText = ""
	}
	if len(ready) > 0 && a.pendingDebugText != "" {
		_, _ = io.WriteString(a.r.out, a.pendingDebugText)
		a.pendingDebugText = ""
	}
	a.afterChangeLocked()
}

const (
	// shownOutputLines is how many of the lines that a command printed stand under it: the
	// last ones, where the result of a test run and the reason of a failure are.
	shownOutputLines = 3
	// shownScreenLines is how many of the lines on the screen of a program do.
	shownScreenLines = 14
	// maxOutputRows is how many rows they take at most when they are long.
	maxOutputRows = 8
)

// callEntry is what the conversation has of a finished call: its name, its result, the
// end of what it printed and what it changed. Whatever that leaves out ctrl+o shows.
func (a *Activity) callEntry(c ToolCall, result string, outcome toolOutcome, elapsed time.Duration) string {
	lines := strings.Split(strings.Trim(TermSafe(c.Printed), "\n"), "\n")
	lines = slices.DeleteFunc(lines, func(l string) bool { return strings.TrimSpace(l) == "" })
	most := shownOutputLines
	if c.Screen {
		most = shownScreenLines
	}
	more := max(0, len(lines)-most)
	lines = lines[more:]
	link := ""
	if _, cut := a.r.outputRows(lines, maxOutputRows); more > 0 || cut {
		link = a.keepThought(passage{toolHead(c.Agent, c.Label), c.Printed})
	}
	change := a.changeOf(c)
	return a.r.blockText(func(cols, _ int) string {
		r := a.r.at(cols)
		var b strings.Builder
		b.WriteString(r.toolEntry(c.Agent, c.Label, result, outcome, elapsed))
		most := 0
		if link != "" && !c.Screen {
			most = maxOutputRows
		}
		rows, cut := r.outputRows(lines, most)
		note := ""
		switch {
		case more > 0:
			note = "… " + countOf(more, "line", "lines") + " before (ctrl+o to show)"
		case cut:
			note = "… long lines are cut (ctrl+o to show)"
		}
		if note != "" {
			b.WriteString(toolResultPad + r.folded(r.styles.Dim(ellipsize(note, max(4, cols-1-toolResultCols))), link) + "\n")
		}
		for _, row := range rows {
			b.WriteString(toolResultPad + r.styles.Dim(row) + "\n")
		}
		for _, row := range r.changeRows(change) {
			b.WriteString(toolResultPad + row + "\n")
		}
		return b.String()
	})
}

// outputRows wraps lines into the column under a call, into about most rows (0: all of
// them), and reports whether it had to cut some of the lines for that.
func (r *Renderer) outputRows(lines []string, most int) (rows []string, cut bool) {
	width := max(8, r.cols()-1-toolResultCols)
	each := make([][]string, len(lines))
	n := 0
	for i, l := range lines {
		each[i] = wrapPlainLine(l, width, min(leadingSpaces(l), width/3))
		n += len(each[i])
	}
	for _, of := range each {
		if room := max(1, most/max(1, len(lines))); most > 0 && n > most && len(of) > room {
			of, cut = append(of[:room-1:room-1], ellipsize(of[room-1]+"…", width)), true
		}
		rows = append(rows, of...)
	}
	return rows, cut
}

const (
	maxToolImages    = 2
	maxToolImageCols = 64
	maxToolImageRows = 18
)

// imageRows show what the model sees, such as a page in the browser, where the
// terminal has pictures in cells.
func (a *Activity) imageRows(c ToolCall) string {
	var b strings.Builder
	for _, raw := range c.Images[:min(len(c.Images), maxToolImages)] {
		for _, row := range a.r.links.imageCellRows(raw, min(maxToolImageCols, a.r.cols()-1-toolResultCols), maxToolImageRows) {
			b.WriteString(toolResultPad + row + "\n")
		}
	}
	return b.String()
}

// writeEntryLocked prints a finished tool call, one blank line after another.
func (a *Activity) writeEntryLocked(entry string) {
	if a.afterEntry {
		entry = "\n" + entry
	}
	a.afterEntry = true
	_, _ = io.WriteString(a.r.out, entry)
}

// UserMessage prints a message the user sent during the turn at the point
// it joined the conversation: as a sent prompt, shown as the input box
// showed it, with a dim note saying when it was sent.
func (a *Activity) UserMessage(shown string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.afterEntry = false
	a.clearLocked()
	markBlock(a.r.statusOut(), false)
	var b strings.Builder
	a.r.transcriptPrompt(&b, ">", shown)
	b.WriteString("  " + a.r.styles.Dim("sent during the turn") + "\n")
	_, _ = io.WriteString(a.r.out, b.String())
	a.drawLocked()
}

// Info prints a dim notice between status lines, laid out like Renderer.Info.
func (a *Activity) Info(text string) { a.print(a.r.notice(text, a.r.styles.Dim)) }

// Warn is Info in the warning color.
func (a *Activity) Warn(text string) { a.print(a.r.notice(text, a.r.styles.Warn)) }

// print prints rows between status lines, and returns where a Screen has the first of them.
func (a *Activity) print(rows string) (from int) {
	a.mu.Lock()
	above := a.aboveInput
	a.mu.Unlock()
	// Without mu: the editor may hold its own lock while it waits for mu.
	if from = a.r.screen().nextRow(); above != nil && above(rows) {
		return from
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// A note after a tool call stands apart from it, and from the next one.
	note := strings.TrimSpace(rows) != ""
	if a.afterEntry = a.afterEntry && note && !strings.HasPrefix(rows, "\n"); a.afterEntry {
		rows = "\n" + rows
	}
	a.clearLocked()
	if note {
		markBlock(a.r.statusOut(), false)
	}
	from = a.r.screen().nextRow() // without the status lines, which were there
	_, _ = io.WriteString(a.r.out, rows)
	a.drawLocked()
	return from
}

// Address prints hint as Info does and address below it as it is: a line break of
// ours would break the copy of one that is wider than the terminal. Where the
// terminal has links, it is one.
func (a *Activity) Address(hint, address string) {
	line := TermSafe(address)
	if target, ok := safeLinkURL(address); ok && a.r.links.linksOn() {
		line = osc8Open(target) + line + osc8Close
	}
	a.Info(hint)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clearLocked()
	_, _ = io.WriteString(a.r.out, line+"\n")
	a.drawLocked()
}

// Finish ends a turn: it clears the spinner line and prints done lines still
// waiting on a call that never finished (an error or a rejection stopped it).
func (a *Activity) Finish() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runsMu.Lock()
	a.printed = ""
	a.runsMu.Unlock()
	a.clearLocked()
	keys := make([]stepKey, 0, len(a.steps))
	for k := range a.steps {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(x, y stepKey) int {
		return cmp.Or(cmp.Compare(x.agent, y.agent), cmp.Compare(x.step, y.step))
	})
	for _, k := range keys {
		done := a.steps[k].done
		idx := make([]int, 0, len(done))
		for i := range done {
			idx = append(idx, i)
		}
		slices.Sort(idx)
		for _, i := range idx {
			a.writeEntryLocked(done[i])
		}
	}
	// A sub-agent whose call never finished (an error or Ctrl+C) still
	// prints its entry.
	for len(a.live) > 0 {
		a.writeEntryLocked(a.endRunLocked(a.live[0]))
	}
	clear(a.steps)
	clear(a.running)
	if a.pendingTodoText != "" {
		_, _ = io.WriteString(a.r.out, a.pendingTodoText)
		a.pendingTodoText = ""
	}
	if a.pendingDebugText != "" {
		_, _ = io.WriteString(a.r.out, a.pendingDebugText)
		a.pendingDebugText = ""
	}
	a.detail, a.afterEntry = "", false
	a.setPhaseLocked(phaseIdle)
	a.noteTurn("", true)
	if s, ok := a.r.statusOut().(*Screen); ok {
		s.SetTurnRunning(false)
	}
}

// SetTodos updates the main agent's checklist. In fullscreen it updates the
// pinned block above the input box; in classic it prints the checklist whenever
// it changes.
func (a *Activity) SetTodos(items []TodoItem) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := !slices.Equal(a.todos, items)
	a.todos = slices.Clone(items)
	if s, ok := a.r.statusOut().(*Screen); ok {
		s.SetTodos(a.todos)
		if s.Active() {
			a.pendingTodoText = ""
			return
		}
	}
	if !changed {
		return
	}
	text := FormatTodoList(a.todos, a.r.styles, a.r.cols()-1)
	if len(a.running) > 0 || len(a.steps) > 0 {
		a.pendingTodoText = text
		return
	}
	a.clearLocked()
	markBlock(a.r.statusOut(), true)
	_, _ = io.WriteString(a.r.out, text)
	a.drawLocked()
}

// SetBoard shows the tasks of a team in place of the checklist: in fullscreen,
// and there as long as the team is at work, also between turns.
func (a *Activity) SetBoard(items []TodoItem, atWork bool) {
	if s, ok := a.r.statusOut().(*Screen); ok {
		s.SetTodos(items)
		s.showTodosIdle(atWork)
	}
}

// RestoreTodos replaces the checklist state on /resume or /clear without
// emitting a classic change block.
func (a *Activity) RestoreTodos(items []TodoItem) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.todos = slices.Clone(items)
	a.pendingTodoText = ""
	if s, ok := a.r.statusOut().(*Screen); ok {
		s.SetTodos(a.todos)
	}
}

// SetDebugPause updates the active debugger pause state. In fullscreen it pins
// the stop location and top locals above the input box while paused (and clears
// them when running or stopped); in classic it prints the pause block on stop.
func (a *Activity) SetDebugPause(st DebugPauseState) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := !equalDebugPauseState(a.debugPause, st)
	a.debugPause = cloneDebugPauseState(st)
	if s, ok := a.r.statusOut().(*Screen); ok {
		s.SetDebugPause(a.debugPause)
		if s.Active() {
			a.pendingDebugText = ""
			return
		}
	}
	if !st.Paused {
		a.pendingDebugText = ""
		return
	}
	if !changed {
		return
	}
	text := FormatDebugPause(a.debugPause, a.r.styles, a.r.cols()-1)
	if len(a.running) > 0 || len(a.steps) > 0 {
		a.pendingDebugText = text
		return
	}
	a.clearLocked()
	markBlock(a.r.statusOut(), true)
	_, _ = io.WriteString(a.r.out, text)
	a.drawLocked()
}

func (a *Activity) todosText() (text, note string) {
	a.mu.Lock()
	items := slices.Clone(a.todos)
	a.mu.Unlock()
	if len(items) == 0 {
		return "", noTodosNote
	}
	return a.printOnce(FormatTodoList(items, a.r.styles, a.r.cols()-1))
}

// TaskList is the whole task list as plain text, each item in full, however little
// room the one above the input box has.
func (a *Activity) TaskList() string {
	a.mu.Lock()
	items := slices.Clone(a.todos)
	a.mu.Unlock()
	if len(items) == 0 {
		return noTodosNote
	}
	return strings.TrimSpace(FormatTodoList(items, NewStyles(true), 1<<10)) // the longest item has 200 characters
}

// byNobody is what a dialog has for its asker that the user has opened: all work goes on behind it.
const byNobody = ""

// Waited is how long the main agent has waited for answers of the user so far, which is no work.
func (a *Activity) Waited() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.waited
}

// hold makes room for a dialog: it clears the status zone, and the returned func redraws it. What is
// printed meanwhile goes above the dialog, so the work goes on behind a list that stands open. Where
// no Screen can do that it waits. asker is the agent that waits for the answer, whose tools do not work
// for so long, or byNobody. A nil Activity holds nothing.
func (a *Activity) hold(asker string) func() {
	if a == nil {
		return func() { /* a nil Activity holds nothing */ }
	}
	a.mu.Lock()
	a.clearLocked()
	heldAt := a.now()
	s, beside := a.r.statusOut().(*Screen)
	if a.afterEntry && !s.Active() { // which leaves the blank row itself, and only while the dialog stands
		a.afterEntry = false
		_, _ = io.WriteString(a.r.out, "\n")
	}
	if beside {
		a.held = true
		s.setDialog(true)
		a.mu.Unlock()
	}
	return func() {
		if beside {
			a.mu.Lock()
			a.held = false
			s.setDialog(false)
		}
		defer a.mu.Unlock()
		waited := a.now().Sub(heldAt)
		if asker == "main" {
			a.waited += waited
		}
		for k, rc := range a.running {
			if (!beside || k.agent == asker) && !rc.started.After(heldAt) {
				rc.started = rc.started.Add(waited)
				a.running[k] = rc
			}
		}
		a.drawLocked()
	}
}

// afterChangeLocked goes back to thinking once the last tool finished (the
// loop sends the results to the model next), then redraws.
func (a *Activity) afterChangeLocked() {
	if len(a.running) == 0 && a.phase == phaseTools {
		a.setPhaseLocked(phaseThinking)
	}
	a.drawLocked()
}

// tick advances the spinner until stop closes. Comparing stop with a.stop under
// the lock keeps a late tick from drawing after the ticker was stopped.
func (a *Activity) tick(stop chan struct{}) {
	defer crash.Recover()
	t := time.NewTicker(spinnerInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if !a.mu.TryLock() {
				continue // a question stands there, or something is printed
			}
			if a.stop != stop {
				a.mu.Unlock()
				return
			}
			if a.phase == phaseStreaming && !a.stands && a.quietLocked(a.now()) == 0 {
				a.mu.Unlock()
				continue // the stream itself draws every change
			}
			a.frame++
			// One write for both, so no frame shows the zone cleared.
			frame := a.clearSeqLocked()
			next, rows := a.drawSeqLocked()
			if frame = append(frame, next...); len(frame) > 0 {
				writeLive(a.r.statusOut(), frame, rows)
			}
			a.mu.Unlock()
		}
	}
}

// clearLocked erases the status zone and shows the cursor again; drawLocked
// hides it so it does not blink beside the pet.
func (a *Activity) clearLocked() {
	if b := a.clearSeqLocked(); b != nil {
		writeLive(a.r.statusOut(), b, 0)
	}
}

// clearSeqLocked returns the bytes that erase the status zone, nil when it
// is not shown, and marks it gone.
func (a *Activity) clearSeqLocked() []byte {
	var b []byte
	switch {
	case a.shownRows > 1:
		b = fmt.Appendf(nil, "\x1b[%dA\r\x1b[J%s", a.shownRows-1, showCursor)
	case a.shownRows == 1:
		b = []byte("\r\x1b[2K" + showCursor)
	}
	a.shownRows = 0
	return b
}

const (
	hideCursor = "\x1b[?25l"
	showCursor = "\x1b[?25h"
)

// drawLocked draws the status zone: a spinner, what is happening (the running
// call's label, a count when several run, or "Thinking…"), and dim progress:
// time since the turn began, the step and the tools finished so far. On a wide
// terminal the pet sits at the right, with the line beside its middle row.
func (a *Activity) drawLocked() {
	if b, rows := a.drawSeqLocked(); rows > 0 {
		writeLive(a.r.statusOut(), b, rows)
	}
}

// drawSeqLocked returns the frame of the status zone and its rows (0 and nil
// when nothing is to be drawn), and marks it shown.
func (a *Activity) drawSeqLocked() ([]byte, int) {
	if a.held {
		return nil, 0
	}
	if a.shownRows == 0 && a.phase == phaseStreaming {
		return a.unfinishedSeqLocked()
	}
	if !a.animate || a.shownRows > 0 || (a.phase != phaseThinking && a.phase != phaseTools) {
		return nil, 0
	}
	blocks, line, rows := a.zoneLocked()
	if len(blocks) == 0 {
		a.shownRows = rows
		return []byte(hideCursor + line), rows
	}
	a.shownRows = len(blocks) + rows
	return []byte(hideCursor + strings.Join(blocks, "\r\n") + "\r\n" + line), a.shownRows
}

// zoneLocked lays out the status zone: the sub-agent blocks' rows, then the
// spinner line (with the pet beside it) and how many rows that line takes.
func (a *Activity) zoneLocked() (blocks []string, line string, rows int) {
	now, cols := a.now(), a.cols()
	line, rows = a.statusRowsLocked(now, cols)
	blocks = a.blockRowsLocked(cols, rows, now)
	// What goes on stands as far under the last call as the next one will. Beside the pet it does
	// so already.
	if a.afterEntry && (len(blocks) > 0 || strings.TrimSpace(line[:min(len(line), cols/2)]) != "") {
		blocks = append([]string{""}, a.blockRowsLocked(cols, rows+1, now)...)
	}
	return blocks, line, rows
}

// statusRowsLocked is the status line with what stands under it, laid out in cols columns,
// and how many rows that takes. While the pet stands at the right the line is beside its
// middle row.
func (a *Activity) statusRowsLocked(now time.Time, cols int) (text string, n int) {
	var petRows []string
	textCols := cols - 1 // one column short of the edge, so a line never wraps
	if a.pet != nil && cols >= petMinCols {
		if petRows = a.pet.visibleRows(); petRows != nil {
			textCols = cols - a.pet.Width() - 3
		}
	}
	rows := []string{a.spinnerLineLocked(now, textCols)}
	if w := a.againLocked(); w != nil {
		_, later := w.line(now, textCols-spinnerCols)
		rows = append(rows, w.rows(now, later, a.waitHelp(), textCols+1, a.r.styles.Dim)...)
	} else if a.silentLocked(now) > 0 {
		rows = append(rows, waitRows("", a.waitHelp(), textCols+1, a.r.styles.Dim)...)
	}
	if len(petRows) > 0 {
		rows = a.besidePet(petRows, rows, cols)
	}
	return strings.Join(rows, "\r\n"), len(rows)
}

// spinnerLineLocked is the spinner, what is happening and the dim progress,
// in at most textCols columns.
func (a *Activity) spinnerLineLocked(now time.Time, textCols int) string {
	frames := []rune(spinnerFrames)
	head := string(frames[a.frame%len(frames)]) + " " + a.zoneTextLocked(now, textCols-spinnerCols)
	// Where there is no room for all of it, what is going on comes before for how long.
	progress := a.progressLocked(now)
	plain := TermSafe(head)
	for n := len(progress); n > 0; n-- {
		if with := TermSafe(head + "  " + strings.Join(progress[:n], " · ")); uniseg.StringWidth(with) <= textCols {
			plain = with
			break
		}
	}
	plain = ellipsize(plain, textCols)
	// The label in the accent color, or that of a warning while nothing goes on; the progress dim.
	label, color := plain, a.r.styles.Accent
	if w := uniseg.StringWidth(TermSafe(head)); w < uniseg.StringWidth(plain) {
		label = truncateCells(plain, w)
	}
	if a.againLocked() != nil {
		color = a.r.styles.Warn
	}
	return color(label) + a.r.styles.Dim(plain[len(label):])
}

// zoneTextLocked is what the spinner line says is happening: the running
// call's label, a count when several run, the detail while set, or
// "Thinking…". Only a wait looks at cols, the columns there are for it.
func (a *Activity) zoneTextLocked(now time.Time, cols int) string {
	// A call running a sub-agent has a block of its own above the line.
	tools := len(a.running) - len(a.byParent)
	if w := a.againLocked(); w != nil {
		line, _ := w.line(now, cols)
		return line
	}
	if a.phase == phaseTools {
		if tools > 0 {
			return a.runningTextLocked(tools, now)
		}
		if len(a.live) > 0 {
			return fmt.Sprintf("waiting for %s…", countOf(len(a.live), "sub-agent", "sub-agents"))
		}
	}
	if quiet := a.silentLocked(now); quiet > 0 {
		return "no word from the provider for " + formatElapsed(quiet)
	}
	return cmp.Or(a.detail, "Thinking…")
}

// longQuiet is how long the model says nothing before the user hears that it is the
// provider they wait for.
const longQuiet = 20 * time.Second

// quietLocked is for how long the model has said nothing, 0 while that is no wonder.
func (a *Activity) quietLocked(now time.Time) time.Duration {
	if quiet := now.Sub(a.heard); !a.heard.IsZero() && quiet >= longQuiet {
		return quiet
	}
	return 0
}

// silentLocked is quietLocked while the status line has nothing else to tell.
func (a *Activity) silentLocked(now time.Time) time.Duration {
	if a.detail != "" || a.phase != phaseThinking {
		return 0
	}
	return a.quietLocked(now)
}

// Heard notes that something of the answer has come, a thought included.
func (a *Activity) Heard() {
	a.mu.Lock()
	a.heard = a.now()
	a.mu.Unlock()
}

// runningTextLocked is the label of the tools running now: the oldest call's
// label and for how long it has run, a count when several run, or the detail
// while it is set.
func (a *Activity) runningTextLocked(tools int, now time.Time) string {
	var oldest time.Time
	text := "" // the loop sets it: tools > 0 means a call that is no sub-agent's runs
	for k, rc := range a.running {
		if a.byParent[k] != nil {
			continue
		}
		text = rc.label
		if oldest.IsZero() || rc.started.Before(oldest) {
			oldest = rc.started
		}
	}
	if tools > 1 {
		text = fmt.Sprintf("running %d tools…", tools)
	}
	if a.detail != "" {
		text = a.detail
	}
	if secs := int(now.Sub(oldest).Seconds()); secs >= 1 {
		text += fmt.Sprintf(" (%ds)", secs)
	}
	return text
}

// progressLocked is the dim part of the line: time since the turn began, the
// step and the tools finished so far. A line about a silent provider has a time already.
func (a *Activity) progressLocked(now time.Time) (parts []string) {
	if a.silentLocked(now) == 0 {
		parts = append(parts, formatElapsed(now.Sub(a.turnStart)))
	}
	if a.step > 1 {
		parts = append(parts, fmt.Sprintf("step %d", a.step))
	}
	if a.toolsDone > 0 {
		parts = append(parts, fmt.Sprintf("%d %s done", a.toolsDone, textutil.Plural(a.toolsDone, "tool", "tools")))
	}
	return parts
}

// besidePet lays the pet's rows out at the right of cols columns, with the first of rows
// beside the pet's middle row and the others under it.
func (a *Activity) besidePet(petRows, rows []string, cols int) []string {
	out := slices.Concat(make([]string, len(petRows)/2), rows)
	out = append(out, make([]string, max(0, len(petRows)-len(out)))...)
	for i, pr := range petRows {
		out[i] += strings.Repeat(" ", max(1, cols-1-a.pet.Width()-visibleWidth(out[i]))) + pr
	}
	return out
}

// formatElapsed renders d as "4s" or "2m05s".
func formatElapsed(d time.Duration) string {
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
}
