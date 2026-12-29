package ui

import (
	"testing"
	"time"
)

// An agent that works while kode waits for the user has to be able to ask, more
// than once, and what the user was writing must survive it.
func TestAQuestionTakesThePlaceOfTheWaitingPrompt(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 70, 18)
	line := r.readLine()
	r.waitPrompt(t)
	r.typeKeys(t, "half a mess")
	r.waitText(t, "> half a mess")
	answers := make(chan bool, 2)
	for _, command := range []string{"make first", "make second"} {
		go func() {
			res, err := r.p.ApproveShell(r.ctx, ShellPrompt{AgentName: "fixer", Command: command})
			answers <- err == nil && res.Approved
		}()
	}
	for range 2 {
		r.waitText(t, "Do you want to proceed?")
		r.typeKeys(t, "1")
		var approved bool
		select {
		case approved = <-answers:
		case <-time.After(time.Second):
			// The key came between the question's first frame and its first read.
			r.waitText(t, "came before you could read this")
			r.typeKeys(t, "1")
			approved = <-answers
		}
		if !approved {
			t.Error("the answer did not count")
		}
	}
	r.waitText(t, "> half a mess")
	r.typeKeys(t, "age\r")
	wantLine(t, line, "half a message")
}
