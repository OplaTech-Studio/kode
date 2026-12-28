package ui

import (
	"errors"
	"io"
	"strings"
)

// maxMouseSeqBytes bounds an SGR mouse report: "[<b;x;yM".
const maxMouseSeqBytes = 32

// mouseEvent is a decoded mouse report at 1-based column x and row y: wheel
// -1 up or 1 down, or the left button's press, motion while held (drag) or
// release.
type mouseEvent struct {
	wheel                int
	press, drag, release bool
	move                 bool // without a button
	x, y                 int
}

// parseSGRMouse decodes the "b;x;y" of an SGR report ending in final ('M'
// press, 'm' release). Motion, other buttons and horizontal wheels decode to
// an event that does nothing.
func parseSGRMouse(params string, final byte) (mouseEvent, bool) {
	f := strings.Split(params, ";")
	if len(f) != 3 {
		return mouseEvent{}, false
	}
	for _, v := range f {
		if v == "" || strings.Trim(v, "0123456789") != "" {
			return mouseEvent{}, false
		}
	}
	return mouseFromButton(atoiPrefix(f[0]), atoiPrefix(f[1]), atoiPrefix(f[2]), final == 'm'), true
}

// mouseFromButton decodes a report's button code b at x, y; release marks a
// button going up (SGR's "m", or X10's button 3).
func mouseFromButton(b, x, y int, release bool) mouseEvent {
	m := mouseEvent{x: x, y: y}
	const shift, meta, ctrl, motion, wheel = 4, 8, 16, 32, 64
	btn := b &^ (shift | meta | ctrl)
	switch {
	case btn == motion:
		m.drag = true
	case btn == motion|3:
		m.move = true
	case btn&motion != 0:
	case btn == wheel:
		m.wheel = -1
	case btn == wheel+1:
		m.wheel = 1
	case btn == 0:
		m.press, m.release = !release, release
	case btn == 3 && release:
		// X10 reports a release without its button.
		m.release = true
	}
	return m
}

// readX10Mouse reads the three bytes of a mouse report in the old X10
// encoding, "ESC [ M" then button, column and row, each plus 32, which
// terminals without SGR reports (GNU screen, older PuTTY and mosh) send.
// They are raw bytes, never keys.
func (e *Editor) readX10Mouse() (inputEvent, error) {
	var raw [3]byte
	for i := range raw {
		b, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return inputEvent{kind: keyText}, nil
			}
			return inputEvent{}, err
		}
		raw[i] = b
	}
	b, x, y := int(raw[0])-32, int(raw[1])-32, int(raw[2])-32
	return e.mouseAt(mouseFromButton(b, x, y, b&3 == 3)), nil
}

// readMouseReport reads an SGR mouse report after "ESC [": "<b;x;y" and M or m.
func (e *Editor) readMouseReport() (inputEvent, error) {
	var seq []byte
	for len(seq) < maxMouseSeqBytes {
		ch, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return inputEvent{kind: keyText}, nil
			}
			return inputEvent{}, err
		}
		if ch == 'M' || ch == 'm' {
			if m, ok := parseSGRMouse(string(seq[1:]), ch); ok {
				return e.mouseAt(m), nil
			}
			break
		}
		seq = append(seq, ch)
	}
	return inputEvent{kind: keyText}, nil
}

// mouseAt is the event of m, whose column the terminal counts from its own edge
// and kode from where its rows begin. A press in the margin is one on the edge.
func (e *Editor) mouseAt(m mouseEvent) inputEvent {
	if in, ok := e.tty.(indenter); ok {
		m.x = max(1, m.x-in.indent())
	}
	return inputEvent{kind: keyMouse, mouse: m}
}
