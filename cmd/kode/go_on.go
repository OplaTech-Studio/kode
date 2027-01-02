package main

import (
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// waitsUntil notes when kode goes on by itself: the computer stays awake until then, and who
// looks at the session sees it.
func (a *app) waitsUntil(due time.Time) {
	status := "goes on at " + due.Format("15:04")
	a.goesOn.Store(&status)
	a.background.teamsChanged("")
}

const goOnDropped = "what broke off does not go on by itself"

// goOn is the wakeSource of a turn that broke off in the middle of its work, or although
// nobody had typed it: the mail of a team or a result from the background had begun it, and
// begins no other. Without this a team stood still from the first error of its lead's
// provider until the user came, and so did a task of hours that they had left to kode.
// A /goal does the same for itself.
type goOn struct {
	app     *app
	session func() string // the conversation that is open
	ready   chan struct{}
	retries []time.Duration
	say     func(what string, err error, due time.Time) // see goesOnAt

	mine   bool   // the turn under way is one that goes on by itself when it breaks off
	next   string // what the model is told
	held   bool   // with the next message of the user, as another process has left it
	from   string // the conversation of next
	due    time.Time
	failed int // turns in a row that broke off
}

// Ready implements wakeSource.
func (g *goOn) Ready() <-chan struct{} { return g.ready }

// Take implements wakeSource.
func (g *goOn) Take() (sentLine, bool) {
	if g.next == "" || g.held || time.Now().Before(g.due) {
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
	g.next, g.held = "", false
	g.app.goesOn.Store(nil)
	if !here {
		return "" // it stays for who opens that one again
	}
	g.app.forgetKept(keptTurn, g.from)
	return text
}

// begin has a turn about text begin in the conversation id after wait, and keeps that until it does.
func (g *goOn) begin(id, text string, wait time.Duration) {
	g.next, g.from, g.held = ui.ContextBlock("goal_status", "This is from kode, not a message from the user. "+text), id, false
	g.app.keep(keptTurn, id, g.next)
	g.due, _ = wakeAfter(wait, g.wake)
	g.app.waitsUntil(g.due)
}

func (g *goOn) wake() {
	select {
	case g.ready <- struct{}{}:
	default:
	}
}

// takeUp goes on with a turn of the conversation id that was to go on when its process ended:
// at once when it is alone, and else with the next message of the user.
func (g *goOn) takeUp(id string, alone bool) {
	var text string
	if g.next != "" && g.from == id || !g.app.kept(keptTurn, id, &text) || text == "" {
		return
	}
	g.next, g.from, g.held, g.due = text, id, !alone, time.Now()
	if alone {
		g.app.waitsUntil(g.due)
		g.wake()
	}
}

// drop forgets a turn that was to go on, and reports whether there was one.
func (g *goOn) drop() bool {
	waits := g.next != ""
	if waits {
		g.take()
		g.app.background.teamsChanged("")
	}
	g.mine, g.failed = false, 0
	return waits
}

// turnFailed has a turn that is mine go on later, unless the user or a limit has ended it.
func (g *goOn) turnFailed(err error) {
	mine := g.mine
	g.mine = false
	if endsTheRest(err) {
		g.drop()
		return
	}
	if !mine {
		return
	}
	wait := llm.NextTry(g.retries, g.failed, err)
	g.failed++
	g.begin(g.session(), "A turn before this broke off: "+oneLine(scrubSecretsOnly(err.Error()))+
		". See how much of it is done, and go on with what it was about, after what else is asked here.", wait)
	g.app.diary.waits(wait, err)
	g.say("it", err, g.due)
}

// goesOnAt says when what broke off with err goes on by itself: at a time, as the line stays. In
// the terminal the error stands above it. Who watches elsewhere sees the error where it happened, and
// the time in the state of the session, which is gone once it is over.
func (g *goalLoop) goesOnAt(what string, err error, due time.Time) {
	line := what + " goes on at " + due.Format("15:04") + ", and with your next message at once; it tries until that works, at least once an hour · /goal stop ends that, also without a goal"
	g.say(line)
	if g.tell != nil {
		g.tell(ui.FormatError(oneLine(scrubSecretsOnly(err.Error()))), notePaused)
	}
}
