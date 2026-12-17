package ui

import "golang.org/x/sys/unix"

// flushTTYInput discards the terminal's unread input and reports how many
// bytes were queued. With the terminal in raw mode a half-typed line counts too.
func flushTTYInput(fd int) int {
	n, err := unix.IoctlGetInt(fd, unix.TIOCINQ)
	if err != nil {
		n = 0
	}
	_ = unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
	return n
}

const (
	ioctlGetTermios = unix.TCGETS
	ioctlSetTermios = unix.TCSETS
)

// posixVDisable turns a control character off (_POSIX_VDISABLE).
const posixVDisable = 0
