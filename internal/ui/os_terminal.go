package ui

import (
	"fmt"
	"io"
	"sync/atomic"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// OSTerminal implements Terminal against real OS file descriptors using golang.org/x/term.
type OSTerminal struct {
	*Margin
	inFD    int
	outFD   int
	hasInFD bool
}

// indentCols is the blank left and right of the fullscreen view: text at the very
// edge of a window is tiring to read. A terminal narrower than indentFrom needs
// all of its columns.
const (
	indentCols = 2
	indentFrom = 70
)

// Margin is the size of a terminal that can keep those columns free.
type Margin struct {
	full func() (cols, rows int, err error)
	on   atomic.Bool
}

// NewMargin takes the size of the whole terminal.
func NewMargin(full func() (cols, rows int, err error)) *Margin { return &Margin{full: full} }

// setIndent has Size leave out those columns from now on, so that everything is
// laid out between them. Who draws puts it behind the left ones.
func (m *Margin) setIndent(on bool) { m.on.Store(on) }

// indent is how many columns are left blank on the left now.
func (m *Margin) indent() int {
	if w, _, _ := m.full(); m.on.Load() && w >= indentFrom {
		return indentCols
	}
	return 0
}

// Size is what there is to draw in.
func (m *Margin) Size() (cols, rows int, err error) {
	cols, rows, err = m.full()
	return cols - 2*m.indent(), rows, err
}

// NewOSTerminal inspects in and out for OS file descriptors.
func NewOSTerminal(in io.Reader, out io.Writer) *OSTerminal {
	t := &OSTerminal{inFD: -1, outFD: -1}
	t.Margin = NewMargin(t.fullSize)
	if f, ok := in.(interface{ Fd() uintptr }); ok {
		t.inFD = int(f.Fd())
		t.hasInFD = true
	}
	if f, ok := out.(interface{ Fd() uintptr }); ok {
		t.outFD = int(f.Fd())
	}
	return t
}

func (t *OSTerminal) IsTerminal() bool {
	return t.hasInFD && term.IsTerminal(t.inFD)
}

// Name is the path of the terminal, or "another terminal" where the system does
// not tell.
func (t *OSTerminal) Name() string {
	var st unix.Stat_t
	if t.inFD >= 0 && unix.Fstat(t.inFD, &st) == nil {
		n := unix.Minor(uint64(st.Rdev))
		for _, path := range []string{fmt.Sprintf("/dev/ttys%03d", n), fmt.Sprintf("/dev/pts/%d", n)} {
			var at unix.Stat_t
			if unix.Stat(path, &at) == nil && at.Rdev == st.Rdev {
				return path
			}
		}
	}
	return "another terminal"
}

func (t *OSTerminal) MakeRaw() (func(), error) {
	if !t.hasInFD {
		return func() { /* there is no terminal to make raw */ }, nil
	}
	state, err := term.MakeRaw(t.inFD)
	if err != nil {
		return nil, err
	}
	return func() { _ = term.Restore(t.inFD, state) }, nil
}

// MakeCbreak turns off line buffering, echo and extended input processing but
// keeps signals, so Ctrl+C still interrupts a turn while fullscreen reads the
// mouse in the background.
func (t *OSTerminal) MakeCbreak() (func(), error) {
	if !t.IsTerminal() {
		return func() { /* there is no terminal to make cbreak */ }, nil
	}
	old, err := unix.IoctlGetTermios(t.inFD, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	st := *old
	st.Lflag &^= unix.ECHO | unix.ICANON | unix.IEXTEN
	st.Iflag &^= unix.ICRNL // Enter stays \r, and ctrl+j is \n
	st.Iflag &^= unix.IXON  // ctrl+s is a key, and does not hold back what is drawn until ctrl+q
	st.Cc[unix.VMIN], st.Cc[unix.VTIME] = 1, 0
	// Ctrl+\ arrives as a key that does nothing instead of SIGQUIT, which
	// would end kode with the terminal left in this mode.
	st.Cc[unix.VQUIT] = posixVDisable
	// A paste can hold these bytes too. Ctrl+Z is read as a key outside one,
	// and Ctrl+C interrupts without dropping the paste's start from the queue.
	st.Cc[unix.VSUSP] = posixVDisable
	st.Lflag |= unix.NOFLSH
	if err := unix.IoctlSetTermios(t.inFD, ioctlSetTermios, &st); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(t.inFD, ioctlSetTermios, old) }, nil
}

// QuietKeys keeps the terminal from drawing into the output while a turn runs with it in its normal
// mode (classic renderer): what is typed ahead, which the next prompt shows, and on macOS the status
// line of the kernel for ctrl+t. Signals and line editing stay. The returned func puts both back.
func (t *OSTerminal) QuietKeys() (func(), error) {
	if !t.IsTerminal() {
		return func() { /* there is no terminal whose keys to quiet */ }, nil
	}
	st, err := unix.IoctlGetTermios(t.inFD, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	echo := st.Lflag & unix.ECHO
	st.Lflag &^= unix.ECHO
	putBack := quietStatusChar(st)
	if err := unix.IoctlSetTermios(t.inFD, ioctlSetTermios, st); err != nil {
		return nil, err
	}
	return func() {
		// Put back only what was changed: a dialog may have changed the
		// mode in between and restored it already.
		if cur, gErr := unix.IoctlGetTermios(t.inFD, ioctlGetTermios); gErr == nil {
			cur.Lflag |= echo
			putBack(cur)
			_ = unix.IoctlSetTermios(t.inFD, ioctlSetTermios, cur)
		}
	}, nil
}

// SaveState records the terminal's current mode and returns what puts it back.
func (t *OSTerminal) SaveState() (func(), error) {
	if !t.IsTerminal() {
		return func() { /* there is no terminal mode to put back */ }, nil
	}
	old, err := unix.IoctlGetTermios(t.inFD, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(t.inFD, ioctlSetTermios, old) }, nil
}

// FlushInput discards unread terminal input (TIOCFLUSH on darwin, TCFLSH on linux).
func (t *OSTerminal) FlushInput() int {
	if !t.IsTerminal() {
		return 0
	}
	return flushTTYInput(t.inFD)
}

func (t *OSTerminal) fullSize() (cols, rows int, err error) {
	fd := t.outFD
	if fd < 0 {
		fd = t.inFD
	}
	if fd < 0 {
		return defaultTermWidth, 24, nil
	}
	w, h, err := term.GetSize(fd)
	if err != nil || w <= 0 {
		return defaultTermWidth, 24, err
	}
	return w, h, nil
}
