//go:build linux

package ui

import (
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// openTestPTY returns a pseudo-terminal pair: writes to master arrive as typed keys on slave.
func openTestPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

// In the classic view the terminal drew what was typed ahead into the middle of the answer.
func TestNothingTypedDuringATurnIsDrawn(t *testing.T) {
	t.Parallel()
	master, slave := openTestPTY(t)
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

// ctrl+s switches the board to its columns, also while the lead is in a turn. There the terminal took it
// for the sign to hold back all output, and the window stood still until ctrl+q.
func TestCtrlSIsAKeyAndStopsNoOutput(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(tty *OSTerminal) (func(), error){
		"at the prompt":    (*OSTerminal).MakeRaw,
		"while kode works": (*OSTerminal).MakeCbreak,
		"and from there":   func(tty *OSTerminal) (func(), error) { _, _ = tty.MakeCbreak(); return tty.MakeRaw() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			master, slave := openTestPTY(t)
			before, err := term.GetState(int(slave.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := set(NewOSTerminal(slave, slave)); err != nil {
				t.Fatal(err)
			}
			if _, err := master.WriteString("\x13"); err != nil {
				t.Fatal(err)
			}
			wrote := make(chan error, 1)
			go func() { _, err := slave.WriteString("the columns"); wrote <- err }()
			select {
			case err := <-wrote:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				_, _ = master.WriteString("\x11") // ctrl+q, which lets it go on
				t.Fatal("the output stands still")
			}
			key := make([]byte, 4)
			if n, err := slave.Read(key); err != nil || string(key[:n]) != "\x13" {
				t.Errorf("kode gets %q, %v", key[:n], err)
			}
			if err := term.Restore(int(slave.Fd()), before); err != nil {
				t.Fatal(err)
			}
		})
	}
}
