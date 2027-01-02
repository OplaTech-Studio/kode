package ui

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	// subCompactCalls is how many of its latest tool calls a running
	// sub-agent's block shows until ctrl+o expands it.
	subCompactCalls = 3
	// subFinalMaxLines caps the answer ctrl+o prints for each sub-agent.
	subFinalMaxLines = 40
	defaultTermRows  = 24
)

// blockRowsLocked lays out the running sub-agents' blocks above a spinner
// zone of zoneRows rows: each block is its call, its latest tool calls and a
// totals row. Blocks lose tool rows, then whole blocks go, until they fit
// the terminal with a row to spare.
func (a *Activity) blockRowsLocked(cols, zoneRows int, now time.Time) []string {
	if len(a.live) == 0 {
		return nil
	}
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	rows := defaultTermRows
	if a.height != nil {
		if h := a.height(); h > 0 {
			rows = h
		}
	}
	avail := rows - zoneRows - 1
	k := subCompactCalls
	if a.expanded {
		k = 0
		for _, run := range a.live {
			k = max(k, len(run.calls))
		}
	}
	height := func(k int) int {
		n := 0
		for _, run := range a.live {
			n += 2 + min(k, len(run.calls))
		}
		return n
	}
	for k > 0 && height(k) > avail {
		k--
	}
	shown := a.live
	if height(0) > avail {
		shown = a.live[:max(0, min(len(a.live), (avail-1)/2))]
	}
	var out []string
	for _, run := range shown {
		out = append(out, a.blockLocked(run, k, cols, now)...)
	}
	if n := len(a.live) - len(shown); n > 0 {
		out = append(out, a.r.styles.Dim(ellipsize(fmt.Sprintf("+%d more %s running", n, textutil.Plural(n, "sub-agent", "sub-agents")), cols-1)))
	}
	return out
}

// blockLocked draws one running sub-agent: its call after the spinner, its
// last k tool calls and a dim totals row.
func (a *Activity) blockLocked(run *subRun, k, cols int, now time.Time) []string {
	frames := []rune(spinnerFrames)
	width := cols - 1
	head := string(frames[a.frame%len(frames)]) + " " + ellipsize(toolHead("", run.label), max(4, width-2))
	out := []string{a.r.styles.Accent(head)}
	shown := run.calls[len(run.calls)-min(k, len(run.calls)):]
	for i, c := range shown {
		pfx := toolResultPad
		if i == 0 {
			pfx = toolResultIndent
		}
		text := ellipsize(toolHead("", c.label), max(4, width-toolResultCols))
		if c.outcome != toolOK {
			text = c.outcome.of(a.r.styles)(text)
		} else {
			text = a.r.styles.Plain(text)
		}
		out = append(out, a.r.styles.Dim(pfx)+text)
	}
	hidden := 0
	if len(shown) > 0 {
		hidden = len(run.calls) - len(shown)
	}
	totals := subTotals(run, now, hidden)
	pfx := toolResultPad
	if len(shown) == 0 {
		pfx = toolResultIndent
	}
	out = append(out, a.r.styles.Dim(pfx+ellipsize(totals, max(4, width-toolResultCols))))
	return out
}

// subTotals is "8 tool uses · 31.2k tokens · 1m 4s", or "+5 more tool uses
// · …" when hidden calls are not listed above it; the tokens are left out
// while unknown. A running sub-agent is timed up to now, and one that waits
// until it last did something.
func subTotals(run *subRun, now time.Time, hidden int) string {
	uses := countOf(len(run.calls), "tool use", "tool uses")
	if hidden > 0 {
		uses = "+" + countOf(hidden, "more tool use", "more tool uses")
	}
	parts := []string{uses}
	if run.tokens > 0 {
		parts = append(parts, formatTokens(run.tokens)+" tokens")
	}
	parts = append(parts, formatDuration(run.until(now).Sub(run.started)))
	return strings.Join(parts, " · ")
}

// until is when run ended or came to rest, and now while it works.
func (run *subRun) until(now time.Time) time.Time {
	switch {
	case !run.ended.IsZero():
		return run.ended
	case run.idle:
		return run.moved
	}
	return now
}

// formatTokens renders 850 as "850" and 31234 as "31.2k".
func formatTokens(n int) string {
	if n < 1000 {
		return fmt.Sprint(n)
	}
	if n < 1_000_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
}

