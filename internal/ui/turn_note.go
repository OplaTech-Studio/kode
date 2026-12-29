package ui

import "time"

// longWait is how long an agent is at one thing before the board says how long.
const longWait = 10 * time.Second

// turnNote is what kode itself is at. The status line says it under the
// conversation; the board of a team, which hides that, has a line of its own.
type turnNote struct {
	text   string // "" between two turns
	since  time.Time
	failed string // why the last turn broke off
	said   string // the last answer
	ends   int    // how many there were
}

// Answered keeps what kode said at the end of a turn.
func (a *Activity) Answered(text string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	a.turn.said = text
	a.turn.ends++
}

// lastAnswer is the last answer of kode and how many there were.
func (a *Activity) lastAnswer() (text string, n int) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	return a.turn.said, a.turn.ends
}

// noteTurn keeps what kode is at now. anew begins to count the time again.
func (a *Activity) noteTurn(text string, anew bool) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	if anew || a.turn.text == "" {
		a.turn.since = a.now()
	}
	if a.turn.text = text; text != "" {
		a.turn.failed = ""
	}
}

// TurnFailed keeps why a turn broke off, until the next one begins.
func (a *Activity) TurnFailed(why string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	a.turn.failed = oneLine(why)
}

// turnNow is what kode is at and for how long, "" between two turns, or why its
// last turn broke off.
func (a *Activity) turnNow() (text string, took time.Duration, failed string) {
	a.runsMu.Lock()
	defer a.runsMu.Unlock()
	return a.turn.text, a.now().Sub(a.turn.since), a.turn.failed
}
