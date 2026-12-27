//go:build integration

package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func init() { testCommands["try-sockets"] = trySockets }

// trySockets runs in the sandbox and prints what each kind of socket gives: "ok",
// or the error.
func trySockets(args []string) error {
	unixAddr, udpAddr := args[0], args[1]
	open := func(domain, kind, protocol int) error {
		fd, err := syscall.Socket(domain, kind, protocol)
		if err == nil {
			_ = syscall.Close(fd)
		}
		return err
	}
	dial := func(network, addr string) error {
		c, err := new(net.Dialer).DialContext(context.Background(), network, addr)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		_, err = c.Write([]byte("hello"))
		return err
	}
	const (
		vsock, multipathTCP = 40, 262
		ioURingSetup        = 425
	)
	var printed []error
	for name, try := range map[string]func() error{
		"unix":          func() error { return dial("unix", unixAddr) },
		"udp":           func() error { return dial("udp", udpAddr) },
		"multipath tcp": func() error { return open(syscall.AF_INET, syscall.SOCK_STREAM, multipathTCP) },
		"vsock":         func() error { return open(vsock, syscall.SOCK_STREAM, 0) },
		"io_uring": func() error {
			_, _, errno := syscall.RawSyscall(ioURingSetup, 1, 0, 0)
			if errno == syscall.EFAULT { // the kernel took the call and looked at its arguments
				return nil
			}
			return errno
		},
		"tcp socket": func() error { return open(syscall.AF_INET6, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0) },
		"interfaces": func() error { _, err := net.Interfaces(); return err },
		"socketpair": func() error { _, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0); return err },
	} {
		result := "ok"
		if err := try(); err != nil {
			result = err.Error()
		}
		_, err := fmt.Printf("%s: %s\n", name, result)
		printed = append(printed, err)
	}
	return errors.Join(printed...)
}

// A command without network reaches no program outside the sandbox: neither by UDP
// nor at a unix socket, where ssh-agent, D-Bus and Docker listen.
func TestSocketsOfACommandWithoutNetworkOnLinux(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	box := newLinuxBox(t, nil)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	unixLn, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(outside, "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unixLn.Close() }()
	udpLn, err := new(net.ListenConfig).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpLn.Close() }()

	for _, network := range []bool{false, true} {
		policy := box.policy
		policy.AllowNetwork = network
		spec, err := sandbox.Wrap(t.Context(), self, procgroup.Spec{
			Path: self, Args: []string{"try-sockets", unixLn.Addr().String(), udpLn.LocalAddr().String()}, Dir: policy.WorktreeRoot, Env: os.Environ(),
		}, policy)
		if err != nil {
			t.Fatal(err)
		}
		res, err := procgroup.Run(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for line := range strings.Lines(string(res.Stdout)) {
			name, result, _ := strings.Cut(strings.TrimSpace(line), ": ")
			got[name] = result
		}
		for _, name := range []string{"tcp socket", "interfaces", "socketpair"} {
			if got[name] != "ok" {
				t.Errorf("network %v, %s: %q %s", network, name, got[name], res.Stderr)
			}
		}
		for _, name := range []string{"unix", "udp"} {
			if refused := strings.Contains(got[name], "permission denied"); refused == network {
				t.Errorf("network %v, %s: %q", network, name, got[name])
			}
		}
		for _, name := range []string{"multipath tcp", "vsock", "io_uring"} {
			if !network && !strings.Contains(got[name], "permission denied") {
				t.Errorf("without network, %s: %q", name, got[name])
			}
		}
	}
}
