package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// copyOf is what a screen has that got changes.
type copyOf struct {
	entries []Entry
	status  string
	pos     uint64
}

func (c *copyOf) take(t *testing.T, f *Feed) {
	t.Helper()
	changes, now := f.Since(c.pos)
	for _, ch := range changes {
		switch {
		case ch.Cut != nil:
			c.entries = c.entries[:min(*ch.Cut, len(c.entries))]
		case ch.Entry != nil && ch.At == len(c.entries):
			c.entries = append(c.entries, *ch.Entry)
		case ch.Entry != nil:
			c.entries[ch.At] = *ch.Entry
		default:
			c.status = string(ch.Status)
		}
	}
	c.pos = now
}

// Whoever looks at a feed now and then, and with whatever breaks between, has the same as it.
func TestAFeedCatchesEverybodyUp(t *testing.T) {
	t.Parallel()
	for seed := range uint64(60) {
		r := rand.New(rand.NewPCG(seed, 1))
		f := NewFeed()
		var now []Entry
		screens := make([]copyOf, 5)
		for step := range 400 {
			switch k := r.IntN(10); {
			case k < 5:
				now = append(now, Entry{Kind: EntryText, Text: fmt.Sprint(step)})
			case k < 8 && len(now) > 0:
				i := r.IntN(len(now))
				now[i].Text += "x"
			case len(now) > 0:
				now = now[:r.IntN(len(now))]
				if r.IntN(2) == 0 { // others may come in the same moment
					now = append(now, Entry{Kind: EntryMe, Text: "again"})
				}
			}
			f.Sync(now)
			if r.IntN(20) == 0 {
				f.SetStatus(step)
			}
			for i := range screens {
				if r.IntN(1+i*i*4) == 0 {
					screens[i].take(t, f)
					if !slices.Equal(screens[i].entries, now) {
						t.Fatalf("seed %d, step %d, screen %d has %v, want %v", seed, step, i, screens[i].entries, now)
					}
				}
			}
		}
		before := screens[0].pos
		f.Sync(slices.Clone(now))
		if changes, pos := f.Since(before); len(now) == len(screens[0].entries) && screens[0].pos == pos && len(changes) > 0 {
			t.Errorf("the same again is a change: %v", changes)
		}
	}
}

// A phone that slept while much was taken back and written anew still has the beginning.
func TestWhoMissesMuchLosesNothing(t *testing.T) {
	t.Parallel()
	f := NewFeed()
	first := Entry{Kind: EntryMe, Text: "the beginning"}
	f.Sync([]Entry{first})
	var screen copyOf
	screen.take(t, f)
	for range maxCuts + 1 {
		f.Sync([]Entry{first, {Kind: EntryText, Text: "a draft"}})
		f.Sync([]Entry{first})
	}
	now := []Entry{first, {Kind: EntryText, Text: "the answer"}}
	f.Sync(now)
	if screen.take(t, f); !slices.Equal(screen.entries, now) {
		t.Errorf("the screen has %v, want %v", screen.entries, now)
	}
}

func TestAFeedOfAnotherProcessStartsAnew(t *testing.T) {
	t.Parallel()
	f := NewFeed()
	f.Sync([]Entry{{Kind: EntryMe, Text: "a"}})
	changes, _ := f.Since(99)
	if len(changes) != 2 || changes[0].Cut == nil || *changes[0].Cut != 0 || changes[1].Entry.Text != "a" {
		t.Errorf("changes: %+v", changes)
	}
	f.Sync([]Entry{{Kind: EntryText, Text: strings.Repeat("é", maxEntryText)}})
	if changes, _ = f.Since(0); len(changes[1].Entry.Text) > maxEntryText+100 || !strings.Contains(changes[1].Entry.Text, "KB more, which only the terminal shows") {
		t.Errorf("%d bytes in one entry", len(changes[1].Entry.Text))
	}
}

