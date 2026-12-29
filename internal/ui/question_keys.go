package ui

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// question is a dialog that opened by itself, as far as the keys for it go.
type question interface {
	// ownField reports that a text field of the question is open, which gets
	// everything that is typed.
	ownField() bool
	// takes reports whether text is a key of the question now.
	takes(text string) bool
	// says returns the key that a whole message stands for, and the answer it
	// gives, if there is one.
	says(message string) (key, answer string)
	// leftIsFree reports that ← does nothing in the question now, so that the
	// user can go with it.
	leftIsFree() bool
	// keysWent draws the question again: that many keys came too early for an
	// answer, or, with none, keys went into the input box.
	keysWent(early int)
}

// onlyDigits reports that text is numbers of answers, or blanks: nobody begins a
// message with a number alone while a question is there to read.
func onlyDigits(text string) bool { return strings.Trim(text, "123456789 ") == "" }

// boxKeys says which keys belong to the message in the input box although a
// question is open.
type boxKeys uint8

const (
	boxNone  boxKeys = iota
	boxEnter         // the enter of the message that the user was writing as the question opened
	boxAll           // all but those that go through the answers, until enter ends the message
)

// messageKeys is what the user types for the input box while a question covers
// it. The owner of the input has it.
type messageKeys struct {
	keys   boxKeys
	ahead  bool // what is read now was typed before the question showed
	typed  bool // the user knows of the message, as keys of it came since
	fresh  bool // the message began in an empty box, once the question was there to read
	held   string
	heldAt time.Time // when the question took held, which may still be the start of a message
}

const (
	// typingPauses and messagePauses are in quiet times: how long the user stops
	// typing before a question covers the message, and until when its enter may
	// still come.
	typingPauses  = 3
	messagePauses = 10
	// heldPauses is how long after a key the rest of a word can follow it.
	heldPauses = 2
	// seeingPart of a quiet time is what it takes to see a question and press a key.
	seeingPart = 0.4
)

// quietTime is until when keys are no answer to the open dialog. The dialog sets
// it, and so does a terminal that attaches to it.
type quietTime struct {
	mu        sync.Mutex
	until     time.Time
	attention attention
	message   messageKeys
	answer    inputEvent // the last key that a question took
	answered  time.Time
}

// waitForQuiet has an open dialog take no answer for that long: when the user did
// not open it here and now, they may have been typing something else as it
// appeared.
func (e *Editor) waitForQuiet(wait time.Duration) {
	e.quiet.mu.Lock()
	defer e.quiet.mu.Unlock()
	e.quiet.until = e.now().Add(wait)
}

func (e *Editor) isQuiet() bool {
	e.quiet.mu.Lock()
	defer e.quiet.mu.Unlock()
	return !e.now().Before(e.quiet.until)
}

// waitForPause holds a question back while the user is typing a message, so that
// it does not open under their fingers.
func (e *Editor) waitForPause(ctx context.Context) {
	for e.isWriting(typingPauses) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(e.dialogQuiet / 10):
		}
	}
}

