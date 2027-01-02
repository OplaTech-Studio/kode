package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// WaitHelp is what the user can do while the provider does not answer.
const WaitHelp = "esc to stop · /model to choose another model"

// AskAgain is a request to the model that failed and is sent again.
type AskAgain struct {
	Why           string // what went wrong, in words
	Attempt, Most int    // of the coming try; both 0 where they are not counted
	In            time.Duration
	Left          time.Duration // about how long it goes on if no try works, 0 for as long as it takes
	Help          string        // what the user can do now
	GoesOn        bool          // the work does so later by itself when no try works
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

// line is what went wrong and when the next try comes.
func (w *askAgain) line(now time.Time) string {
	try := "the next try"
	if w.Most > 0 {
		try = fmt.Sprintf("try %d of %d", w.Attempt, w.Most)
	}
	if left := w.next.Sub(now); left > 0 {
		return fmt.Sprintf("%s · %s in %s", w.Why, try, formatElapsed(left+time.Second-1))
	}
	return w.Why + " · " + try + " now"
}

// rows are when kode gives up, or pauses, and what helps, on as many rows of cols columns as it takes.
func (w *askAgain) rows(now time.Time, cols int, dim func(string) string) []string {
	then := "gives up in " + roughly(w.end.Sub(now)) + " · "
	switch {
	case w.Left == 0:
		then = ""
	case w.GoesOn:
		then = "pauses in " + roughly(w.end.Sub(now)) + " and goes on later by itself · "
	}
	return waitRows(then+w.Help, cols, dim)
}

// waitRows are the rows under a status line about a wait.
func waitRows(text string, cols int, dim func(string) string) []string {
	rows := wrapParts(text, max(8, cols-3))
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
