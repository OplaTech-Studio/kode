package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// maxEndedRuns is how many ended sub-agents can still be looked at.
	maxEndedRuns = 8
	// maxRunItems bounds what is kept of the conversation of one sub-agent.
	maxRunItems = 400
)

// subRun is one sub-agent: the call that started it, its conversation and its
// totals. It changes only with runsMu held.
type subRun struct {
	name    string
	label   string // the parent call's label: "task: Inspect memory usage"
	at      callKey
	started time.Time
	ended   time.Time
	moved   time.Time // when it last did, said or was told something
	calls   []*subCall
	open    map[callKey]int // running calls, by position in calls
	tokens  int
	writing string // the long call that the model writes now
	final   string
	failure string
	// background marks one that outlives the turn and has no block above the
	// spinner, and idle one that waits to be told more.
	background, idle bool
	items            []runItem
	cutItems         int // items no longer kept
}

type subCall struct {
	label   string
	done    bool
	outcome toolOutcome // once it is done
	result  string
	started time.Time
	took    time.Duration
}

// runItem is one entry of a sub-agent's conversation: what it was told, what
// it said, or a tool call.
type runItem struct {
	kind runItemKind
	text string
	call *subCall // for runCall
	// drawn is the entry as it was last drawn, for width columns.
	drawn string
	width int
}

type runItemKind uint8

const (
	runTold runItemKind = iota
	runSaid
	runCall
)

func (run *subRun) add(it runItem, now time.Time) {
	run.moved, run.writing = now, ""
	run.items = append(run.items, it)
	if n := len(run.items) - maxRunItems; n > 0 {
		run.items = slices.Delete(run.items, 0, n)
		run.cutItems += n
	}
}

// inCallOrder adds run to runs, before those of its step that were called
// later: the calls of one step start in no particular order.
func inCallOrder(runs []*subRun, run *subRun) []*subRun {
	i := len(runs)
	for i > 0 && runs[i-1].ended.IsZero() && runs[i-1].at.stepKey == run.at.stepKey && runs[i-1].at.index > run.at.index {
		i--
	}
	return slices.Insert(runs, i, run)
}

// SubagentStart opens a block for the sub-agent name, which parent runs with
// prompt. One in the background has no block, as nothing waits for it; it must
// not wait for mu either, which a dialog holds until the user has answered.
func (a *Activity) SubagentStart(parent ToolCall, name, prompt string, background bool) {
	defer a.tellInput() // without mu, as the box may wait for it
	run := &subRun{
		name: name, label: parent.Label, at: callKey{stepKey{parent.Agent, parent.Step}, parent.Index},
		started: a.now(), open: map[callKey]int{}, background: background,
	}
	if background {
		a.keepRun(run, prompt)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.subs[name] != nil {
		return
	}
	a.keepRun(run, prompt)
	a.subs[name] = run
	a.byParent[run.at] = run
	a.live = inCallOrder(a.live, run)
	a.clearLocked()
	a.drawLocked()
}

// keepRun lists run, whose conversation goes on when it was resumed.
func (a *Activity) keepRun(run *subRun, prompt string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	if i := slices.IndexFunc(a.runs, func(r *subRun) bool { return r.name == run.name }); i >= 0 {
		if a.runs[i].idle {
			a.runs[i].idle = false
			a.runs[i].add(runItem{kind: runTold, text: prompt}, a.now())
			return
		}
		run.items, run.cutItems = a.runs[i].items, a.runs[i].cutItems
		a.runs = slices.Delete(a.runs, i, i+1)
	}
	run.add(runItem{kind: runTold, text: prompt}, a.now())
	a.runs = inCallOrder(a.runs, run)
}

// inBackground calls change with the running background sub-agent called name
// and reports whether there is one.
func (a *Activity) inBackground(name string, change func(run *subRun)) bool {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	run := a.runLocked(name)
	if run == nil || !run.background || !run.ended.IsZero() {
		return false
	}
	change(run)
	return true
}

// changeRunLocked changes a sub-agent that has a block, and draws it.
func (a *Activity) changeRunLocked(change func()) {
	a.runsMu.Lock()
	change()
	a.runsMu.Unlock()
	a.clearLocked()
	a.drawLocked()
}

// SubagentSaid adds a reply of the sub-agent to its conversation.
func (a *Activity) SubagentSaid(name, text string) { a.addToRun(name, runSaid, text) }

// SubagentTold adds what the user or the main agent said to the sub-agent.
func (a *Activity) SubagentTold(name, text string) { a.addToRun(name, runTold, text) }

func (a *Activity) addToRun(name string, kind runItemKind, text string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	if run := a.runLocked(name); run != nil {
		run.add(runItem{kind: kind, text: text}, a.now())
	}
}

// runLocked needs runsMu.
func (a *Activity) runLocked(name string) *subRun {
	if i := slices.IndexFunc(a.runs, func(r *subRun) bool { return r.name == name }); i >= 0 {
		return a.runs[i]
	}
	return nil
}

// SubagentTokens records the sub-agent's token total so far.
func (a *Activity) SubagentTokens(name string, tokens int) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	if run := a.runLocked(name); run != nil {
		run.tokens = max(0, tokens)
	}
}

