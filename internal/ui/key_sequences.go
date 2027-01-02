package ui

import (
	"context"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ReadKey reads one key using the editor's sequence parser so legacy bytes,
// kitty CSI u and xterm modifyOtherKeys decode identically: "\x03" for Ctrl+C,
// "\x04" for Ctrl+D, "\x1b" for Esc, typed text for keyText, or "" for other
// escape sequences (arrows, mouse, function keys).
func (e *Editor) ReadKey(ctx context.Context) (string, error) {
	e.src.ctx = ctx
	ev, err := e.readKey()
	if err != nil {
		return "", err
	}
	switch ev.kind {
	case keyCtrlC:
		return "\x03", nil
	case keyCtrlD:
		return "\x04", nil
	case keyEscape:
		return "\x1b", nil
	case keyText:
		return ev.text, nil
	}
	return "", nil
}

func (e *Editor) readKey() (inputEvent, error) {
	if e.pasteComing() {
		return e.resumePaste()
	}
	b, err := e.bufIn.ReadByte()
	if err != nil {
		return inputEvent{}, err
	}

	switch b {
	case '\r', '\n':
		if b == '\n' && e.tty.IsTerminal() && !e.early {
			return inputEvent{kind: keyNewline}, nil // ctrl+j: Enter sends \r, but not before raw mode
		}
		// Absorb paired LF right after CR when non-bracketed CRLF arrives together.
		if b == '\r' && e.bufIn.Buffered() > 0 {
			if next, peekErr := e.bufIn.Peek(1); peekErr == nil && len(next) == 1 && next[0] == '\n' {
				_, _ = e.bufIn.ReadByte()
			}
		}
		return inputEvent{kind: keyEnter}, nil
	case '\t':
		return inputEvent{kind: keyTab}, nil
	case 0x7f, 0x08:
		return inputEvent{kind: keyBackspace}, nil
	case 0x1b: // ESC or CSI/SS3 sequence
		return e.readEscapeSequence()
	default:
		if b < 0x20 {
			return controlByteEvent(b), nil
		}
		return e.readUTF8Text(b), nil
	}
}

// controlKeys are the Ctrl+letter bytes the editor uses.
var controlKeys = map[byte]keyKind{
	0x01: keyHome,      // Ctrl+A
	0x02: keyLeft,      // Ctrl+B
	0x03: keyCtrlC,     // Ctrl+C
	0x04: keyCtrlD,     // Ctrl+D
	0x05: keyEnd,       // Ctrl+E
	0x06: keyRight,     // Ctrl+F
	0x07: keyCtrlG,     // Ctrl+G
	0x08: keyBackspace, // Ctrl+H
	0x09: keyTab,       // Ctrl+I
	0x0a: keyNewline,   // Ctrl+J
	0x0b: keyCtrlK,     // Ctrl+K
	0x0c: keyCtrlL,     // Ctrl+L
	0x0d: keyEnter,     // Ctrl+M
	0x0e: keyDown,      // Ctrl+N
	0x0f: keyCtrlO,     // Ctrl+O
	0x10: keyUp,        // Ctrl+P
	0x12: keyCtrlR,     // Ctrl+R
	0x14: keyCtrlT,     // Ctrl+T
	0x15: keyCtrlU,     // Ctrl+U
	0x16: keyCtrlV,     // Ctrl+V
	0x17: keyCtrlW,     // Ctrl+W
	0x18: keyCtrlX,     // Ctrl+X
	0x19: keyCtrlY,     // Ctrl+Y
	0x1a: keyCtrlZ,     // Ctrl+Z
	0x1f: keyUndo,      // Ctrl+_ and Ctrl+/
}

// controlByteEvent is the key of a Ctrl+letter byte: its editing key, or an empty
// one for a byte the editor does not use.
func controlByteEvent(b byte) inputEvent {
	return inputEvent{kind: controlKeys[b], ctrl: b}
}

// applicationKeys are the keys a terminal in application mode sends as ESC O and
// one byte. The others, such as F1 to F4, are read as an empty key.
var applicationKeys = map[byte]keyKind{
	'A': keyUp, 'B': keyDown, 'C': keyRight, 'D': keyLeft, 'H': keyHome, 'F': keyEnd, 'M': keyEnter,
}

// altKeys are the keys that a terminal sends as ESC and the key itself while Alt
// or Option is held: Option with an arrow arrives as b and f in Ghostty and
// Terminal.app. Any other key with Alt means nothing.
var altKeys = map[int]keyKind{
	'b': keyWordLeft, 'B': keyWordLeft,
	'f': keyWordRight, 'F': keyWordRight,
	'd': keyWordOut, 'D': keyWordOut,
	0x7f: keyCtrlW, 0x08: keyCtrlW,
}

// reportedKeys are keys by their code and their modifiers as decodeModifiedKey has them.
// Cmd with backspace takes the line out in every text field of a Mac.
var reportedKeys = map[[2]int]keyKind{
	{'\t', 0}: keyTab, {'\t', 1}: keyShiftTab, {'[', 4}: keyEscape, {127, 8}: keyCtrlU, {8, 8}: keyCtrlU,
	{'z', 8}: keyUndo, {'/', 4}: keyUndo, {'_', 4}: keyUndo, {'_', 5}: keyUndo, {'-', 5}: keyUndo,
}

// sequenceKeys are the keys that a terminal sends as ESC [ and one of these.
// Ctrl+Home and Ctrl+End are those of rxvt.
var sequenceKeys = map[string]keyKind{
	"A": keyUp, "B": keyDown, "C": keyRight, "D": keyLeft, "Z": keyShiftTab,
	"H": keyHome, "1~": keyHome, "7~": keyHome, "F": keyEnd, "4~": keyEnd, "8~": keyEnd,
	"3;3~": keyWordOut, "3;5~": keyWordOut, "3;9~": keyCtrlK,
	"3~": keyDelete, "5~": keyPageUp, "6~": keyPageDown, "7^": keyCtrlHome, "8^": keyCtrlEnd,
	"1;2A": keyShiftUp, "1;2B": keyShiftDown, "1;2C": keyShiftRight, "1;2D": keyShiftLeft,
}

// readEscapeSequence reads what follows an ESC. A lone ESC, or one followed
// by a byte that starts no sequence (left unread), is the Esc key. A key that came
// together with the ESC was pressed with Alt; one that came later was typed after it.
func (e *Editor) readEscapeSequence() (inputEvent, error) {
	together := e.bufIn.Buffered() > 0
	if !e.moreArrives() {
		return e.cutOff("\x1b", e.src.canceled())
	}
	if kind := e.altArrow(); kind != keyText {
		return inputEvent{kind: kind}, nil
	}
	if e.answerFollows() {
		return e.readTerminalAnswer()
	}
	b1, err := e.bufIn.ReadByte()
	if err != nil {
		return escAtEnd(err)
	}
	switch {
	case b1 == '[':
		return e.readControlSequence()
	case b1 == 'O' && e.moreArrives():
		b2, err := e.bufIn.ReadByte()
		if err != nil {
			return escAtEnd(err)
		}
		return inputEvent{kind: applicationKeys[b2]}, nil
	case b1 == '\r' || b1 == '\n':
		// Alt/Option+Enter arrives as ESC CR.
		return inputEvent{kind: keyNewline}, nil
	case together && (b1 >= ' ' || b1 == 0x08) && b1 < utf8.RuneSelf:
		return inputEvent{kind: altKeys[int(b1)]}, nil
	}
	_ = e.bufIn.UnreadByte()
	return inputEvent{kind: keyEscape}, nil
}

const (
	askTerminalName = "\x1b[>q" // XTVERSION
	// maxTerminalAnswer bounds what is kept of an answer.
	maxTerminalAnswer = 1 << 10
)

// answerStarts are the bytes after the ESC with which a terminal says something of itself,
// each with those that may come next. A letter with other text behind it was typed.
var answerStarts = map[byte]string{'P': ">0123456789$!", ']': "0123456789", '_': "G"}

// answerFollows reports whether an answer of the terminal comes after the ESC.
func (e *Editor) answerFollows() bool {
	first, _ := e.bufIn.Peek(1)
	if len(first) == 0 || answerStarts[first[0]] == "" || e.bufIn.Buffered() < 2 && !e.src.waitMore(e.escWait) {
		return false
	}
	next, _ := e.bufIn.Peek(2)
	return len(next) == 2 && strings.IndexByte(answerStarts[next[0]], next[1]) >= 0
}

// readTerminalAnswer reads such an answer, up to its end. Nobody has typed it, so it is no
// key and no text.
func (e *Editor) readTerminalAnswer() (inputEvent, error) {
	_, _ = e.bufIn.Discard(1)
	var said []byte
	for e.bufIn.Buffered() > 0 || e.src.waitMore(pasteStall) {
		b, err := e.bufIn.ReadByte()
		if err != nil {
			return inputEvent{}, notAtEnd(err)
		}
		if b == '\a' || b == '\\' && len(said) > 0 && said[len(said)-1] == 0x1b {
			break
		}
		// The last byte is always kept, as it may begin the end.
		said = append(said[:min(len(said), maxTerminalAnswer-1)], b)
	}
	e.screen.backgroundSaid(string(said))
	if name, ok := strings.CutPrefix(string(said), ">|"); ok && e.onTerminal != nil {
		e.onTerminal(strings.TrimRight(name, "\x1b"))
	}
	return inputEvent{}, nil
}

func notAtEnd(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// altArrow reads a left or right arrow that is there already after the ESC: some terminals
// send that for Option and the arrow.
func (e *Editor) altArrow() keyKind {
	next, _ := e.bufIn.Peek(min(3, e.bufIn.Buffered()))
	kind := map[string]keyKind{"\x1b[C": keyWordRight, "\x1b[D": keyWordLeft}[string(next)]
	if kind != keyText {
		_, _ = e.bufIn.Discard(len(next))
	}
	return kind
}

// escAtEnd is the Esc key when nothing came after it but the end of the input.
func escAtEnd(err error) (inputEvent, error) {
	if errors.Is(err, io.EOF) {
		return inputEvent{kind: keyEscape}, nil
	}
	return inputEvent{}, err
}

// readControlSequence reads what follows ESC [.
func (e *Editor) readControlSequence() (inputEvent, error) {
	if e.screen.Active() {
		if next, err := e.bufIn.Peek(1); err == nil && next[0] == '<' {
			return e.readMouseReport()
		}
	}

	var read strings.Builder
	for range 16 {
		ch, err := e.bufIn.ReadByte()
		if err != nil {
			return e.cutOff("\x1b["+read.String(), err)
		}
		read.WriteByte(ch)
		if ch >= 0x40 && ch <= 0x7e {
			break
		}
	}

	seq := read.String()
	switch seq {
	case "M":
		return e.readX10Mouse()
	case "200~":
		return e.readBracketedPasteBody()
	}
	if kind, ok := sequenceKeys[seq]; ok {
		return inputEvent{kind: kind}, nil
	}
	if ev, ok := modifiedSequence(seq); ok {
		return ev, nil
	}
	return decodeModifiedKey(seq), nil
}

// kittyLockMods are Caps Lock and Num Lock in kitty's modifier bitmask.
const kittyLockMods = 64 | 128

// isKittyRelease reports whether a kitty modifier field marks a key-up event (:3).
func isKittyRelease(mods string) bool {
	_, ev, ok := strings.Cut(mods, ":")
	return ok && atoiPrefix(ev) == 3
}

// modifiedSequence matches Home and End with Ctrl (any other modifiers too), and the
// left and right arrow with Alt, Ctrl or Cmd, as xterm sends them ("1;5H", "4;5~", "1;3D").
func modifiedSequence(seq string) (inputEvent, bool) {
	key, mods, ok := strings.Cut(seq[:max(0, len(seq)-1)], ";")
	if !ok {
		return inputEvent{}, false
	}
	if isKittyRelease(mods) {
		return inputEvent{}, true
	}
	bits := (atoiPrefix(mods) - 1) &^ kittyLockMods
	ctrl, alt := bits&4 != 0, bits&2 != 0
	switch key += seq[len(seq)-1:]; {
	case ctrl && (key == "1H" || key == "1~" || key == "7~"):
		return inputEvent{kind: keyCtrlHome}, true
	case ctrl && (key == "1F" || key == "4~" || key == "8~"):
		return inputEvent{kind: keyCtrlEnd}, true
	case bits&8 != 0 && key == "1D":
		return inputEvent{kind: keyHome}, true
	case bits&8 != 0 && key == "1C":
		return inputEvent{kind: keyEnd}, true
	case (ctrl || alt) && key == "1D":
		return inputEvent{kind: keyWordLeft}, true
	case (ctrl || alt) && key == "1C":
		return inputEvent{kind: keyWordRight}, true
	case bits&8 != 0 && key == "3~":
		return inputEvent{kind: keyCtrlK}, true
	case (ctrl || alt) && key == "3~":
		return inputEvent{kind: keyWordOut}, true
	case bits&1 != 0 && key == "1Z":
		return inputEvent{kind: keyShiftTab}, true
	}
	return inputEvent{}, false
}

// parseModifiedKey extracts code and mods from kitty "code;mods u" or xterm
// "27;mods;code~". Key-up events (:3) return ok=false so they are ignored.
func parseModifiedKey(seq string) (code, mods int, ok bool) {
	switch {
	case strings.HasSuffix(seq, "u"):
		fields := strings.Split(strings.TrimSuffix(seq, "u"), ";")
		code, mods = atoiPrefix(fields[0]), 1
		if len(fields) > 1 {
			if isKittyRelease(fields[1]) {
				return 0, 0, false
			}
			mods = atoiPrefix(fields[1])
		}
	case strings.HasPrefix(seq, "27;") && strings.HasSuffix(seq, "~"):
		fields := strings.Split(strings.TrimSuffix(seq, "~"), ";")
		if len(fields) != 3 || isKittyRelease(fields[1]) {
			return 0, 0, false
		}
		mods, code = atoiPrefix(fields[1]), atoiPrefix(fields[2])
	default:
		return 0, 0, false
	}
	return code, mods, code > 0 && mods > 0
}

// decodeModifiedKey reads the two reports of a key with modifiers: kitty's
// "CSI code ; mods u" and xterm's "CSI 27 ; mods ; code ~". mods is 1 plus a
// bit set (1 shift, 2 alt, 4 ctrl, 8 cmd). Enter with any modifier is a line break;
// with kitty's protocol on, Esc and Ctrl+letter also arrive this way and map
// back to their legacy keys.
func decodeModifiedKey(seq string) inputEvent {
	code, mods, ok := parseModifiedKey(seq)
	if !ok {
		return inputEvent{}
	}
	bits := (mods - 1) &^ kittyLockMods
	ctrl := bits&4 != 0
	if code == kittyKeypadEnter {
		code = '\r'
	}
	if code >= privateUseFirst && code <= privateUseLast {
		return functionalKey(code, bits)
	}
	switch {
	case code == '\r' || code == '\n':
		if bits != 0 {
			return inputEvent{kind: keyNewline}
		}
		return inputEvent{kind: keyEnter}
	case code == 27:
		return inputEvent{kind: keyEscape}
	case reportedKeys[[2]int{code, bits}] != keyText:
		return inputEvent{kind: reportedKeys[[2]int{code, bits}]}
	case code == '\t':
		return inputEvent{kind: keyTab}
	case bits&(2|4) == 0 && (code == 127 || code == 8):
		return inputEvent{kind: keyBackspace}
	case ctrl && bits&(2|8) == 0 && (code >= 'a' && code <= 'z' || code >= 'A' && code <= 'Z'):
		return controlByteEvent(byte(code) & 0x1f)
	case bits&(2|4) != 0:
		return inputEvent{kind: altKeys[code]}
	case bits&^1 == 0 && code >= 0x20 && code != 0x7f && code <= unicode.MaxRune:
		return inputEvent{kind: keyText, text: typedText(string(rune(code)))}
	}
	return inputEvent{}
}

// functionalKey is one of kitty's functional keys: the keypad maps to what it stands
// for, every other one (F-keys, media keys, page up) is dropped.
func functionalKey(code, bits int) inputEvent {
	ev, ok := kittyKeypad[code]
	switch ctrl := bits&4 != 0; {
	case !ok || ev.kind == keyText && bits&^1 != 0:
		return inputEvent{}
	case ctrl && ev.kind == keyHome:
		ev.kind = keyCtrlHome
	case ctrl && ev.kind == keyEnd:
		ev.kind = keyCtrlEnd
	}
	return ev
}

// kitty's keyboard protocol reports keypad keys and other functional keys
// with codes in Unicode's private use area.
const (
	privateUseFirst  = 0xE000
	privateUseLast   = 0xF8FF
	kittyKeypadEnter = 57414
)

// kittyKeypad maps kitty's keypad key codes to the key or text they stand for.
var kittyKeypad = map[int]inputEvent{
	57399: {kind: keyText, text: "0"}, 57400: {kind: keyText, text: "1"},
	57401: {kind: keyText, text: "2"}, 57402: {kind: keyText, text: "3"},
	57403: {kind: keyText, text: "4"}, 57404: {kind: keyText, text: "5"},
	57405: {kind: keyText, text: "6"}, 57406: {kind: keyText, text: "7"},
	57407: {kind: keyText, text: "8"}, 57408: {kind: keyText, text: "9"},
	57409: {kind: keyText, text: "."}, 57410: {kind: keyText, text: "/"},
	57411: {kind: keyText, text: "*"}, 57412: {kind: keyText, text: "-"},
	57413: {kind: keyText, text: "+"}, 57415: {kind: keyText, text: "="},
	57416: {kind: keyText, text: ","},
	57417: {kind: keyLeft}, 57418: {kind: keyRight},
	57419: {kind: keyUp}, 57420: {kind: keyDown},
	57423: {kind: keyHome}, 57424: {kind: keyEnd},
	57426: {kind: keyDelete},
}
