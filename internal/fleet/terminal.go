package fleet

import (
	"io"
	"os"
	"sync"
)

const interruptByte = 0x03

// Terminal is the terminal of a background session. A session reads and draws
// on it as on a real one. What it draws goes to the terminal that is attached,
// and nowhere while there is none.
type Terminal struct {
	interrupts chan os.Signal

	mu     sync.Mutex
	typed  sync.Cond // there is input, or the terminal is closed
	input  []byte
	closed bool
	// raw says that Ctrl+C is a byte to read. Otherwise it interrupts, as the
	// kernel does it on a real terminal.
	raw        bool
	cols, rows int
	out        *outbox // nil while nobody is attached
}

// NewTerminal returns a terminal of an ordinary size.
func NewTerminal() *Terminal {
	t := &Terminal{interrupts: make(chan os.Signal, 1), cols: 100, rows: 30}
	t.typed.L = &t.mu
	return t
}

// Interrupts gets a signal for each Ctrl+C that is not a key.
func (t *Terminal) Interrupts() <-chan os.Signal { return t.interrupts }

// Read waits for what the attached user types.
func (t *Terminal) Read(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.input) == 0 && !t.closed {
		t.typed.Wait()
	}
	if len(t.input) == 0 {
		return 0, io.EOF
	}
	n := copy(p, t.input)
	t.input = t.input[n:]
	return n, nil
}

// Write never waits for the attached terminal, however slow it is.
func (t *Terminal) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.out != nil {
		t.out.add(frameOutput, p)
	}
	return len(p), nil
}

// Close ends the input.
func (t *Terminal) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.typed.Broadcast()
}

func (t *Terminal) IsTerminal() bool { return true }

func (t *Terminal) Size() (cols, rows int, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cols, t.rows, nil
}

func (t *Terminal) MakeRaw() (func(), error) { return t.setRaw(true), nil }

// MakeCbreak is how a terminal starts here: nothing is echoed, and Ctrl+C
// interrupts.
func (t *Terminal) MakeCbreak() (func(), error) { return t.setRaw(false), nil }

func (t *Terminal) setRaw(raw bool) (restore func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	before := t.raw
	t.raw = raw
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.raw = before
	}
}

func (t *Terminal) FlushInput() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(t.input)
	t.input = nil
	return n
}

// feed takes what the attached user typed.
func (t *Terminal) feed(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, b := range p {
		if b != interruptByte || t.raw {
			t.input = append(t.input, b)
			continue
		}
		t.Interrupt()
	}
	t.typed.Broadcast()
}

// Interrupt does what a Ctrl+C that is not a key does.
func (t *Terminal) Interrupt() {
	select {
	case t.interrupts <- os.Interrupt:
	default: // one waits already
	}
}

// Nudge types a key that has no meaning. An open dialog lays itself out for the
// size of the terminal when it gets a key, whatever it is.
func (t *Terminal) Nudge() { t.feed([]byte("\x1b[99~")) }

// EndPaste ends a paste that the terminal before may have left open when it went
// away. Otherwise it is no key.
func (t *Terminal) EndPaste() { t.feed([]byte("\x1b[201~")) }

// Escape is the key that leaves a menu.
func (t *Terminal) Escape() { t.feed([]byte("\x1b")) }

func (t *Terminal) resize(to size) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if to.Cols > 0 && to.Rows > 0 {
		t.cols, t.rows = min(to.Cols, 1000), min(to.Rows, 1000)
	}
}

// show sends what is drawn to out from now on, nil for nowhere. What was typed
// into the terminal before and not read is dropped: it was meant for what was
// on the screen then.
func (t *Terminal) show(out *outbox) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.out, t.input = out, nil
}
