//go:build integration

package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func init() { testCommands["serve-and-dial"] = serveAndDial }

// serveAndDial opens ports as a test does, connects to them, and then to addresses
// outside, in args.
func serveAndDial(args []string) error {
	dialer, ctx := new(net.Dialer), context.Background()
	var errs []error
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0"} {
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		go func() {
			if c, err := ln.Accept(); err == nil {
				_, _ = c.Write([]byte("x"))
			}
		}()
		c, err := dialer.DialContext(ctx, "tcp", ln.Addr().String())
		if err == nil {
			_, err = c.Read(make([]byte, 1))
		}
		errs = append(errs, err)
	}
	pc, err := new(net.ListenConfig).ListenPacket(ctx, "udp", "127.0.0.1:0")
	if err == nil {
		_, err = pc.WriteTo([]byte("x"), pc.LocalAddr())
	}
	if err := errors.Join(append(errs, err)...); err != nil {
		fmt.Println("own ports:", err)
	} else {
		fmt.Println("own ports: ok")
	}
	for _, addr := range args {
		_, err := dialer.DialContext(ctx, "tcp", addr)
		fmt.Printf("%s: %v\n", addr, err)
	}
	return nil
}

// A test in a command without network opens a port and connects to it, and reaches
// neither a server of this machine nor the internet.
func TestACommandWithoutNetworkHasALoopbackOfItsOwn(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outside, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outside.Close() }()
	policy := newLinuxBox(t, nil).policy
	policy.PrivateLoopback = true
	spec, err := sandbox.Wrap(t.Context(), self, procgroup.Spec{
		Path: self, Args: []string{"serve-and-dial", outside.Addr().String(), "192.0.2.1:80"}, Dir: policy.WorktreeRoot, Env: os.Environ(),
	}, policy)
	if err != nil {
		t.Fatal(err)
	}
	res, err := procgroup.Run(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("mounts of its own %v, a network of its own %v", spec.OwnMounts, spec.OwnNetwork)
	out := string(res.Stdout) + string(res.Stderr)
	if spec.OwnNetwork != strings.Contains(out, "own ports: ok") {
		t.Errorf("with a network of its own %v it says:\n%s", spec.OwnNetwork, out)
	}
	if strings.Contains(out, "<nil>") {
		t.Errorf("it reached something outside:\n%s", out)
	}
	if spec.OwnMounts && os.Getuid() != 0 && !spec.OwnNetwork {
		t.Error("this system lets a command mount, and gives it no loopback")
	}
}
