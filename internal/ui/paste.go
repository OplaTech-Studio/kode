package ui

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The terminal marks a paste while the program asks it to (mode 2004).
const (
	pasteStartSeq    = "\x1b[200~"
	pasteEndSeq      = "\x1b[201~"
	enablePasteANSI  = "\x1b[?2004h"
	disablePasteANSI = "\x1b[?2004l"
)

// openPaste is a paste that has not ended yet: how many bytes of its start
// marker have been read, 0 without a paste, and what has arrived of its text.
// The input can change hands in the middle of one, when a dialog opens during a
// turn; until the end marker, input is the pasted text and never a key, whoever
// reads it.
type openPaste struct {
	marker int
	raw    []byte
	lost   bool // Ctrl+C gave up on it, and the rest of it may still come
}

// cutOff handles an escape sequence of which only read has arrived. Without an
// error or at the end of the input it is the Esc key. When the input changes
// hands instead, the rest is still to come, and it may start a paste.
func (e *Editor) cutOff(read string, err error) (inputEvent, error) {
	if err == nil || errors.Is(err, io.EOF) {
		return inputEvent{kind: keyEscape}, nil
	}
	if strings.HasPrefix(pasteStartSeq, read) {
		e.paste.marker = len(read)
	}
	return inputEvent{}, err
}

// arrived waits for input and returns what has been read of it. After an
// error it is empty, and the read that follows returns the same error.
func (e *Editor) arrived() []byte {
	_, _ = e.bufIn.Peek(1)
	b, _ := e.bufIn.Peek(e.bufIn.Buffered())
	return b
}

func (r *ctxReader) canceled() error {
	if r.ctx == nil {
		return nil
	}
	return r.ctx.Err()
}

// pasteComing waits for input and reports whether it belongs to a paste whose
// start is gone. The Esc of a marker can arrive so far ahead of the rest that
// it was read as the Esc key; nobody types what follows it in one go. What
// comes before an end marker is the rest of a paste, and so is a line break in
// a block once Ctrl+C gave up on a paste: Enter is typed by itself.
func (e *Editor) pasteComing() bool {
	if e.paste.marker > 0 {
		return true
	}
	next := e.arrived()
	head, _, ended := bytes.Cut(next, []byte(pasteEndSeq))
	switch {
	case bytes.HasPrefix(next, []byte(pasteStartSeq[1:])):
		e.paste.marker = 1
	case ended && !bytes.Contains(head, []byte(pasteStartSeq)), e.paste.lost && ranOn(next):
		e.paste.marker = len(pasteStartSeq)
	}
	return e.paste.marker > 0
}

// ranOn reports a line break that came in one block with other input. Alt+Enter
// and the start of a new paste are keys that do.
func ranOn(block []byte) bool {
	return len(block) > 1 && bytes.ContainsAny(block, "\r\n") &&
		string(block) != "\x1b\r" && !bytes.HasPrefix(block, []byte(pasteStartSeq))
}

// resumeMarker reads the rest of a start marker and reports whether it was one.
// Any other sequence is a key that was typed before the input changed hands.
func (e *Editor) resumeMarker() (bool, error) {
	for e.paste.marker < len(pasteStartSeq) {
		if e.paste.marker == 1 && !e.escapeFollows() {
			if err := e.src.canceled(); err != nil {
				return false, err
			}
			e.paste = openPaste{} // a lone Esc
			return false, nil
		}
		b, err := e.bufIn.ReadByte()
		if err != nil {
			return false, err
		}
		if b != pasteStartSeq[e.paste.marker] {
			e.paste = openPaste{}
			return false, nil
		}
		e.paste.marker++
	}
	return true, nil
}

// ctrlCForms are the bytes terminals send for Ctrl+C: plain, and with the
// modified-key reports of kitty and xterm.
var ctrlCForms = []string{"\x03", "\x1b[99;5u", "\x1b[27;5;99~"}

// pasteStall is how long a paste has to pause before Ctrl+C is the user giving
// up on it, and not a byte of its text.
const pasteStall = 250 * time.Millisecond

// readBracketedPasteBody reads a paste up to its end marker, from where an
// interrupted read stopped. When the marker got lost, Ctrl+C is the way out.
func (e *Editor) readBracketedPasteBody() (inputEvent, error) {
	endMarker := []byte(pasteEndSeq)
	raw := e.paste.raw
	e.paste = openPaste{}
	for {
		if e.bufIn.Buffered() == 0 && !e.src.waitMore(pasteStall) {
			if key := e.arrived(); slices.Contains(ctrlCForms, string(key)) {
				_, _ = e.bufIn.Discard(len(key))
				e.paste.lost = true
				return inputEvent{kind: keyCtrlC}, nil
			}
		}
		b, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			e.paste = openPaste{marker: len(pasteStartSeq), raw: raw}
			return inputEvent{}, err
		}
		raw = append(raw, b)
		if bytes.HasSuffix(raw, endMarker) {
			raw = raw[:len(raw)-len(endMarker)]
			break
		}
		// Past the cap keep only a marker-sized tail after the kept prefix, so the
		// end marker is still found and later keys are not swallowed as paste body.
		if len(raw) >= maxInputBytes+len(endMarker) {
			keep := len(endMarker) - 1
			copy(raw[maxInputBytes:], raw[len(raw)-keep:])
			raw = raw[:maxInputBytes+keep]
		}
	}
	if len(raw) > maxInputBytes {
		raw = raw[:maxInputBytes]
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return inputEvent{kind: keyPaste, text: sanitizeInputText(normalized, true)}, nil
}

// resumePaste reads the rest of a paste that was arriving when the input
// changed hands. It began in the input box, so it goes there: as an event when
// the box is reading, or else, under a dialog, into the draft. Keys that came
// right behind it were typed before the dialog and are dropped like others.
func (e *Editor) resumePaste() (inputEvent, error) {
	var ev inputEvent
	ok, err := e.resumeMarker()
	if ok {
		ev, err = e.readBracketedPasteBody()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil || ev.kind == keyCtrlC || e.active != nil {
		return ev, err
	}
	if ok {
		box := e.draftLocked()
		box.insertText(box.collapsePasteLocked(ev.text))
	}
	_ = e.discardTypeaheadLocked()
	return inputEvent{kind: keyText}, nil
}

// discardTypeaheadLocked drops unread input, first from kode's own buffers and
// then from the OS terminal queue, and returns how many keys it dropped. A
// paste that has not ended is kept, and the OS queue with it: its end marker
// may be there.
func (e *Editor) discardTypeaheadLocked() int {
	if e.paste.marker > 0 {
		return 0
	}
	var dropped []byte
	if buffered := e.bufIn.Buffered(); buffered > 0 {
		peek, _ := e.bufIn.Peek(buffered)
		dropped = append(dropped, peek...)
		_, _ = e.bufIn.Discard(buffered)
	}
	dropped = append(dropped, e.src.discard()...)
	if i := bytes.LastIndex(dropped, []byte(pasteStartSeq)); i >= 0 && !bytes.Contains(dropped[i:], []byte(pasteEndSeq)) {
		e.paste = openPaste{marker: len(pasteStartSeq), raw: slices.Clone(dropped[i+len(pasteStartSeq):])}
		return utf8.RuneCount(dropped[:i])
	}
	for n := len(pasteStartSeq) - 1; n > 0; n-- {
		if rest, ok := bytes.CutSuffix(dropped, []byte(pasteStartSeq[:n])); ok {
			e.paste = openPaste{marker: n}
			return utf8.RuneCount(rest)
		}
	}
	return e.tty.FlushInput() + utf8.RuneCount(dropped)
}
