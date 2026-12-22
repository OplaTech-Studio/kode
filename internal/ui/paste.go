package ui

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// openPaste is a paste whose end marker has not been read yet, and what has
// arrived of it. The input can change hands in the middle of one, when a
// dialog opens during a turn; until the marker, input is the pasted text and
// never a key, whoever reads it.
type openPaste struct {
	open bool
	raw  []byte
}

const ctrlC = 0x03

// readBracketedPasteBody reads a paste up to its end marker, from where an
// interrupted read stopped.
func (e *Editor) readBracketedPasteBody() (string, error) {
	endMarker := []byte(pasteEndSeq)
	resumed, raw := e.paste.open, e.paste.raw
	e.paste = openPaste{}
	for {
		b, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			e.paste = openPaste{open: true, raw: raw}
			return "", err
		}
		if resumed && b == ctrlC {
			return "", ErrInputInterrupted // the way out when the end marker got lost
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
	return sanitizeInputText(normalized, true), nil
}

// resumePaste reads the rest of a paste that was arriving when the input
// changed hands. It began in the input box, so it goes there: as an event when
// the box is reading, or else, under a dialog, into the draft. Keys that came
// right behind it were typed before the dialog and are dropped like others.
func (e *Editor) resumePaste() (inputEvent, error) {
	text, err := e.readBracketedPasteBody()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil || e.active != nil {
		return inputEvent{kind: keyPaste, text: text}, err
	}
	box := e.draftLocked()
	box.insertText(box.collapsePasteLocked(text))
	_ = e.discardTypeaheadLocked()
	return inputEvent{kind: keyText}, nil
}

// discardTypeaheadLocked drops unread input, first from kode's own buffers and
// then from the OS terminal queue, and returns how many keys it dropped. A
// paste that has not ended is kept, and the OS queue with it: its end marker
// may be there.
func (e *Editor) discardTypeaheadLocked() int {
	if e.paste.open {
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
		e.paste = openPaste{open: true, raw: slices.Clone(dropped[i+len(pasteStartSeq):])}
		return utf8.RuneCount(dropped[:i])
	}
	return e.tty.FlushInput() + utf8.RuneCount(dropped)
}