// formatDuration renders a duration as Claude Code does: "23s", "1m 4s".
func formatDuration(d time.Duration) string {
	secs := max(0, int(d.Seconds()))
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm %ds", secs/60, secs%60)
}

// subEntry is the done entry of an ended sub-agent: its call and "Done
// (totals)", or why it failed. Expanded, every tool call it made and its
// answer come between them.
func (a *Activity) subEntry(run *subRun, expanded bool) string {
	width := a.r.cols() - 1
	styles := a.r.styles
	failed := run.failure != ""
	mark := styles.DiffAdd("⏺")
	if failed {
		mark = styles.DiffDel("⏺")
	}
	var b strings.Builder
	b.WriteString(mark + " " + a.r.styledHead(ellipsize(toolHead("", run.label), max(4, width-2))) + "\n")
	rows := 0
	row := func(text string) {
		pfx := toolResultPad
		if rows == 0 {
			pfx = toolResultIndent
		}
		rows++
		b.WriteString(styles.Dim(pfx) + text + "\n")
	}
	if expanded {
		for _, c := range run.calls {
			text := ellipsize(toolHead("", c.label), max(4, width-toolResultCols))
			if c.outcome != toolOK {
				row(c.outcome.of(styles)(text))
				continue
			}
			row(styles.Plain(text))
		}
	}
	totals := subTotals(run, run.ended, 0)
	if failed {
		row(styles.DiffDel(ellipsize(flatten(run.failure)+" ("+totals+")", max(4, width-toolResultCols))))
	} else {
		row(styles.Dim(ellipsize("Done ("+totals+")", max(4, width-toolResultCols))))
	}
	if expanded && strings.TrimSpace(run.final) != "" {
		lines := strings.Split(strings.TrimSpace(TermSafe(run.final)), "\n")
		more := len(lines) - subFinalMaxLines
		if more > 0 {
			lines = lines[:subFinalMaxLines]
		}
		for _, ln := range lines {
			for _, w := range wrapPlainLine(ln, max(8, width-toolResultCols), 0) {
				row(styles.Plain(w))
			}
		}
		if more > 0 {
			row(styles.Dim(fmt.Sprintf("… %d more lines", more)))
		}
	}
	return b.String()
}

// noDetails is what ctrl+o says when there is nothing to show.
const noDetails = "no thinking and no sub-agent in this session yet"

// detailsText is what ctrl+o shows when no sub-agent runs: what the model thought and
// what was folded, the latest first, and every call and the answer of the sub-agents
// that ended last. It is empty when there is nothing.
func (a *Activity) detailsText() string {
	runs := a.endedRuns()
	a.runsMu.Lock()
	thoughts := slices.Clone(a.thoughts)
	if a.thinking != "" {
		thoughts = append(thoughts, passage{"thinking, as far as it has come", a.thinking})
	}
	a.runsMu.Unlock()
	var b strings.Builder
	for _, p := range slices.Backward(thoughts) {
		b.WriteString(p.rows(a.r))
	}
	for _, run := range runs {
		b.WriteString(a.subEntry(run, true))
	}
	return b.String()
}

// printOnce is text, or a note when the key that asks for it was pressed again
// and it is what was printed last in this turn.
func (a *Activity) printOnce(text string) (print, note string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	if a.printed == text {
		return "", "nothing new since it was shown above"
	}
	a.printed = text
	return text, ""
}

// toggleDetails answers ctrl+o where kode owns the output (fullscreen, or
// during a turn): with sub-agents running it switches their blocks between
// their latest tool calls and all of them; otherwise it shows the details of what
// has ended. In fullscreen, paged, those are returned as a page, which leaves
// nothing behind in the conversation; else they are printed. Without any there is a note.
// It takes the output lock, so callers that hold the input run it on a
// goroutine of its own.
func (a *Activity) toggleDetails(paged bool) (page, note string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.live) > 0 {
		a.clearLocked()
		a.expanded = !a.expanded
		a.drawLocked()
		return "", ""
	}
	text := a.detailsText()
	if text == "" {
		return "", noDetails
	}
	if paged {
		return "\n" + text, ""
	}
	if text, note = a.printOnce(text); note != "" {
		return "", note
	}
	a.clearLocked()
	markBlock(a.r.statusOut(), false)
	if a.afterEntry {
		text = "\n" + text
	}
	a.afterEntry = false
	_, _ = io.WriteString(a.r.out, text)
	a.drawLocked()
	return "", ""
}
