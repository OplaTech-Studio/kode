package procgroup

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// unlockTerminal lets the other end of the terminal behind fd be opened, and returns its name.
func unlockTerminal(fd int) (name string, err error) {
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		return "", err
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("/dev/pts/%d", n), nil
}
