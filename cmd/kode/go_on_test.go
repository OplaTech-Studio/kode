package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// The mail that began a turn begins no other when that turn breaks off, and the team waits.
func TestATurnThatNobodyTypedGoesOnAfterAnError(t *testing.T) {
	t.Parallel()
	a, open, said := &app{}, "one", 0
	g := &goOn{app: a, session: func() string { return open }, ready: make(chan struct{}, 1), retries: []time.Duration{30 * time.Millisecond, 40 * time.Millisecond}, say: func(string) { said++ }}
	overloaded := errors.New("HTTP 500: overloaded")
	broken := func(err error) {
		g.mine = true
		g.turnFailed(err)
	}
	waits := func() bool { return a.agentsAtWork() && len(a.staysHere()) == 1 }

	g.turnFailed(overloaded) // one of the user, who sees it
	if g.next != "" || said != 0 || waits() {
		t.Fatalf("a turn that the user typed is sent again: %+v", g)
	}
	for range g.retries {
		if broken(overloaded); !waits() || a.loopStatus.Load() != nil {
			t.Error("the computer or the session may go to sleep while it waits, or no /goal may begin")
		}
		if _, ok := g.Take(); ok {
			t.Error("it does not wait")
		}
		<-g.Ready()
		line, ok := g.Take()
		if !ok || !line.fromTeam || !strings.Contains(line.text, "HTTP 500: overloaded") || ui.TypedText(line.text) != "" || a.agentsAtWork() || len(a.staysHere()) != 0 {
			t.Fatalf("after the wait: %+v, %v", line, ok)
		}
	}
	if broken(overloaded); g.next != "" {
		t.Error("it never gives up")
	}

	// What comes first takes it along, and goes on with it when that breaks off as well.
	g.drop()
	broken(overloaded)
	if text := g.before("what is this?"); !strings.HasSuffix(text, "\n\nwhat is this?") || !strings.Contains(text, "HTTP 500: overloaded") || !g.mine || waits() {
		t.Errorf("the message of the user goes without it: %q", text)
	}
	if text := g.before("and this?"); text != "and this?" {
		t.Errorf("told twice: %q", text)
	}

	g.drop()
	broken(overloaded)
	open = "two" // the user has opened another conversation
	if text := g.before("hello"); text != "hello" || waits() {
		t.Errorf("it goes on in another conversation: %q", text)
	}
	for _, end := range []error{context.Canceled, errTimeLimit} {
		if broken(end); g.next != "" || waits() {
			t.Errorf("it goes on after %v", end)
		}
	}
	broken(overloaded)
	if !g.drop() || g.drop() || waits() {
		t.Error("the user cannot end it")
	}
}
