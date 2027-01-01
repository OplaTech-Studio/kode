package main

import (
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/fleet"
)

// wakeRig is a session whose clock a test sets on.
func wakeRig(t *testing.T) (a *app, call func(args string) (said string, refused bool), pass func(time.Duration)) {
	t.Helper()
	var jump atomic.Int64
	a = newMemoryTestApp(t, "")
	if err := os.MkdirAll(a.Workspace.ProjectStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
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

// What waits goes on in the process that opens the conversation next, once, and nowhere else.
func TestAWakeOutlivesItsProcess(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		wake savedWake
		away time.Duration // until the next process
		says string        // "" while it still waits
	}{
		"its time has passed": {savedWake{Why: "the build"}, time.Hour, "The time that you set with wake_me has come. Since then the process of kode was started again"},
		"its time is to come": {savedWake{Why: "the build"}, 0, ""},
		"a line that nobody prints any more": {savedWake{Why: "the server", ID: "bg_1", Pattern: "ready|error"}, 0,
			"bg_1, which you watch with wake_me (ready|error), has ended with the one before. You wait for: the server"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _, pass := wakeRig(t)
			next := func(session string) {
				a.sessionID = func() string { return session }
				a.later.leave() // as the process ends, or is killed
				a.later = newLaterWake(a, a.pace)
				a.later.takeUp(t.Context(), session)
			}
			a.later.begin(t.Context(), &setWake{why: c.wake.Why, session: "one", id: c.wake.ID, pattern: c.wake.Pattern, due: a.pace.now().Add(10 * time.Minute)}, nil)
			pass(c.away)
			if next("another"); a.later.describe() != "" {
				t.Error("another conversation waits for it")
			}
			next("one")
			a.later.takeUp(t.Context(), "one") // before each line
			if !strings.Contains(a.later.describe(), c.wake.Why) || !a.agentsAtWork() {
				t.Fatalf("it waits for %q", a.later.describe())
			}
			if c.says == "" {
				if _, ok := takeWithin(t, a.later, 100*time.Millisecond); ok {
					t.Error("it does not wait for its time")
				}
				pass(time.Hour)
				c.says = "You wait for: the build"
			}
			if line, ok := takeWithin(t, a.later, 10*time.Second); !ok || !strings.Contains(line.text, c.says) {
				t.Errorf("%+v, %v", line, ok)
			}
			if next("one"); a.later.describe() != "" {
				t.Error("it wakes twice")
			}
		})
	}
}

// Who opens the session again finds kode waiting, unless another terminal has it open: then
// that one wakes. What the user ends is over.
func TestASessionThatIsOpenedAgainWaitsOn(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "classic", func(_, last string) (calls, text string) {
		if strings.HasSuffix(last, "wait long") {
			return toolCallJSON(0, wakeToolName, map[string]any{"after_seconds": 600, "reason": "the deployment"}), ""
		}
		return "", "I wait"
	})
	send, out, end := r.open("")
	send("wait long\r")
	waitForPlain(t, out, "I wait")
	_, other, endOther := r.open("latest")
	waitForPlain(t, other, "open in another terminal")
	endOther()
	if strings.Contains(plainOutput(other.String()), "looks again at") {
		t.Error("two terminals wait for the same")
	}
	end()
	waitForPlain(t, out, "kode was to look at something again")

	send, out, end = r.open("latest")
	waitForPlain(t, out, "looks again at ")
	send("/loop stop\r")
	waitForPlain(t, out, "no longer looks again at ")
	end()
	_, out, end = r.open("latest")
	waitForPlain(t, out, "resumed session")
	end()
	if strings.Contains(plainOutput(out.String()), "looks again at") {
		t.Error("it waits although the user has ended that")
	}
}

// /bg takes along what kode waits for, without a question, and it waits there.
func TestBgTakesAWaitAlong(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	s := r.open()
	s.send("WAKE me\r")
	waitForPlain(t, s.out, "looks again at ")
	waitForOutput(t, s.out, "Did: WAKE me")
	s.send("/bg\r")
	s.ends()
	if strings.Contains(s.out.String(), "and move the session?") {
		t.Error("it asks whether to stop the wait")
	}
	r.wait(s.onlyRow().ID, "waiting", func(row fleet.Session) bool {
		return strings.HasPrefix(row.Summary, "looks again at ") && strings.HasSuffix(row.Summary, ": the build") && row.State == fleet.Working
	})
}
