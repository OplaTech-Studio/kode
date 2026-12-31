//go:build darwin && integration

package sandbox_test

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A command without network may open a unix socket in its temporary directory and talk to
// itself. No other socket is open to it, whatever leads there, and with the command goes
// what listened.
func TestUnixSocketsOnlyInTheTmpDir(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)
	// 103 bytes are little for the paths of a test.
	short, err := os.MkdirTemp("/private/tmp", "ks")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	f.policy.ProjectTmpDir = filepath.Join(short, "s")
	outside := filepath.Join(short, "agent")
	listener, err := new(net.ListenConfig).Listen(t.Context(), "unix", outside)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	dialer := net.Dialer{Timeout: time.Second}
	const socket = "zmodload zsh/net/socket\n"
	if res := f.sh(t, socket+`zsocket -l "$TMPDIR/own" && zsocket "$TMPDIR/own" && echo connected`); string(res.Stdout) != "connected\n" {
		t.Errorf("its own socket: %q %q", res.Stdout, res.Stderr)
	}
	for name, script := range map[string]string{
		"another program's":     `zsocket ` + outside,
		"through a link":        `ln -s ` + outside + ` "$TMPDIR/l"; zsocket "$TMPDIR/l"`,
		"through a hard link":   `ln ` + outside + ` "$TMPDIR/h"; zsocket "$TMPDIR/h"`,
		"through a linked dir":  `ln -s ` + short + ` "$TMPDIR/d"; zsocket "$TMPDIR/d/agent"`,
		"moved here":            `mv ` + outside + ` "$TMPDIR/m"; zsocket "$TMPDIR/m"`,
		"one in the repository": `zsocket -l ./repo.sock`,
		"one beside it":         `zsocket -l ` + filepath.Join(short, "new"),
	} {
		if res := f.sh(t, socket+script+` && echo connected`); strings.Contains(string(res.Stdout), "connected") {
			t.Errorf("%s: %q %q", name, res.Stdout, res.Stderr)
		}
	}
	// With network it reaches them, but for the daemons that start containers.
	f.policy.AllowNetwork = true
	reach := func() bool {
		return strings.Contains(string(f.sh(t, socket+`zsocket `+outside+` && echo connected`).Stdout), "connected")
	}
	if !reach() {
		t.Error("a command with network does not reach the socket of another program")
	}
	if f.policy.ClosedSockets = []string{short}; reach() {
		t.Error("a command with network reaches the socket of a container daemon")
	}
	f.policy.AllowNetwork = false
	if conn, err := dialer.DialContext(t.Context(), "unix", outside); err != nil {
		t.Errorf("the other program's socket is gone: %v", err)
	} else {
		_ = conn.Close()
	}

	if res := f.sh(t, socket+`(zsocket -l "$TMPDIR/left"; sleep 60) &!`+"\nuntil [[ -S $TMPDIR/left ]]; do sleep 0.05; done; echo up"); string(res.Stdout) != "up\n" {
		t.Fatalf("a server in the background: %q %q", res.Stdout, res.Stderr)
	}
	if conn, err := dialer.DialContext(t.Context(), "unix", filepath.Join(short, "s", "left")); err == nil {
		_ = conn.Close()
		t.Error("it still listens after its command")
	}
}
