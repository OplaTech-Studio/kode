package main

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// wakeRig is a session whose clock a test sets on.
func wakeRig(t *testing.T) (a *app, call func(args string) (said string, refused bool), pass func(time.Duration)) {
	t.Helper()
	var jump atomic.Int64
	a = newMemoryTestApp(t, "")
	a.sessionID = func() string { return "one" }
	a.pace = &pace{now: func() time.Time { return time.Now().Add(time.Duration(jump.Load())) }}
	a.later = newLaterWake(a, a.pace)
	t.Cleanup(func() { a.later.drop() })
	return a, func(args string) (string, bool) {
		out, err := wakeTool{a}.Execute(t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out.Content, out.IsError
	}, func(d time.Duration) { jump.Add(int64(d)) }
}

func takeWithin(t *testing.T, l *laterWake, d time.Duration) (sentLine, bool) {
	t.Helper()
	select {
	case <-l.Ready():
		return l.Take()
	case <-time.After(d):
		return sentLine{}, false
	}
}

func TestTheModelWakesAtItsTime(t *testing.T) {
	t.Parallel()
	a, call, pass := wakeRig(t)
	said, refused := call(`{"after_seconds":300,"reason":"the build of main"}`)
	if refused || !strings.Contains(said, "in 5m") || a.looksAgain.Load() == nil || !a.agentsAtWork() {
		t.Fatalf("%q, refused %v, status %v", said, refused, a.looksAgain.Load())
	}
	if _, ok := a.later.Take(); ok {
		t.Error("woken at once")
	}
	pass(5 * time.Minute) // as when the computer slept
	line, ok := takeWithin(t, a.later, 10*time.Second)
	if !ok || !line.fromTeam || !strings.Contains(line.text, "You wait for: the build of main") || a.looksAgain.Load() != nil {
		t.Errorf("%+v, %v, status %v", line, ok, a.looksAgain.Load())
	}
	if _, ok := a.later.Take(); ok {
		t.Error("woken twice")
	}
}

func TestAWakeIsReplacedDroppedAndLeftBehind(t *testing.T) {
	t.Parallel()
	a, call, pass := wakeRig(t)
	call(`{"after_seconds":60,"reason":"the first"}`)
	if said, _ := call(`{"after_seconds":120,"reason":"the second"}`); !strings.Contains(said, "dropped: the first") {
		t.Errorf("%q", said)
	}
	pass(time.Hour)
	if line, ok := takeWithin(t, a.later, 10*time.Second); !ok || !strings.Contains(line.text, "the second") {
		t.Errorf("%+v, %v", line, ok)
	}
	call(`{"after_seconds":60,"reason":"nobody wants it"}`)
	if got := a.later.drop(); got != "nobody wants it" || a.later.describe() != "" {
		t.Errorf("dropped %q, left %q", got, a.later.describe())
	}
	call(`{"after_seconds":60,"reason":"of another conversation"}`)
	a.sessionID = func() string { return "two" }
	pass(time.Hour)
	if line, ok := takeWithin(t, a.later, 10*time.Second); ok {
		t.Errorf("another conversation is woken: %+v", line)
	}
}

func TestWhatWakeMeMakesOfACall(t *testing.T) {
	t.Parallel()
	a, call, _ := wakeRig(t)
	for name, c := range map[string]struct {
		args, want string
		refused    bool
	}{
		"too soon":                {`{"after_seconds":5,"reason":"x"}`, "in 1m", false},
		"too late":                {`{"after_seconds":90000,"reason":"x"}`, "in 1h", false},
		"no reason":               {`{"after_seconds":60}`, "a reason", true},
		"no time":                 {`{"reason":"x"}`, "after_seconds", true},
		"a line of nothing":       {`{"after_seconds":60,"reason":"x","pattern":"y"}`, "both id and pattern", true},
		"the end of a command":    {`{"after_seconds":60,"reason":"x","id":"bg_1"}`, "wakes you without them", true},
		"a pattern that is wrong": {`{"after_seconds":60,"reason":"x","id":"bg_1","pattern":"("}`, "cannot be read", true},
		"no such command":         {`{"after_seconds":60,"reason":"x","id":"bg_9","pattern":"y"}`, "no command bg_9", true},
	} {
		if said, refused := call(c.args); refused != c.refused || !strings.Contains(said, c.want) {
			t.Errorf("%s: %q, refused %v", name, said, refused)
		}
	}
	a.pace.same = samePatience + 3
	if said, _ := call(`{"after_seconds":60,"reason":"x"}`); !strings.Contains(said, "in 16m") || !strings.Contains(said, "nothing new") {
		t.Errorf("after turns that saw nothing new: %q", said)
	}
}

// In a session: the model starts a command, asks to be woken by a line of it, and the turn
// that begins has the line. Ctrl+C ends a wait.
func TestALineOfACommandWakesTheSession(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "classic", func(_, last string) (calls, text string) {
		switch {
		case strings.HasSuffix(last, "wait long"):
			return toolCallJSON(0, wakeToolName, map[string]any{"after_seconds": 600, "reason": "the deployment"}), ""
		case strings.Contains(last, "You wait for: "):
			return "", "it is up"
		case strings.Contains(last, "You are woken at"):
			return "", "I wait"
		}
		return "", ""
	})
	send, out, end := r.open("")
	send("wait long\r")
	waitForPlain(t, out, "I wait")
	waitForPlain(t, out, "looks again at ")
	send("/loop\r")
	waitForPlain(t, out, "the deployment · /loop stop or ctrl+c ends that")
	send("\x03")
	waitForPlain(t, out, "no longer looks by itself: the deployment")
	end()
}
