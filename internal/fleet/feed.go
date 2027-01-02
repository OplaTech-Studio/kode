package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Entry is one thing of a conversation as another screen shows it: a message, a piece of the
// answer, or a step.
type Entry struct {
	Kind   string `json:"kind"`             // one of the Entry constants
	Text   string `json:"text,omitempty"`   // what was written, or what a note says
	What   string `json:"what,omitempty"`   // of a step, such as "Read"
	How    string `json:"how,omitempty"`    // and on what
	State  string `json:"state,omitempty"`  // of a step: one of the Step constants, or "" when it is done; of a note: one of the Note constants or ""; of EntryShown: ShownMarkdown or ""
	Images int    `json:"images,omitempty"` // that came with a message
}

const (
	EntryMe    = "me"   // the user wrote it
	EntryText  = "text" // the model did, in Markdown
	EntryStep  = "step"
	EntryNote  = "note"  // kode says it
	EntryFail  = "fail"  // why a turn broke off
	EntryShown = "shown" // what the command What has said, which the model does not get

	StepRuns     = "runs"
	StepChecked  = "checked" // whether it may run: What and How say so, and nothing of it has run
	StepFailed   = "failed"
	StepRefused  = "refused"  // it was not done, and Text is what was said to that
	StepDeclined = "declined" // the same, and the user has said no themselves

	NoteYes = "yes" // a note of what the user has said yes to, or of what went well
	NoteNo  = "no"  // and of what did not

	ShownMarkdown = "markdown" // and no rows of a terminal
)

// maxEntryText is how much of one entry another screen gets: more than anybody reads there.
const maxEntryText = 400 << 10

// Change is one change of a Feed. Exactly one of its parts is there.
type Change struct {
	Cut    *int            `json:"cut,omitempty"` // no more than so many entries are left of those from before
	At     int             `json:"at,omitempty"`  // where Entry stands, in place of what was there
	Entry  *Entry          `json:"entry,omitempty"`
	Status json.RawMessage `json:"status,omitempty"`
	Asks   json.RawMessage `json:"asks,omitempty"`  // what it asks the user, {} for nothing
	Board  json.RawMessage `json:"board,omitempty"` // how its team stands, {} without one
}

// Feed is a conversation and how it stands, for others that show it. It is no list of
// events: each entry has the number of its last change, so whoever knows the number up to
// which they have everything gets what is new after it, however long they were away, and
// nothing twice.
type Feed struct {
	mu      sync.Mutex
	entries []Entry
	changed []uint64 // of each entry
	pos     uint64
	cuts    []feedCut
	status  feedPart
	asks    feedPart
	board   feedPart
	begun   bool // see Begin
	wake    chan struct{}
}

// feedPart is one that is there once, and when it changed.
type feedPart struct {
	raw json.RawMessage
	at  uint64
}

// feedCut says that only n entries were left at pos.
type feedCut struct {
	pos uint64
	n   int
}

// maxCuts is how many a feed remembers. Who missed more gets everything anew.
const maxCuts = 32

// NewFeed returns an empty feed.
func NewFeed() *Feed { return &Feed{wake: make(chan struct{})} }

// Begin says that the feed holds the conversation. Who watches a session that has just started has it
// from before, and is told nothing until then, or it would seem to be gone for a moment.
func (f *Feed) Begin() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.begun {
		f.begun = true
		f.moved()
	}
}

// ready reports whether somebody who begins to watch is told what the feed holds: a question may
// come before the conversation.
func (f *Feed) ready() (pos uint64, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pos, f.begun || len(f.asks.raw) > len("{}")
}

func (f *Feed) moved() uint64 {
	f.pos++
	close(f.wake)
	f.wake = make(chan struct{})
	return f.pos
}

// Sync makes the feed hold entries. What is the same already does not change.
func (f *Feed) Sync(entries []Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(entries) < len(f.entries) {
		f.cut(len(entries))
	}
	for i, e := range entries {
		f.set(i, e)
	}
}

// Apply makes a change that another feed had.
func (f *Feed) Apply(c Change) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case c.Cut != nil:
		f.cut(max(0, min(*c.Cut, len(f.entries))))
	case c.Entry != nil && c.At >= 0 && c.At <= len(f.entries):
		f.set(c.At, *c.Entry)
	case c.Status != nil:
		f.put(&f.status, c.Status)
	case c.Asks != nil:
		f.put(&f.asks, c.Asks)
	case c.Board != nil:
		f.put(&f.board, c.Board)
	}
}

func (f *Feed) cut(n int) {
	if n == len(f.entries) {
		return
	}
	f.entries, f.changed = f.entries[:n], f.changed[:n]
	f.cuts = append(f.cuts, feedCut{pos: f.moved(), n: n})
	if over := len(f.cuts) - maxCuts; over > 0 {
		f.cuts = slices.Delete(f.cuts, 0, over)
		f.cuts[0].n = 0 // it stands for those that are forgotten
	}
}

