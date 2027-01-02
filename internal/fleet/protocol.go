package fleet

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// protocolVersion changes with the meaning of any frame. A client and a session
// of different versions do not talk: the session goes on, and kode respawn starts
// it anew with the kode at hand.
const protocolVersion = 1

// A frame is its kind in one byte, the length of the rest in four, and the rest.
type frameKind byte

const (
	frameHello  frameKind = 'H' // client: hello as JSON, always first
	frameReply  frameKind = 'R' // session: reply as JSON, always first
	frameInput  frameKind = 'I' // client: what the user typed
	frameResize frameKind = 'Z' // client: size as JSON
	frameOutput frameKind = 'O' // session: what goes to the terminal
	frameLeave  frameKind = 'L' // session: it lets the terminal go, and why
	frameEvent  frameKind = 'E' // session: a Change as JSON, to who watches it
)

const maxFrame = 1 << 20

// What a client can ask for.
const (
	askAttach = "attach"
	askStop   = "stop"
	askLook   = "look" // there is something new in the inbox
	askYield  = "yield"
	// The two below came later. A session that does not know them says so.
	askWatch     = "watch"     // send the conversation, and what changes in it
	askInterrupt = "interrupt" // end the turn, not the session
	askMode      = "mode"      // work in the permission mode that Name says
	askModel     = "model"     // ask the model that Name says from now on
	askQuestion  = "question"  // send what the session currently asks the user

	unknownAsk = "unknown request " // begins what it says then
)

type hello struct {
	Version int    `json:"version"`
	Key     string `json:"key"`
	Ask     string `json:"ask"`
	Name    string `json:"name,omitempty"` // of the terminal, for others that try
	PID     int    `json:"pid,omitempty"`  // of the process that shows the session there
	size
}

type size struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

type reply struct {
	Version int    `json:"version"`
	Error   string `json:"error,omitempty"`
}

func writeFrame(w io.Writer, kind frameKind, body []byte) error {
	buf := make([]byte, 5, 5+len(body))
	buf[0] = byte(kind)
	binary.BigEndian.PutUint32(buf[1:], uint32(len(body)))
	_, err := w.Write(append(buf, body...))
	return err
}

func writeJSONFrame(w io.Writer, kind frameKind, v any) error {
	return writeFrame(w, kind, []byte(encode(v)))
}

func readFrame(r io.Reader) (frameKind, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > maxFrame {
		return 0, nil, fmt.Errorf("a frame of %d bytes is over the limit", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return frameKind(head[0]), body, nil
}

// readFirst reads the frame that has to come first into v.
func readFirst(r io.Reader, want frameKind, v any) error {
	kind, body, err := readFrame(r)
	switch {
	case err != nil:
		return err
	case kind != want:
		return fmt.Errorf("unexpected frame %q", kind)
	}
	return json.Unmarshal(body, v)
}
