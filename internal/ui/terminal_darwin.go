package ui

import "golang.org/x/sys/unix"

// fionread is FIONREAD from <sys/filio.h>; x/sys/unix does not export it for darwin.
const fionread = 0x4004667f

// flushTTYInput discards the terminal's unread input and reports how many
// bytes were queued. With the terminal in raw mode a half-typed line counts too.
func flushTTYInput(fd int) int {
	n, err := unix.IoctlGetInt(fd, fionread)
	if err != nil {
		n = 0
	}
	// TIOCFLUSH takes FREAD, which has the same value as TCIFLUSH.
	_ = unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, unix.TCIFLUSH)
	return n
}

const (
	ioctlGetTermios = unix.TIOCGETA
	ioctlSetTermios = unix.TIOCSETA
)

// posixVDisable turns a control character off (_POSIX_VDISABLE).
const posixVDisable = 0xff

// quietStatusChar turns off VSTATUS (ctrl+t) and the kernel's status line
// (NOKERNINFO) in st and returns what puts both back.
func quietStatusChar(st *unix.Termios) (putBack func(*unix.Termios), changed bool) {
	oldChar, oldKernInfo := st.Cc[unix.VSTATUS], st.Lflag&unix.NOKERNINFO
	st.Cc[unix.VSTATUS] = posixVDisable
	st.Lflag |= unix.NOKERNINFO
	return func(cur *unix.Termios) {
		cur.Cc[unix.VSTATUS] = oldChar
		cur.Lflag = cur.Lflag&^unix.NOKERNINFO | oldKernInfo
	}, true
}