// isWriting reports whether there is a message in the box, and a key came within
// that many quiet times.
func (e *Editor) isWriting(pauses int) bool {
	if e.sinceKey() >= time.Duration(pauses)*e.dialogQuiet {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	box := e.active
	if box == nil {
		box = e.draft
	}
	return box != nil && !box.blankLocked()
}

func (e *Editor) sinceKey() time.Duration { return time.Since(time.Unix(0, e.src.last.Load())) }

// questionOpens runs before the first frame of a question is drawn. What is typed
// before that frame answers nothing.
func (e *Editor) questionOpens() {
	if e.dialogQuiet > 0 && !e.screen.Active() { // nothing has read the terminal during the turn
		e.src.waitMore(e.dialogQuiet / 50)
	}
	e.quiet.message = messageKeys{ahead: true}
	if e.isWriting(messagePauses) {
		e.quiet.message.keys, e.quiet.message.typed = boxEnter, true
	}
}

// questionShown runs once that frame is drawn. Where no message is being written and
// the keyboard was quiet, a key can only be too early for the eyes.
func (e *Editor) questionShown() {
	e.screen.paintNow()
	wait := e.dialogQuiet
	if !e.isWriting(messagePauses) {
		wait = max(wait-e.sinceKey(), time.Duration(seeingPart*float64(wait)))
	}
	e.waitForQuiet(wait)
}

// tooEarly returns how many keys ev has that cannot be meant for the open
// dialog, as they came before it, or the keyboard has not been quiet for long
// enough since. Each of them starts the wait again. Ctrl+C always counts.
func (e *Editor) tooEarly(ev inputEvent) int {
	if e.isQuiet() && !e.quiet.message.ahead || ev.kind == keyCtrlC || ev.kind == keyMouse || (ev.kind == keyText && ev.text == "") {
		return 0
	}
	e.waitForQuiet(e.dialogQuiet)
	return max(1, utf8.RuneCountInString(ev.text))
}

// readAnswer returns the next key from read that is meant for q. A question must not
// be answered by a message: its text goes into the box, and its enter too, however
// long the user stops between them.
func (e *Editor) readAnswer(read func() (inputEvent, error), q question) (inputEvent, error) {
	m := &e.quiet.message
	e.quiet.answer = inputEvent{}
	for {
		m.ahead = m.ahead && e.unread()
		e.early = m.ahead && !e.screen.Active()
		ev, err := read()
		if err != nil {
			return ev, err
		}
		if e.leaves(ev, m.keys != boxAll && q.leftIsFree()) {
			continue
		}
		early := e.tooEarly(ev)
		if ev.kind == keyEnter && m.keys == boxAll && m.fresh {
			if key, _ := q.says(e.draftText()); key != "" {
				e.clearDraft()
				*m = messageKeys{}
				return inputEvent{kind: keyText, text: key}, nil
			}
		}
		switch {
		case !q.ownField() && e.forMessage(ev, q, early > 0):
			e.waitForQuiet(e.dialogQuiet)
			q.keysWent(0)
		case early > 0:
			q.keysWent(early)
		default:
			e.quiet.answer, e.quiet.answered = ev, e.now()
			return ev, nil
		}
	}
}

// nextKey returns the next key that is typed. The key that ended a question can be
// pressed twice or held down: it is no part of the next message, and does not send it.
func (e *Editor) nextKey() (inputEvent, error) {
	for {
		ev, err := e.readTyped()
		last := e.quiet.answer
		if err != nil || ev.kind != last.kind || ev.text != last.text || ev.kind != keyEnter && ev.text == "" ||
			e.now().Sub(e.quiet.answered) >= e.dialogQuiet {
			return ev, err
		}
		e.quiet.answered = e.now()
	}
}

// unread reports whether there is input that was read from the terminal but not
// used yet.
func (e *Editor) unread() bool {
	e.src.pending = e.src.discard()
	return e.paste.marker > 0 || e.bufIn.Buffered() > 0 || len(e.src.pending) > 0
}

// forMessage puts ev into the box if it belongs to the message there, and reports
// whether it did.
func (e *Editor) forMessage(ev inputEvent, q question, early bool) bool {
	m := &e.quiet.message
	writing := m.keys == boxAll || m.keys == boxEnter && early
	switch ev.kind {
	case keyText:
		if ev.text == "" {
			return false
		}
		if !writing && q.takes(ev.text) {
			m.held, m.heldAt = ev.text, e.now()
			return false
		}
		if m.held != "" && e.now().Sub(m.heldAt) < heldPauses*e.dialogQuiet {
			ev.text = m.held + ev.text
		}
	case keyPaste:
	case keyEnter:
		if m.keys == boxNone {
			return false
		}
		if !m.ahead || !e.unread() {
			m.keys, m.typed = boxNone, true
			return true
		}
		ev.kind = keyNewline // of several lines at once, as at the prompt
	case keyUp, keyDown, keyTab, keyShiftTab, keyEscape, keyCtrlC, keyCtrlD:
		if !early {
			m.keys = boxNone
		}
		return false
	default:
		if !writing {
			return false
		}
	}
	if m.keys != boxAll {
		m.fresh = !early && e.draftText() == ""
	}
	if !e.editDraft(ev) {
		return false
	}
	m.keys, m.typed, m.held = boxAll, true, ""
	if e.draftText() == "" { // the user took it all back
		m.keys = boxNone
	}
	return true
}

// editDraft has the box take ev under the question that covers it, and reports whether
// it is a key that changes or moves in the text.
func (e *Editor) editDraft(ev inputEvent) (edits bool) {
	e.mu.Lock()
	box := e.draftLocked()
	e.mu.Unlock()
	ev = e.resolveImageEvent(e.src.ctx, box, ev)
	e.mu.Lock()
	defer e.mu.Unlock()
	box.covered = true
	defer func() { box.covered = false }()
	before := box.step()
	edits = box.bashMarkerLocked(&ev) || box.editKeyLocked(ev) || box.moveKeyLocked(ev)
	box.rememberLocked(before, ev.kind)
	return edits
}

func (e *Editor) draftText() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.draftLocked().clusters, "")
}

func (e *Editor) clearDraft() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.draftLocked().clearLocked()
}

// messageRows shows, in width columns, the message that the user types while q covers
// the box, and how to come back to the answers. There are none before a key of it came.
func (e *Editor) messageRows(width int, q question, st Styles) []string {
	m := e.quiet.message
	if !m.typed || q.ownField() {
		return nil
	}
	if m.keys != boxAll {
		if e.draftText() == "" {
			return nil
		}
		return styledRows("your message waits in the input box", width, st.Dim)
	}
	const label = "your message: "
	e.mu.Lock()
	box := e.draftLocked()
	text := textField{clusters: box.clusters, cursor: box.cursor}
	e.mu.Unlock()
	then := "enter ends it · then you can answer"
	if m.fresh {
		if _, answer := q.says(text.String()); answer != "" {
			then = "enter answers: " + SingleLineTermSafe(answer)
		}
	}
	return append([]string{st.Dim(label) + caretField(text, max(1, width-len(label)), st)}, styledRows(then, width, st.Dim)...)
}
