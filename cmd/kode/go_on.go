package main

import (
	"fmt"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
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

	mine   bool   // the turn under way is one that nobody typed, or goes on with one
	next   string // what the model is told
	from   string // the conversation of next
	due    time.Time
	failed int // turns in a row that broke off
}

// Ready implements wakeSource.
func (g *goOn) Ready() <-chan struct{} { return g.ready }

// Take implements wakeSource.
func (g *goOn) Take() (sentLine, bool) {
	if g.next == "" || time.Now().Before(g.due) {
		return sentLine{}, false
	}
	text := g.take()
	return sentLine{text: text, fromTeam: true}, text != ""
}

// before puts what is still to be done in front of the prompt of a turn that comes first:
// other mail, or a message of the user.
func (g *goOn) before(prompt string) string {
	if g.next == "" || prompt == "" {
		return prompt
	}
	text := g.take()
	if text == "" {
		return prompt
	}
	g.mine = true
	return text + "\n\n" + prompt
}

// take ends the wait and returns what the model is told, or "" when another conversation
// is open by now.
func (g *goOn) take() string {
	text, here := g.next, g.from == g.session()
	g.next = ""
	g.app.goalWaits.Store(false)
	g.app.goesOn.Store(nil)
	if !here {
		return ""
	}
	return text
}

// drop forgets a turn that was to go on, and reports whether there was one.
func (g *goOn) drop() bool {
	waits := g.next != ""
	if waits {
		g.take()
	}
	g.mine, g.failed = false, 0
	return waits
}

// turnFailed has a turn that nobody typed go on later, unless that mends nothing.
func (g *goOn) turnFailed(err error) {
	mine := g.mine
	g.mine = false
	if endsTheRest(err) {
		g.drop()
		return
	}
	if !mine || g.failed >= len(g.retries) {
		return
	}
	wait := g.retries[g.failed]
	g.failed++
	g.next = ui.ContextBlock("goal_status", "This is from kode, not a message from the user. A turn before this broke off: "+oneLine(scrubSecretsOnly(err.Error()))+
		". See how much of it is done, and go on with what it was about, after what else is asked here.")
	g.from, g.due = g.session(), time.Now().Add(wait)
	status := "goes on at " + g.due.Format("15:04")
	g.app.goesOn.Store(&status)
	g.app.goalWaits.Store(true) // the computer stays awake
	time.AfterFunc(wait, func() {
		select {
		case g.ready <- struct{}{}:
		default:
		}
	})
	g.say(fmt.Sprintf("it goes on in %s, and with your next message at once · /goal stop ends it", plainDuration(wait)))
}