// Who has the conversation from before keeps it while the process of the session still reads it. A
// question of that process is told at once.
func TestASessionThatBeginsTakesNothingAway(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	before := []Entry{{Kind: EntryMe, Text: "hello"}, {Kind: EntryText, Text: "h"}}
	r.host.Feed.SetAsks(struct{}{})
	has := func() (feed *Feed, ready chan struct{}) {
		feed, ready = NewFeed(), make(chan struct{})
		feed.Sync(before)
		go func() { _ = Watch(t.Context(), r.session(), feed, func() { close(ready) }) }()
		return feed, ready
	}
	first, ready := has()
	select {
	case <-ready:
		t.Error("it is told that the conversation is empty")
	case <-time.After(200 * time.Millisecond):
	}
	r.host.Feed.Sync(append(before, Entry{Kind: EntryMe, Text: "more"}))
	r.host.Feed.Begin()
	<-ready
	if changes, _ := first.Since(2); len(changes) != 2 || changes[0].Entry == nil || changes[1].Asks == nil || changes[0].At != 2 || changes[0].Entry.Text != "more" {
		t.Errorf("then it hears %+v", changes)
	}

	r = newRig(t)
	r.host.Feed.SetAsks(map[string]string{"id": "1"})
	_, ready = has()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Error("the question is not told")
	}
}

// A session is watched over its socket, by several at once, and says when it ends.
func TestASessionIsWatched(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.host.Feed.Sync([]Entry{{Kind: EntryMe, Text: "hello"}, {Kind: EntryText, Text: "h"}})
	r.host.Feed.SetStatus(map[string]string{"state": "working"})
	r.host.Feed.SetBoard(map[string]string{"title": "team"})
	r.host.Feed.Begin()
	type screen struct {
		feed  *Feed
		ready chan struct{}
		ended chan error
	}
	var screens []screen
	for range 2 {
		s := screen{feed: NewFeed(), ready: make(chan struct{}), ended: make(chan error, 1)}
		s.feed.Sync([]Entry{{Kind: EntryMe, Text: "hello"}}) // from before a break
		go func() { s.ended <- Watch(t.Context(), r.session(), s.feed, func() { close(s.ready) }) }()
		<-s.ready
		if changes, _ := s.feed.Since(1); len(changes) != 3 || changes[0].Entry == nil || changes[0].Entry.Text != "h" || string(changes[1].Status) != `{"state":"working"}` || string(changes[2].Board) != `{"title":"team"}` || !r.host.Watched() {
			raw, _ := json.Marshal(changes)
			t.Errorf("at first it hears %s", raw)
		}
		screens = append(screens, s)
	}
	for i := range 50 {
		r.host.Feed.Sync([]Entry{{Kind: EntryMe, Text: "hello"}, {Kind: EntryText, Text: strings.Repeat("h", i+2)}, {Kind: EntryStep, What: "Read", How: "a.go", State: StepRuns}}[:2+i%2])
	}
	for _, s := range screens {
		c := copyOf{}
		for until := time.Now().Add(10 * time.Second); len(c.entries) < 3 || c.entries[1].Text != strings.Repeat("h", 51); {
			if time.Now().After(until) {
				t.Fatalf("it has %+v", c.entries)
			}
			if err := s.feed.Wait(t.Context(), c.pos); err != nil {
				t.Fatal(err)
			}
			c.take(t, s.feed)
		}
	}
	if err := AskToInterrupt(t.Context(), r.session()); err != nil {
		t.Error(err)
	}
	r.want(t, "interrupt")
	if err := AskToSetMode(t.Context(), r.session(), "plan"); err != nil {
		t.Error(err)
	}
	r.want(t, "mode plan")
	r.host.Close()
	for _, s := range screens {
		if err := <-s.ended; !errors.Is(err, ErrLost) && !errors.Is(err, context.Canceled) {
			t.Errorf("at the end: %v", err)
		}
	}
}

// AskQuestion returns only the question that is open now, without opening a watch on the session.
func TestAskQuestionReturnsOnlyWhatIsOpenNow(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	if raw, err := AskQuestion(t.Context(), r.session()); err != nil || string(raw) != "{}" {
		t.Fatalf("before any question: %s, %v", raw, err)
	}
	r.host.Feed.SetAsks(map[string]string{"id": "q1", "digest": "d1"})
	if raw, err := AskQuestion(t.Context(), r.session()); err != nil || string(raw) != `{"digest":"d1","id":"q1"}` {
		t.Errorf("while open: %s, %v", raw, err)
	}
	if r.host.Watched() {
		t.Error("asking once should not leave a watcher behind")
	}
	r.host.Feed.SetAsks(struct{}{})
	if raw, err := AskQuestion(t.Context(), r.session()); err != nil || string(raw) != "{}" {
		t.Errorf("after closing: %s, %v", raw, err)
	}
	r.host.Close()
	if _, err := AskQuestion(t.Context(), r.session()); !errors.Is(err, ErrNotRunning) {
		t.Errorf("after closing the host: %v", err)
	}
}
