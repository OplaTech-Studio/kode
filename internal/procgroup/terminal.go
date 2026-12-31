package procgroup

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Terminal is a pseudo-terminal for one child. The child has the one end as its
// standard streams and as its controlling terminal; kode reads and writes the other.
type Terminal struct {
	name          string
	master, child *os.File

	mu     sync.Mutex
	closed bool
}

// OpenTerminal makes a terminal of the given size.
func OpenTerminal(cols, rows int) (*Terminal, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("open a pseudo-terminal: %w", err)
	}
	t, fd := &Terminal{master: master}, int(master.Fd())
	if t.name, err = unlockTerminal(fd); err == nil {
		t.child, err = os.OpenFile(t.name, os.O_RDWR|unix.O_NOCTTY, 0)
	}
	if err == nil { // macOS knows no size before the other end is open
		err = unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: uint16(rows)})
	}
	if err != nil {
		t.Close()
		return nil, fmt.Errorf("open a pseudo-terminal: %w", err)
	}
	return t, nil
}

// Name is the device that the child has as its terminal, such as /dev/ttys012.
func (t *Terminal) Name() string { return t.name }

// Write types into the terminal.
func (t *Terminal) Write(p []byte) (int, error) { return t.master.Write(p) }

// Close ends the terminal for both sides.
func (t *Terminal) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	_ = t.master.Close()
	if t.child != nil {
		_ = t.child.Close()
	}
}

// attach gives cmd the child's end. The child leads a session already.
func (t *Terminal) attach(cmd *exec.Cmd) {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = t.child, t.child, t.child
	cmd.SysProcAttr.Setctty = true
	cmd.SysProcAttr.Ctty = 0
}

// started lets go of the child's end, which the child has now, and hands what it writes
// to out until nobody has that end any more.
func (t *Terminal) started(out func([]byte)) (read <-chan struct{}) {
	_ = t.child.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 32<<10)
		for {
			n, err := t.master.Read(buf)
			if n > 0 {
				out(buf[:n])
			}
			if err != nil { // Linux says EIO at the end, and macOS EOF
				return
			}
		}
	}()
	return done
}

// lastOutput is how long is waited for what a child wrote right before it ended.
const lastOutput = time.Second

func (t *Terminal) finish(read <-chan struct{}) {
	select {
	case <-read:
	case <-time.After(lastOutput): // somebody else has the other end still
	}
	t.Close()
}
