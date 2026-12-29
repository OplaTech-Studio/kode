package ui

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"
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
	cut    bool // more came than is taken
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
		if e.paste.marker == 1 && !e.moreArrives() {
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

// pasteCutNote ends a paste that was too long, for the model.
const pasteCutNote = "\n[cut here: a paste takes at most 1 MiB]"

// readBracketedPasteBody reads a paste up to its end marker, from where an
// interrupted read stopped. When the marker got lost, Ctrl+C is the way out.
func (e *Editor) readBracketedPasteBody() (inputEvent, error) {
	endMarker := []byte(pasteEndSeq)
	raw, cut := e.paste.raw, e.paste.cut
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
			e.paste = openPaste{marker: len(pasteStartSeq), raw: raw, cut: cut}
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
			raw, cut = raw[:maxInputBytes+keep], true
		}
	}
	note := ""
	if cut || len(raw) > maxInputBytes {
		raw, note = raw[:maxInputBytes-len(pasteCutNote)], pasteCutNote
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return inputEvent{kind: keyPaste, text: sanitizeInputText(normalized, true) + note}, nil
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
	reading := e.active != nil
	e.mu.Unlock()
	if err != nil || ev.kind == keyCtrlC || reading {
		return ev, err
	}
	if ok {
		e.pastedIntoBox(ev.text)
	} else {
		_ = e.discardTypeaheadLocked()
	}
	return inputEvent{kind: keyText}, nil
}

// pastedIntoBox puts a paste that came while a question was open into the box,
// where it was meant to go. The question waits for quiet again: what comes right
// behind a paste, Enter above all, is meant for the box too, however long the
// paste took to arrive.
func (e *Editor) pastedIntoBox(text string) {
	e.mu.Lock()
	box := e.draftLocked()
	box.insertText(box.collapsePasteLocked(text))
	e.mu.Unlock()
	_ = e.discardTypeaheadLocked()
	e.waitForQuiet(true)
}

// typedIntoBox puts text that came as a question opened behind the message the user
// was typing, and reports whether there is one. It is not said to be lost then.
func (e *Editor) typedIntoBox(text string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.draft == nil || len(e.draft.clusters) == 0 {
		return false
	}
	e.draft.insertText(text)
	return true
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

// typedAhead reports, as a prompt opens, whether input that waits came during the
// turn before it. Outside fullscreen nothing reads the input then, and the
// terminal does not mark a paste. Input already read came while the last prompt
// was open, with pastes marked, so it is keys.
// ponytail: keys left over from the last prompt hide a paste right behind them;
// count the leftover bytes if that ever happens.
func (e *Editor) typedAhead() bool {
	again := e.prompted
	e.prompted, e.early = true, !again
	return again && !e.screen.Active() && e.bufIn.Buffered() == 0
}

// readPromptEvent reads the next key of a prompt. While ahead, what waits was
// typed or pasted before the prompt opened, and an Enter in it only breaks the
// line when more input follows, as several lines are more likely a paste than
// messages, or when it would run a command, which asks nobody. Both wait in the
// box for an Enter pressed at the prompt.
func (e *Editor) readPromptEvent(st *editSession, ahead *bool) (inputEvent, error) {
	*ahead = *ahead && e.moreArrives()
	e.early = *ahead || e.early && e.moreArrives()
	ev, err := e.readInputEvent()
	if *ahead && ev.kind == keyEnter && (st.bash || slices.Contains(st.clusters, "\n") || e.moreArrives()) {
		ev.kind = keyNewline
	}
	return ev, err
}

// sanitizeInputText strips terminal control sequences (including ESC and OSC 52
// payloads) from typed or pasted text so pasted snippets remain clean plaintext.
func sanitizeInputText(s string, allowNewline bool) string {
	var out strings.Builder
	out.Grow(len(s))

	i := 0
	for i < len(s) {
		if s[i] == 0x1b {
			i = skipANSISequence(s, i)
			continue
		}
		r, w := utf8.DecodeRuneInString(s[i:])
		i += w
		if r == utf8.RuneError && w == 1 {
			continue
		}
		if r == '\n' && allowNewline {
			out.WriteByte('\n')
			continue
		}
		if r == '\t' {
			out.WriteByte('\t')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

// skipANSISequence returns where the escape sequence at start ends. Of one that
// is cut short or broken by a control character only the ESC is skipped, so the
// text after it stays.
func skipANSISequence(s string, start int) int {
	i := start + 1
	if i >= len(s) || s[i] < 0x20 || s[i] > 0x7e {
		return i
	}
	switch s[i] {
	case '[': // CSI: ESC [ ... final byte 0x40..0x7E
		for j := i + 1; j < len(s) && s[j] >= 0x20 && s[j] <= 0x7e; j++ {
			if s[j] >= 0x40 {
				return j + 1
			}
		}
		return i
	case ']': // OSC: ESC ] ... BEL (0x07) or ST (ESC \)
		j := i + 1
		for j < len(s) && s[j] >= 0x20 {
			j++
		}
		switch {
		case strings.HasPrefix(s[j:], "\a"):
			return j + 1
		case strings.HasPrefix(s[j:], "\x1b\\"):
			return j + 2
		}
		return i
	}
	return i + 1
}

// collapsePasteLocked returns a placeholder for a long paste and remembers the
// text behind it for this edit.
func (s *editSession) collapsePasteLocked(text string) string {
	lines := strings.Count(strings.TrimRight(text, "\n"), "\n") + 1
	if len(text) <= collapsePasteBytes && lines < collapsePasteLines {
		return text
	}
	placeholder := s.newPlaceholder(&s.editor.pasteCount, func(n int) string {
		size := fmt.Sprintf("+%d lines", lines)
		if lines == 1 {
			size = fmt.Sprintf("+%d characters", utf8.RuneCountInString(text))
		}
		if strings.HasSuffix(text, pasteCutNote) {
			size += ", cut at 1 MiB"
		}
		return fmt.Sprintf("[Pasted text #%d %s]", n, size)
	})
	if s.pastes == nil {
		s.pastes = make(map[string]string)
	}
	s.pastes[placeholder] = text
	return placeholder
}

// newPlaceholder counts up until name gives a placeholder this edit does not
// hold yet. The count starts again in every session, while a line recalled from
// history still has the placeholders of its own.
func (s *editSession) newPlaceholder(count *int, name func(n int) string) string {
	line := strings.Join(s.clusters, "")
	for {
		*count++
		placeholder := name(*count)
		if _, used := s.pastes[placeholder]; !used && !strings.Contains(line, placeholder) {
			return placeholder
		}
	}
}

// moreArrives reports whether more input is buffered or arrives within
// escWait. A lone Esc key has nothing after it.
func (e *Editor) moreArrives() bool {
	return e.bufIn.Buffered() > 0 || e.src.waitMore(e.escWait)
}
