package main

import (
	"fmt"
	"time"
)

// goOn is the wakeSource of a turn that broke off although nobody had typed it: the mail
// of a team or a result from the background had begun it, and begins no other. Without
// this a team stood still from the first error of its lead's provider until the user came.
// A /goal does the same for itself.
type goOn struct {
	app     *app
	session func() string // the conversation that is open
	ready   chan struct{}
	retries []time.Duration
	say     func(string)

	mine   bool // the turn under way is one that nobody typed
	next   string
	from   string // the conversation of next
	due    time.Time
	failed int
	status *string // what the footer says while it waits
}

// Ready implements wakeSource.
func (g *goOn) Ready() <-chan struct{} { return g.ready }

// Take implements wakeSource.
func (g *goOn) Take() (sentLine, bool) {
	if g.next == "" || time.Now().Before(g.due) {
		return sentLine{}, false
	}
	text, here := g.next, g.from == g.session()
	g.rest()
	return sentLine{text: text, fromTeam: true}, here
}

// rest ends the wait.
func (g *goOn) rest() {
	g.next = ""
	g.app.goalWaits.Store(false)
	if g.status != nil {
		g.app.loopStatus.CompareAndSwap(g.status, nil)
	}
}

// turnEnded notes that a turn worked.
func (g *goOn) turnEnded() {
	if g.next != "" {
		g.rest()
	}
	g.mine, g.failed = false, 0
}

// turnFailed has a turn that nobody typed go on later, unless that mends nothing.
func (g *goOn) turnFailed(err error) {
	mine := g.mine
	g.mine = false
	if endsTheRest(err) {
		g.turnEnded()
		return
	}
	if !mine || g.failed >= len(g.retries) {
		return
	}
	wait := g.retries[g.failed]
	g.failed++
	g.next = "This is from kode, not a message from the user. The last turn broke off: " + oneLine(scrubSecretsOnly(err.Error())) +
		". See how much of it is done, and go on with what it was about."
	g.from, g.due = g.session(), time.Now().Add(wait)
	status := "goes on at " + g.due.Format("15:04")
	if g.status = &status; !g.app.loopStatus.CompareAndSwap(nil, g.status) {
		g.status = nil
	}
	g.app.goalWaits.Store(true) // the computer stays awake
	time.AfterFunc(wait, func() {
		select {
		case g.ready <- struct{}{}:
		default:
		}
	})
	g.say(fmt.Sprintf("it goes on in %s, and with your next message at once", wait))
}
