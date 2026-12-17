package procgroup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// ReexecSelf replaces the running process with a fresh start of its own
// binary: same PID and argv, environment env plus fdEnv=<n>, where descriptor
// n is open for reading and holds payload. Run it before any other goroutine
// starts processes or opens files. It returns only when the exec did not
// happen, leaving nothing behind.
//
// payload travels through a pipe, closed for writing before the exec, so it
// never touches the disk; when the pipe buffer cannot take it all at once it
// goes into an unlinked 0600 file in a private temporary directory instead.
func ReexecSelf(env []string, fdEnv string, payload []byte) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate own executable: %w", err)
	}
	fd, err := payloadFD(payload)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	// Every descriptor Go opens is close-on-exec; this one must survive.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		return fmt.Errorf("keep descriptor across exec: %w", err)
	}
	env = append(env[:len(env):len(env)], fdEnv+"="+strconv.Itoa(fd))
	if err := syscall.Exec(exe, os.Args, env); err != nil {
		return fmt.Errorf("re-exec %s: %w", exe, err)
	}
	return nil
}

// payloadFD returns a descriptor reading payload from its start.
func payloadFD(payload []byte) (int, error) {
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		return -1, fmt.Errorf("pipe: %w", err)
	}
	r, w := p[0], p[1]
	// Non-blocking, so a payload larger than the pipe buffer fails here
	// instead of blocking a write nobody will read until after the exec.
	n, err := -1, syscall.SetNonblock(w, true)
	if err == nil {
		n, err = syscall.Write(w, payload)
	}
	_ = syscall.Close(w)
	if err == nil && n == len(payload) {
		return r, nil
	}
	_ = syscall.Close(r)
	return payloadFile(payload)
}

func payloadFile(payload []byte) (int, error) {
	dir, err := os.MkdirTemp("", "kode-reexec-")
	if err != nil {
		return -1, fmt.Errorf("private temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "payload")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return -1, fmt.Errorf("payload file: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := os.Remove(path); err != nil {
		return -1, fmt.Errorf("unlink payload file: %w", err)
	}
	if _, err := f.Write(payload); err != nil {
		return -1, fmt.Errorf("write payload file: %w", err)
	}
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		return -1, fmt.Errorf("dup payload file: %w", err)
	}
	// The duplicate shares the file offset, now at the end.
	if _, err := syscall.Seek(fd, 0, 0); err != nil {
		_ = syscall.Close(fd)
		return -1, fmt.Errorf("rewind payload file: %w", err)
	}
	return fd, nil
}

// ReadInheritedFD reads at most maxBytes from descriptor fd, which ReexecSelf
// handed to this process, and closes it. Anything but a pipe or a regular file
// above stderr, or more than maxBytes, is an error.
func ReadInheritedFD(fd, maxBytes int) ([]byte, error) {
	if fd <= 2 {
		return nil, fmt.Errorf("descriptor %d is not an inherited payload", fd)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("inherited descriptor %d: %w", fd, err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if typ := st.Mode & syscall.S_IFMT; typ != syscall.S_IFIFO && typ != syscall.S_IFREG {
		return nil, fmt.Errorf("inherited descriptor %d is neither a pipe nor a file", fd)
	}
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 4096)
	for {
		n, err := syscall.Read(fd, chunk)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case err != nil:
			return nil, fmt.Errorf("read inherited descriptor %d: %w", fd, err)
		case n == 0:
			return buf, nil
		}
		if len(buf)+n > maxBytes {
			return nil, fmt.Errorf("inherited descriptor %d holds more than %d bytes", fd, maxBytes)
		}
		buf = append(buf, chunk[:n]...)
	}
}