func (f *Feed) set(i int, e Entry) {
	if len(e.Text) > maxEntryText {
		rest := len(e.Text) - maxEntryText
		e.Text = textutil.TruncateUTF8(e.Text, maxEntryText) + fmt.Sprintf("\n\n(%d KB more, which only the terminal shows)", rest>>10+1)
	}
	if i < len(f.entries) && f.entries[i] == e {
		return
	}
	at := f.moved()
	if i == len(f.entries) {
		f.entries, f.changed = append(f.entries, e), append(f.changed, at)
		return
	}
	f.entries[i], f.changed[i] = e, at
}

// SetStatus says how the session stands. v is what its reader decodes.
func (f *Feed) SetStatus(v any) { f.tell(&f.status, v) }

// SetAsks says what the session asks the user, struct{}{} that it asks nothing.
func (f *Feed) SetAsks(v any) { f.tell(&f.asks, v) }

// Asks is what SetAsks has said last, nil for nothing.
func (f *Feed) Asks() json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asks.raw
}

// SetBoard says how the team of the session stands, struct{}{} that it has none.
func (f *Feed) SetBoard(v any) { f.tell(&f.board, v) }

// Board is what SetBoard has said last, nil for nothing.
func (f *Feed) Board() (board json.RawMessage, now uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.board.raw, f.pos
}

func (f *Feed) tell(part *feedPart, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return // a plain struct always encodes
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.put(part, raw)
}

func (f *Feed) put(part *feedPart, raw json.RawMessage) {
	if !bytes.Equal(raw, part.raw) {
		part.raw, part.at = raw, f.moved()
	}
}

// Since returns what is new after pos, and up to where that goes. 0 is the beginning.
func (f *Feed) Since(pos uint64) (changes []Change, now uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pos > f.pos {
		pos = 0 // of another feed
	}
	left, cut := len(f.entries), pos == 0
	if cut {
		left = 0
	}
	for _, c := range f.cuts {
		if c.pos > pos {
			left, cut = min(left, c.n), true
		}
	}
	if cut {
		changes = append(changes, Change{Cut: &left})
	}
	for i, at := range f.changed {
		if at > pos || cut && i >= left { // the cut may take more than was taken back
			e := f.entries[i]
			changes = append(changes, Change{At: i, Entry: &e})
		}
	}
	if f.status.at > pos {
		changes = append(changes, Change{Status: f.status.raw})
	}
	if f.asks.at > pos {
		changes = append(changes, Change{Asks: f.asks.raw})
	}
	if f.board.at > pos {
		changes = append(changes, Change{Board: f.board.raw})
	}
	return changes, f.pos
}

// Wait returns once there is something after pos, or with the error of ctx.
func (f *Feed) Wait(ctx context.Context, pos uint64) error {
	for {
		f.mu.Lock()
		now, wake := f.pos, f.wake
		f.mu.Unlock()
		if now != pos {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}

// watchEvery is the least time between two looks at a feed: what is written faster arrives in
// larger pieces.
const watchEvery = 40 * time.Millisecond

// wholeFrame ends the first batch of a watch, which holds everything.
var wholeFrame = []byte(`{}`)

// watch sends the changes of the feed until the client goes.
func (h *Host) watch(conn net.Conn) {
	_ = conn.SetDeadline(time.Time{})
	if writeJSONFrame(conn, frameReply, reply{Version: protocolVersion}) != nil {
		return
	}
	h.watches.Add(1)
	defer h.watches.Add(-1)
	ctx, end := context.WithCancel(h.life)
	defer end()
	go func() {
		defer crash.Recover()
		defer end()
		_, _, _ = readFrame(conn) // it says nothing more, so this returns when it is gone
	}()
	for {
		pos, ok := h.Feed.ready()
		if ok {
			break
		}
		if h.Feed.Wait(ctx, pos) != nil {
			return
		}
	}
	for pos := uint64(0); ; {
		changes, now := h.Feed.Since(pos)
		for _, c := range changes {
			_ = conn.SetWriteDeadline(time.Now().Add(helloTimeout))
			if writeJSONFrame(conn, frameEvent, c) != nil {
				return
			}
		}
		if pos == 0 && writeFrame(conn, frameEvent, wholeFrame) != nil {
			return
		}
		pos = now
		select {
		case <-ctx.Done():
			return
		case <-time.After(watchEvery):
		}
		if h.Feed.Wait(ctx, pos) != nil {
			return
		}
	}
}

// Watch has into follow the conversation of s until ctx ends or the process of the session
// does, which is ErrLost. ready is called once into holds everything.
func Watch(ctx context.Context, s Session, into *Feed, ready func()) error {
	conn, err := ask(ctx, s, hello{Ask: askWatch})
	if err != nil {
		return err
	}
	unhook := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		unhook()
		_ = conn.Close()
	}()
	var first []Entry
	var parts []Change // that are no entries
	for whole := false; ; {
		kind, body, err := readFrame(conn)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return ErrLost
		}
		var c Change
		if kind != frameEvent || json.Unmarshal(body, &c) != nil {
			continue
		}
		switch {
		case whole:
			into.Apply(c)
		case c.Entry != nil:
			first = append(first, *c.Entry)
		case c.Status != nil || c.Asks != nil || c.Board != nil:
			parts = append(parts, c)
		case bytes.Equal(body, wholeFrame):
			// In one go, so that what into has already does not blink.
			into.Sync(first)
			for _, part := range parts {
				into.Apply(part)
			}
			whole = true
			ready()
		}
	}
}