// SubagentWriting is Writing for a sub-agent.
func (a *Activity) SubagentWriting(name, tool string, n int) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	if run := a.runLocked(name); run != nil {
		run.writing = writingText(tool, n)
	}
}

// SubagentEnd records how the sub-agent ended: its answer, or failure saying
// why it has none. Its block stays until the call that ran it is done.
func (a *Activity) SubagentEnd(name, final, failure string) {
	defer a.tellInput()
	end := func(run *subRun) { run.ended, run.final, run.failure, run.idle = a.now(), final, failure, false }
	if a.inBackground(name, func(run *subRun) { end(run); a.dropOldRunsLocked() }) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if run := a.subs[name]; run != nil {
		a.runsMu.Lock()
		defer a.runsMu.Unlock()
		end(run)
	}
}

// SubagentWaits lists a member of a team that has not been asked anything yet.
func (a *Activity) SubagentWaits(name string) {
	defer a.tellInput()
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	if a.runLocked(name) == nil {
		a.runs = append(a.runs, &subRun{name: name, label: name, started: a.now(), open: map[callKey]int{}, background: true, idle: true})
	}
}

// SubagentIdle records that the background sub-agent has answered and waits.
func (a *Activity) SubagentIdle(name string) {
	defer a.tellInput()
	a.inBackground(name, func(run *subRun) { run.idle = true })
}

// ForgetSubagents takes the sub-agents called names from the list.
func (a *Activity) ForgetSubagents(names []string) {
	defer a.tellInput()
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	a.runs = slices.DeleteFunc(a.runs, func(r *subRun) bool { return slices.Contains(names, r.name) })
}

func (a *Activity) tellInput() {
	a.runsMu.Lock()
	changed := a.agentsChanged
	a.runsMu.Unlock()
	if changed != nil {
		changed()
	}
}

func (run *subRun) startCall(key callKey, label string, now time.Time) {
	call := &subCall{label: label, started: now}
	run.open[key] = len(run.calls)
	run.calls = append(run.calls, call)
	run.add(runItem{kind: runCall, call: call}, now)
}

func (run *subRun) endCall(key callKey, c ToolCall, result string, isError bool, now time.Time) {
	if i, ok := run.open[key]; ok {
		delete(run.open, key)
		call := run.calls[i]
		call.label, call.done, call.result = c.Label, true, result
		call.took, run.moved = now.Sub(call.started), now
		call.outcome = outcomeOf(c, isError)
	}
}

func outcomeOf(c ToolCall, isError bool) toolOutcome {
	switch {
	case c.Declined:
		return toolDeclined
	case isError:
		return toolFailed
	}
	return toolOK
}

// endRunLocked removes run's block, keeps it to be looked at and returns its
// done entry.
func (a *Activity) endRunLocked(run *subRun) string {
	a.runsMu.Lock()
	if run.ended.IsZero() {
		run.ended = a.now()
		if run.failure == "" {
			run.failure = "Interrupted"
		}
	}
	clear(run.open)
	a.dropOldRunsLocked()
	a.runsMu.Unlock()
	delete(a.subs, run.name)
	if a.byParent[run.at] == run {
		delete(a.byParent, run.at)
	}
	a.live = slices.DeleteFunc(a.live, func(r *subRun) bool { return r == run })
	return a.subEntry(run, a.expanded)
}

// dropOldRunsLocked needs runsMu.
func (a *Activity) dropOldRunsLocked() {
	over := -maxEndedRuns
	for _, r := range a.runs {
		if !r.ended.IsZero() {
			over++
		}
	}
	a.runs = slices.DeleteFunc(a.runs, func(r *subRun) bool {
		drop := over > 0 && !r.ended.IsZero()
		if drop {
			over--
		}
		return drop
	})
}

// agentRow is a sub-agent in the list under the input box.
type agentRow struct {
	name, title, status string
	running             bool
	idle, background    bool
	doing               string        // the first part of status
	since               time.Duration // that it is at that
	tokens              int
	began               time.Time
	took                time.Duration // until it ended or came to rest
}

