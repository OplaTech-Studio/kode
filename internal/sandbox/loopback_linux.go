package sandbox

import (
	"context"
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

// probeLoopback makes the helper try whether it may have a network of its own.
const probeLoopback = "loopback?"

var (
	// probes are what the helper tries when it is asked to, and does nothing else.
	probes = map[string]func() error{probeMounts: tryMounts, probeLoopback: raiseLoopback}

	loopbackOnce  sync.Once
	loopbackWorks bool
)

// loopbackAllowed reports whether a child of kode may have a network of its own. It
// starts selfExe to find out, once.
func loopbackAllowed(ctx context.Context, selfExe string) bool {
	loopbackOnce.Do(func() { loopbackWorks = tryHelper(ctx, selfExe, probeLoopback, true) })
	return loopbackWorks
}

// raiseLoopback brings up the loopback device of a network that has nothing else.
func raiseLoopback() error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open a socket for the loopback: %w", err)
	}
	defer func() { _ = syscall.Close(fd) }()
	req := struct { // struct ifreq
		name  [syscall.IFNAMSIZ]byte
		flags uint16
		_     [22]byte
	}{flags: syscall.IFF_UP}
	copy(req.name[:], "lo")
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCSIFFLAGS, uintptr(unsafe.Pointer(&req))); errno != 0 {
		return fmt.Errorf("bring the loopback up: %w", errno)
	}
	return nil
}
