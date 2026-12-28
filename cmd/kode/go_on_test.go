package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The mail that began a turn begins no other when that turn breaks off, and the team waits.
func TestATurnThatNobodyTypedGoesOnAfterAnError(t *testing.T) {
	t.Parallel()
	a, open, said := &app{}, "one", 0
	g := &goOn{app: a, session: func() string { return open }, ready: make(chan struct{}, 1), retries: []time.Duration{30 * time.Millisecond, 40 * time.Millisecond}, say: func(string) { said++ }}
	overloaded := errors.New("HTTP 500: overloaded")
	g.turnFailed(overloaded) // one of the user, who sees it
	if g.next != "" || said != 0 {
		t.Fatalf("a turn that the user typed is sent again: %+v", g)
	}
	for range g.retries {
		g.mine = true
		if g.turnFailed(overloaded); !a.agentsAtWork() || len(a.staysHere()) != 1 {
			t.Error("the computer or the session may go to sleep while it waits")
		}
		if _, ok := g.Take(); ok {
			t.Error("it does not wait")
		}
		<-g.Ready()
		if line, ok := g.Take(); !ok || !line.fromTeam || !strings.Contains(line.text, "HTTP 500: overloaded") || a.agentsAtWork() || len(a.staysHere()) != 0 {
			t.Fatalf("after the wait: %+v, %v", line, ok)
		}
	}
	g.mine = true
	if g.turnFailed(overloaded); g.next != "" {
		t.Error("it never gives up")
	}
	g.turnEnded()
	g.mine = true
	g.turnFailed(overloaded)
	open = "two" // the user has opened another conversation
	<-g.Ready()
	if _, ok := g.Take(); ok || a.agentsAtWork() {
		t.Error("it goes on in another conversation")
	}
	g.mine = true
	if g.turnFailed(context.Canceled); g.next != "" || a.agentsAtWork() {
		t.Error("it goes on after the user has stopped it")
	}
}
