//go:build integration

package procgroup

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestIntegrationDetachedChildGetsItsPayloadAndASessionOfItsOwn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	log, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.Repeat("s3cret ", 20_000) // more than a pipe holds
	pid, err := StartDetached(t.Context(), Spec{
		Path: "/bin/sh",
		Args: []string{"-c", `env; cat <&"$PAYLOAD_FD" | wc -c; ps -o ppid= -o tty= -p $$; if (: <&4) 2>/dev/null; then echo leaked; fi; exec sleep 30`},
		Dir:  dir,
		Env:  []string{"PATH=" + os.Getenv("PATH")},
	}, log, "PAYLOAD_FD", []byte(secret))
	_ = log.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-pid, syscall.SIGKILL) }()
	var said string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !strings.Contains(said, "140000"); time.Sleep(20 * time.Millisecond) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		said = string(raw)
	}
	if !strings.Contains(said, "140000") || strings.Contains(said, "s3cret") || strings.Contains(said, "leaked") {
		t.Errorf("the child said:\n%.2000s", said)
	}
	if sid, err := syscall.Getpgid(pid); sid != pid || err != nil {
		t.Errorf("process group %d of process %d, %v", sid, pid, err)
	}
	if _, err := Run(t.Context(), Spec{Path: "/bin/sh", Args: []string{"-c", "true"}}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("the end of another command ended the detached one: %v", err)
	}
}
