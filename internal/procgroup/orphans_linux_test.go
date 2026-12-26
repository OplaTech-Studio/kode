//go:build linux

package procgroup_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// A grandchild that moved to its own session survives the process-group kill;
// kode, as child subreaper, inherits it and must kill it before Run returns.
func TestRunKillsDescendantsThatLeftTheProcessGroup(t *testing.T) {
	t.Parallel()

	res, err := procgroup.Run(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=detach"),
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Run detach: code=%d err=%v stderr=%q", res.ExitCode, err, res.Stderr)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(res.Stdout)))
	if err != nil {
		t.Fatalf("parse grandchild pid %q: %v", res.Stdout, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("detached grandchild %d outlived Run", pid)
		}
		time.Sleep(15 * time.Millisecond)
	}
}