// agentRows lists the sub-agents that run and the latest that ended, in the
// order they started, and after them those that wait for something to do.
func (a *Activity) agentRows() []agentRow {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	rows := make([]agentRow, len(a.runs))
	for i, run := range a.runs {
		rows[i] = agentRow{name: run.name, title: toolHead("", run.label), running: run.ended.IsZero()}
		doing := "thinking"
		switch {
		case run.failure != "":
			doing = flatten(run.failure)
		case !rows[i].running:
			doing = "done"
		case run.idle:
			doing = "idle"
		case len(run.open) > 0:
			doing = toolHead("", run.calls[len(run.calls)-1].label)
		case run.writing != "":
			doing = run.writing
		}
		rows[i].doing, rows[i].idle, rows[i].background, rows[i].tokens = doing, run.idle, run.background, run.tokens
		rows[i].since = a.now().Sub(run.moved)
		rows[i].began, rows[i].took = run.started, run.until(a.now()).Sub(run.started)
		status := doing
		if rows[i].running && !run.idle && rows[i].since >= longWait {
			status += " for " + formatDuration(rows[i].since)
		}
		if !run.idle || len(run.calls) > 0 {
			status += " · " + subTotals(run, a.now(), 0)
		}
		rows[i].status = status
	}
	slices.SortStableFunc(rows, func(x, y agentRow) int {
		switch {
		case x.idle == y.idle:
			return 0
		case x.idle:
			return 1
		}
		return -1
	})
	return rows
}

// BackgroundDoing is the sub-agent in the background that began last among those
// at work, and what it does. One that uses a tool goes before one that thinks.
func (a *Activity) BackgroundDoing() (name, doing string) {
	if a == nil {
		return "", ""
	}
	for _, r := range a.agentRows() {
		if r.running && r.background && !r.idle && (doing == "" || doing == "thinking" || r.doing != "thinking") {
			name, doing = r.name, r.doing
		}
	}
	return name, doing
}

// runText draws the conversation of the sub-agent called name, as kode's own
// is drawn, or is "" when it is no longer kept.
func (a *Activity) runText(name string) string {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	run := a.runLocked(name)
	if run == nil {
		return ""
	}
	st, width := a.r.styles, a.r.cols()
	var b strings.Builder
	b.WriteString(a.r.styledHead(ellipsize(toolHead("", run.label), max(4, width-len(run.name)-4))) + st.Dim(" · "+run.name) + "\n")
	if run.cutItems > 0 {
		b.WriteString("\n  " + st.Dim(fmt.Sprintf("… %d earlier entries", run.cutItems)) + "\n")
	}
	for i := range run.items {
		it := &run.items[i]
		if it.width != width {
			it.drawn, it.width = a.drawItem(*it), width
			if it.kind == runCall && !it.call.done && run.ended.IsZero() {
				it.width = 0 // it changes yet
			}
		}
		b.WriteString("\n" + it.drawn)
	}
	b.WriteString("\n")
	totals := subTotals(run, a.now(), 0)
	switch {
	case run.idle:
		b.WriteString(st.Dim("idle ("+totals+")") + "\n")
	case run.ended.IsZero():
		frames := []rune(spinnerFrames)
		frame := frames[int(a.now().UnixMilli()/spinnerInterval.Milliseconds())%len(frames)]
		b.WriteString(st.Accent(string(frame)+" working…") + st.Dim("  "+totals) + "\n")
	case run.failure != "":
		b.WriteString(st.DiffDel(ellipsize(flatten(run.failure)+" ("+totals+")", width-1)) + "\n")
	default:
		b.WriteString(st.Dim("Done ("+totals+")") + "\n")
	}
	return b.String()
}

func (a *Activity) drawItem(it runItem) string {
	var b strings.Builder
	switch it.kind {
	case runTold:
		a.r.transcriptPrompt(&b, ">", strings.TrimSpace(strings.ReplaceAll(it.text, "\r\n", "\n")))
	case runSaid:
		noImages := 0
		md := newMarkdownStream(&b, a.r.styles, a.r.widthFn, a.r.links, &noImages)
		_ = md.Write(TermSafe(it.text))
		_ = md.Flush()
	case runCall:
		c := it.call
		if c.done {
			return a.r.toolEntry("", c.label, c.result, c.outcome, c.took)
		}
		b.WriteString(a.r.styles.Dim("⏺ "+ellipsize(toolHead("", c.label), max(4, a.r.cols()-3))) + "\n")
	}
	return b.String()
}

// endedRuns are the sub-agents that ended last, the latest of them last.
func (a *Activity) endedRuns() []*subRun {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	runs := slices.DeleteFunc(slices.Clone(a.runs), func(r *subRun) bool { return r.ended.IsZero() })
	slices.SortStableFunc(runs, func(x, y *subRun) int { return cmp.Compare(x.ended.UnixNano(), y.ended.UnixNano()) })
	return runs
}
