package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// StopHelp says how the user stops what runs. In the classic view nothing reads the keys during a turn, so
// only the one that the terminal knows itself does it.
func (a *Activity) StopHelp() string {
	if a.r.screen() == nil {
		return "ctrl+c to stop"
	}
	return "esc to stop"
}

// waitHelp is all that the user can do while the provider does not answer. In the classic view a command
// waits for the end of the turn, so it is no help there.
func (a *Activity) waitHelp() string {
	if a.r.screen() == nil {
		return a.StopHelp()
	}
	return a.StopHelp() + " · /model for another model"
}

// AskAgain is a request to the model that failed and is sent again.
type AskAgain struct {
	Why    string        // what went wrong, in words
	In     time.Duration // until the next try
	Left   time.Duration // about how long it goes on if no try works, 0 for as long as it takes
	GoesOn bool          // the work does so later by itself when no try works
}

// askAgain is an AskAgain on the status line, which counts down to its times.
type askAgain struct {
	AskAgain
	next, end time.Time
}

// AskAgain shows on the status line why the model has to be asked again and when, and
// under it when kode gives up and what can be done until then.
func (a *Activity) AskAgain(w AskAgain) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.phase == phaseIdle {
		return
	}
	now := a.now()
	a.detail, a.again = w.Why, &askAgain{AskAgain: w, next: now.Add(w.In), end: now.Add(w.Left)}
	a.noteTurn(w.Why, false)
}

// AnsweredAgain takes the line of AskAgain away, where nothing else has done so: the work goes on with
// what it did before.
func (a *Activity) AnsweredAgain() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.againLocked() == nil {
		return
	}
	a.detail, a.again = "", nil
	does := "thinking"
	for _, call := range a.running {
		does = call.label
	}
	a.noteTurn(does, false)
}

// againLocked is the wait that the status line is about, nil when it has gone on to
// something else.
func (a *Activity) againLocked() *askAgain {
	if a.again == nil || a.detail != a.again.Why || a.phase != phaseThinking && a.phase != phaseTools {
		return nil
	}
	return a.again
}

// line is what went wrong and when the next try comes, in cols columns. Where there is no room for
// both, later is the second.
func (w *askAgain) line(now time.Time, cols int) (line, later string) {
	again := "kode tries again now"
	if left := w.next.Sub(now); left > 0 {
		again = "kode tries again in " + formatElapsed(left+time.Second-1)
	}
	if line = w.Why + " · " + again; visibleWidth(line) > cols {
		return w.Why, again
	}
	return line, ""
}

// rows are when kode gives up, or pauses, and what helps, on as many rows of cols columns as it takes.
// later comes before that.
func (w *askAgain) rows(now time.Time, later, help string, cols int, dim func(string) string) []string {
	then := "gives up in " + roughly(w.end.Sub(now))
	switch {
	case w.Left == 0:
		then = ""
	case w.GoesOn:
		then = "pauses in " + roughly(w.end.Sub(now)) + ", then goes on by itself"
	}
	if later != "" {
		then = strings.TrimSuffix(later+" · "+then, " · ")
	}
	return waitRows(then, help, cols, dim)
}

// waitRows are the rows under a status line about a wait: what comes, and behind it, or on a row of
// their own where there is no room, all the keys that help.
func waitRows(then, help string, cols int, dim func(string) string) []string {
	width := max(8, cols-3)
	rows := wrapParts(strings.TrimPrefix(then+" · "+help, " · "), width)
	if then != "" && len(rows) > 1 {
		rows = append(wrapParts(then, width), wrapParts(help, width)...)
	}
	for i, row := range rows {
		rows[i] = "  " + dim(row)
	}
	return rows
}

// roughly is d in words for a time that nobody can know exactly.
func roughly(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		minutes := int((d + 30*time.Second) / time.Minute)
		return fmt.Sprintf("about %d %s", minutes, textutil.Plural(minutes, "minute", "minutes"))
	}
	hours := int((d + 30*time.Minute) / time.Hour)
	return fmt.Sprintf("about %d %s", hours, textutil.Plural(hours, "hour", "hours"))
}

// wrapParts breaks a line of parts with " · " between them where a part ends, and one
// that is wider than w at its words.
func wrapParts(line string, w int) []string {
	var rows []string
	for part := range strings.SplitSeq(line, " · ") {
		if n := len(rows); n > 0 && visibleWidth(rows[n-1]+" · "+part) <= w {
			rows[n-1] += " · " + part
			continue
		}
		rows = append(rows, wrapPlainLine(part, w, 0)...)
	}
	return rows
}
