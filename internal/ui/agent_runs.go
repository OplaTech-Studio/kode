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
// totals. It changes only with both mu and runsMu held.
type subRun struct {
	name    string
	label   string // the parent call's label: "task: Inspect memory usage"
	at      callKey
	started time.Time
	ended   time.Time
	calls   []*subCall
	open    map[callKey]int // running calls, by position in calls
	tokens  int
	final   string
	failure string
	// background marks one that outlives the turn and has no block above the
	// spinner.
	background bool
	items      []runItem
	cutItems   int // items no longer kept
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

func (run *subRun) add(it runItem) {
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
// prompt. One in the background has no block, as nothing waits for it.
func (a *Activity) SubagentStart(parent ToolCall, name, prompt string, background bool) {
	defer a.tellInput() // without mu, as the box may wait for it
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.subs[name] != nil {
		return
	}
	run := &subRun{
		name: name, label: parent.Label, at: callKey{stepKey{parent.Agent, parent.Step}, parent.Index},
		started: a.now(), open: map[callKey]int{}, background: background,
	}
	a.subs[name] = run
	a.runsMu.Lock()
	if i := slices.IndexFunc(a.runs, func(r *subRun) bool { return r.name == name }); i >= 0 {
		// It was resumed: the conversation goes on.
		run.items, run.cutItems = a.runs[i].items, a.runs[i].cutItems
		a.runs = slices.Delete(a.runs, i, i+1)
	}
	run.add(runItem{kind: runTold, text: prompt})
	a.runs = inCallOrder(a.runs, run)
	a.runsMu.Unlock()
	if background {
		return
	}
	a.byParent[run.at] = run
	a.live = inCallOrder(a.live, run)
	a.clearLocked()
	a.drawLocked()
}

// SubagentSaid adds a reply of the sub-agent to its conversation.
func (a *Activity) SubagentSaid(name, text string) { a.addToRun(name, runSaid, text) }

// subagentTold adds what the user said to the sub-agent.
func (a *Activity) subagentTold(name, text string) { a.addToRun(name, runTold, text) }

func (a *Activity) addToRun(name string, kind runItemKind, text string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	if run := a.runLocked(name); run != nil {
		run.add(runItem{kind: kind, text: text})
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

// SubagentEnd records how the sub-agent ended: its answer, or failure saying
// why it has none. Its block stays until the call that ran it is done.
func (a *Activity) SubagentEnd(name, final, failure string) {
	defer a.tellInput()
	a.mu.Lock()
	defer a.mu.Unlock()
	run := a.subs[name]
	if run == nil {
		return
	}
	a.runsMu.Lock()
	run.ended, run.final, run.failure = a.now(), final, failure
	a.runsMu.Unlock()
	if run.background {
		a.endRunLocked(run)
	}
}

func (a *Activity) tellInput() {
	a.mu.Lock()
	changed := a.agentsChanged
	a.mu.Unlock()
	if changed != nil {
		changed()
	}
}

// startRunCallLocked and endRunCallLocked follow a tool call of a sub-agent.
func (a *Activity) startRunCallLocked(run *subRun, key callKey, label string) {
	a.runsMu.Lock()
	call := &subCall{label: label, started: a.now()}
	run.open[key] = len(run.calls)
	run.calls = append(run.calls, call)
	run.add(runItem{kind: runCall, call: call})
	a.runsMu.Unlock()
	a.redrawRunLocked(run)
}

func (a *Activity) endRunCallLocked(run *subRun, key callKey, c ToolCall, result string, isError bool) {
	a.runsMu.Lock()
	if i, ok := run.open[key]; ok {
		delete(run.open, key)
		call := run.calls[i]
		call.label, call.done, call.result = c.Label, true, result
		call.took = a.now().Sub(call.started)
		call.outcome = outcomeOf(c, isError)
	}
	a.runsMu.Unlock()
	a.redrawRunLocked(run)
}

func (a *Activity) redrawRunLocked(run *subRun) {
	if run.background {
		return
	}
	a.clearLocked()
	a.drawLocked()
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
	a.runsMu.Unlock()
	delete(a.subs, run.name)
	if a.byParent[run.at] == run {
		delete(a.byParent, run.at)
	}
	a.live = slices.DeleteFunc(a.live, func(r *subRun) bool { return r == run })
	return a.subEntry(run, a.expanded)
}

// agentRow is a sub-agent in the list under the input box.
type agentRow struct {
	name, title, status string
	running             bool
}

// agentRows lists the sub-agents that run and the latest that ended, in the
// order they started.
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
		case len(run.open) > 0:
			doing = toolHead("", run.calls[len(run.calls)-1].label)
		}
		rows[i].status = doing + " · " + subTotals(run, a.now(), 0)
	}
	return rows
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
		text, more := capLines(it.text)
		a.r.transcriptPrompt(&b, ">", text, more)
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
