package procgroup

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// unlockTerminal lets the other end of the terminal behind fd be opened, and returns its
// name: both ends have the same number.
func unlockTerminal(fd int) (name string, err error) {
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
		return "", err
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
		return "", err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("/dev/ttys%03d", unix.Minor(uint64(uint32(st.Rdev)))), nil
}
