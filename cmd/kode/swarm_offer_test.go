package main

import (
	"strings"
	"testing"
)

// The model cannot start a team, so a message that speaks of a swarm is offered one.
func TestAMessageThatSpeaksOfASwarmIsOfferedATeam(t *testing.T) {
	t.Parallel()
	const offer, message = "Start a team for this?", "can you use a swarm to look at this"
	r := newSwarmRig(t, "classic", func(_, _ string) (calls, text string) { return "", "" })

	send, out, end := r.open("")
	send("docker swarm is not meant\r")
	r.model.wait(t, "lead", 1)
	send(message + "\r")
	waitForPlain(t, out, offer)
	send("\r")
	if got := r.model.wait(t, "lead", 2)[1].last; !strings.Contains(got, message) || !strings.Contains(got, "team_") {
		t.Errorf("the lead is asked %q, want the message as the goal", got)
	}
	send("/swarm stop\r")
	waitForPlain(t, out, "the team has ended")
	end()
	if n := strings.Count(plainOutput(out.String()), offer); n != 1 {
		t.Errorf("a team was offered %d times, want once", n)
	}

	send, out, end = r.open("")
	send(message + "\r")
	waitForPlain(t, out, offer)
	asked := len(r.model.requests("lead"))
	send("\x1b[B\r")
	r.model.wait(t, "lead", asked+1)
	seen := strings.Count(plainOutput(out.String()), offer)
	send("and a swarm of bees\r")
	r.model.wait(t, "lead", asked+2)
	if n := strings.Count(plainOutput(out.String()), offer); n != seen {
		t.Error("a no does not hold for the session")
	}
	end()
}
