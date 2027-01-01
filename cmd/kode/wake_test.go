package main

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeWake is a wakeSource that a test puts lines in.
type fakeWake struct {
	ready chan struct{}
	mu    sync.Mutex
	lines []string
}

func newFakeWake() *fakeWake { return &fakeWake{ready: make(chan struct{}, 1)} }

func (f *fakeWake) Ready() <-chan struct{} { return f.ready }

func (f *fakeWake) Take() (sentLine, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.lines) == 0 {
		return sentLine{}, false
	}
	line := sentLine{text: f.lines[0]}
	f.lines = f.lines[1:]
	return line, true
}

// give adds lines and tells about them once, however many they are.
func (f *fakeWake) give(lines ...string) {
	f.mu.Lock()
	f.lines = append(f.lines, lines...)
	f.mu.Unlock()
	select {
	case f.ready <- struct{}{}:
	default:
	}
}

func wantAsked(t *testing.T, srv *loopServer, want ...string) {
	t.Helper()
	got := srv.requests()
	if !slices.EqualFunc(got, want, strings.HasSuffix) {
		t.Errorf("the model was sent %q, want %q", got, want)
	}
	if srv.overlapped {
		t.Error("two turns ran at once")
	}
}

func openWokenSession(t *testing.T, srv *loopServer, tui string, sources ...wakeSource) (send func(string), out *lockedTestBuf, end func()) {
	t.Helper()
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: "+tui+"\n")
	return openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, WakeSources: sources})
}

func TestSourcesWakeTheWaitingPrompt(t *testing.T) {
	t.Parallel()
	for _, tui := range []string{"classic", "fullscreen"} {
		t.Run(tui, func(t *testing.T) {
			t.Parallel()
			srv := newLoopServer(t, 0)
			replies, mail := newFakeWake(), newFakeWake()
			send, out, end := openWokenSession(t, srv, tui, replies, mail)
			send("first\r")
			waitForOutput(t, out, "answer 1")
			send("half a mess")
			mail.give("from the mail", "and more of it")
			waitForOutput(t, out, "answer 3")
			mail.give() // a value without a line starts nothing
			replies.give("a reply")
			waitForOutput(t, out, "answer 4")
			send("age\r")
			waitForOutput(t, out, "answer 5")
			end()
			wantAsked(t, srv, "first", "from the mail", "and more of it", "a reply", "half a message")
		})
	}
}

// Lines that wait since before the session opened, or came during a turn, are
// read after what the user typed.
func TestWhatTheUserTypedGoesBeforeTheSources(t *testing.T) {
	t.Parallel()
	srv := newLoopServer(t, time.Second)
	early := newFakeWake()
	early.give("waited")
	send, out, end := openWokenSession(t, srv, "fullscreen", early)
	waitForOutput(t, out, "waited")
	early.give("came late")
	send("typed meanwhile\r")
	waitForOutput(t, out, "queued: typed meanwhile")
	for _, answer := range []string{"answer 1", "answer 2", "answer 3"} {
		waitForOutput(t, out, answer) // each has the time of a turn
	}
	end()
	wantAsked(t, srv, "waited", "typed meanwhile", "came late")
}

// countedWake counts how often the prompt asks a source.
type countedWake struct {
	wakeSource
	takes atomic.Int32
}

func (c *countedWake) Take() (sentLine, bool) {
	c.takes.Add(1)
	return c.wakeSource.Take()
}

// A source that says "not yet" and tells again later is asked then, and not all the time until then.
func TestASourceThatIsNotReadyYetIsAskedAgain(t *testing.T) {
	t.Parallel()
	srv := newLoopServer(t, 0)
	news := []string{"a server has died again"}
	p := &pace{now: time.Now, same: samePatience}
	p.last = time.Now().Add(2*time.Second - p.gap())
	ended := newBackgroundWake(func() (got []string) { got, news = news, nil; return got }, p)
	src := &countedWake{wakeSource: ended}
	ended.changed()
	_, out, end := openWokenSession(t, srv, "fullscreen", src)
	waitForOutput(t, out, "answer 1")
	end()
	if got, n := srv.requests(), src.takes.Load(); len(got) != 1 || n < 2 || n > 5 {
		t.Errorf("the prompt asked %d times, and the model was sent %q", n, got)
	}
}

func TestASourceAndALoopShareThePrompt(t *testing.T) {
	t.Parallel()
	srv := newLoopServer(t, 0)
	mail := newFakeWake()
	send, out, end := openWokenSession(t, srv, "classic", mail)
	send("/loop 1s x2 check\r")
	waitForOutput(t, out, "loop 1/2, next ")
	mail.give("news")
	waitForOutput(t, out, "loop finished after 2 of 2 runs")
	mail.give("late news")
	waitForOutput(t, out, "answer 4")
	end()
	wantAsked(t, srv, "check", "news", "check", "late news")
}
