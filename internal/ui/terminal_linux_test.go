//go:build linux

package ui

import (
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// In the classic view the terminal drew what was typed ahead into the middle of the answer.
func TestNothingTypedDuringATurnIsDrawn(t *testing.T) {
	t.Parallel()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = master.Close() }()
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slave.Close() }()

	restore, err := NewOSTerminal(slave, slave).QuietKeys()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := master.WriteString("ahead\n"); err != nil {
		t.Fatal(err)
	}
	for n := 0; n == 0; time.Sleep(time.Millisecond) { // the kernel takes it in its own time
		if n, err = unix.IoctlGetInt(int(slave.Fd()), unix.TIOCINQ); err != nil {
			t.Fatal(err)
		}
	}
	restore()
	if _, err := master.WriteString("!"); err != nil {
		t.Fatal(err)
	}
	drawn := make([]byte, 64)
	if n, err := master.Read(drawn); err != nil || string(drawn[:n]) != "!" {
		t.Errorf("the terminal drew %q, %v; want only what came after the turn", drawn[:n], err)
	}
}
