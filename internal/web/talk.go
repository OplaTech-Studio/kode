package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// talkEvery is the least time between two events about a conversation: what is written
	// faster arrives in larger pieces.
	talkEvery = 60 * time.Millisecond
	// lingers is how long a conversation is followed after the last page has left it, for one
	// that comes back at once.
	lingers = 30 * time.Second
	// entriesAtOnce bounds the entries of one event, so that a long conversation begins to show
	// before all of it has come.
	entriesAtOnce = 400
)

// talk is a conversation that at least one page shows.
type talk struct {
	id     string
	feed   *fleet.Feed
	name   string // tells the numbers of this feed from those of another one
	pages  int
	stop   context.CancelFunc
	leaves *time.Timer

	mu    sync.Mutex // guards what follows
	marks *ui.Pages
	made  map[int]madeText
}

// madeText is a text of the model as blocks, each of them encoded.
type madeText struct {
	text   string
	more   bool
	blocks []json.RawMessage
}

// blocks returns those of entry i. more says that the model still writes it.
func (t *talk) blocks(i int, text string, more bool) []json.RawMessage {
	t.mu.Lock()
	defer t.mu.Unlock()
	if made, ok := t.made[i]; ok && made.text == text && made.more == more {
		return made.blocks
	}
	made := madeText{text: text, more: more}
	for _, b := range t.marks.Blocks(text, more) {
		raw, err := json.Marshal(b)
		if err != nil {
			raw = []byte(`{"k":"p"}`) // numbers that JSON does not have
		}
		made.blocks = append(made.blocks, raw)
	}
	t.made[i] = made
	return made.blocks
}

// openTalk returns the conversation of session id, followed from now on until closeTalk.
func (s *Server) openTalk(id string) (*talk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.talks[id]; t != nil {
		if t.leaves != nil {
			t.leaves.Stop()
			t.leaves = nil
		}
		t.pages++
		return t, nil
	}
	if s.life == nil {
		return nil, context.Canceled
	}
	ctx, stop := context.WithCancel(s.life)
	t := &talk{id: id, feed: fleet.NewFeed(), name: randomText()[:8], pages: 1, stop: stop, marks: ui.NewPages(), made: map[int]madeText{}}
	s.talks[id] = t
	go func() {
		defer crash.Recover()
		s.opts.Sessions.Follow(ctx, id, t.feed)
	}()
	return t, nil
}

func (s *Server) closeTalk(t *talk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.pages--; t.pages > 0 {
		return
	}
	t.leaves = time.AfterFunc(lingers, func() {
		defer crash.Recover()
		s.mu.Lock()
		defer s.mu.Unlock()
		if t.pages == 0 && s.talks[t.id] == t {
			t.stop()
			delete(s.talks, t.id)
		}
	})
}

// talkEvent is what is new in a conversation. Applied to what a page had at the event before,
// or to anything older, it gives what the conversation is now.
type talkEvent struct {
	Session string          `json:"session"`
	Cut     *int            `json:"cut,omitempty"`
	Set     []setEntry      `json:"set,omitempty"`
	Status  json.RawMessage `json:"status,omitempty"`
	Asks    json.RawMessage `json:"asks,omitempty"` // a ui.PageQuestion, {} for none
	More    bool            `json:"more,omitempty"` // another event with the rest comes at once
}

// setEntry puts an entry in the place at. Of a text only the blocks from From on are sent when
// the page has those before.
type setEntry struct {
	At     int               `json:"i"`
	Kind   string            `json:"kind"`
	Text   string            `json:"text,omitempty"`
	What   string            `json:"what,omitempty"`
	How    string            `json:"how,omitempty"`
	State  string            `json:"state,omitempty"`
	Images int               `json:"images,omitempty"`
	From   int               `json:"from,omitempty"`
	Blocks []json.RawMessage `json:"blocks,omitempty"`
}

// showing is what one page has of a conversation.
type showing struct {
	t   *talk
	pos uint64
	// sent are the blocks that went out on this connection of the text that was written last.
	sentAt int
	sent   []json.RawMessage
}

// parsePlace reads the id of an event that the page heard last.
func (t *talk) parsePlace(id string) uint64 {
	name, pos, _ := strings.Cut(id, "-")
	n, err := strconv.ParseUint(pos, 10, 64)
	if name != t.name || err != nil {
		return 0
	}
	return n
}

// next returns the events for what is new, each with its id.
func (v *showing) next() (out []event) {
	changes, now := v.t.feed.Since(v.pos)
	if len(changes) == 0 {
		return nil
	}
	one := talkEvent{Session: v.t.id}
	add := func(last bool) {
		one.More = !last
		body, err := json.Marshal(one)
		if err != nil {
			return
		}
		e := event{kind: "talk", body: body}
		if last { // whoever loses the connection before it hears all of them again
			e.id = fmt.Sprintf("%s-%d", v.t.name, now)
		}
		out = append(out, e)
		one = talkEvent{Session: v.t.id}
	}
	lastAt := -1
	for _, c := range changes {
		if c.Entry != nil {
			lastAt = c.At
		}
	}
	for _, c := range changes {
		switch {
		case c.Cut != nil:
			one.Cut = c.Cut
			v.sentAt, v.sent = 0, nil
		case c.Entry != nil:
			if len(one.Set) == entriesAtOnce {
				add(false)
			}
			one.Set = append(one.Set, v.entry(c.At, *c.Entry, c.At == lastAt))
		case c.Status != nil:
			one.Status = c.Status
		default:
			one.Asks = c.Asks
		}
	}
	add(true)
	v.pos = now
	return out
}

func (v *showing) entry(at int, e fleet.Entry, last bool) setEntry {
	out := setEntry{At: at, Kind: e.Kind, Text: e.Text, What: e.What, How: e.How, State: e.State, Images: e.Images}
	if e.Kind != fleet.EntryText {
		return out
	}
	blocks := v.t.blocks(at, e.Text, last)
	out.Text = ""
	if v.sent != nil && v.sentAt == at {
		for out.From < len(v.sent) && out.From < len(blocks) && string(v.sent[out.From]) == string(blocks[out.From]) {
			out.From++
		}
	}
	out.Blocks = blocks[out.From:]
	v.sentAt, v.sent = at, blocks
	return out
}
