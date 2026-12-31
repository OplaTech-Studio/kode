//go:build linux

package procgroup_test

import (
	"bufio"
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
	waitGone(t, pid)
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("detached grandchild %d outlived its command", pid)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// The daemon that a build started lives as long as the build, whatever else ends meanwhile.
func TestACommandThatEndsLeavesTheDaemonOfAnotherAlone(t *testing.T) {
	t.Parallel()
	build, err := procgroup.Start(t.Context(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=daemon_and_stay"),
	})
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(build.Stdout()).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("the pid of the daemon: %q", line)
	}
	for range 3 {
		res, err := procgroup.Run(t.Context(), procgroup.Spec{
			Path: os.Args[0],
			Args: []string{"-test.run=^TestHelperProcess$"},
			Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=echo"),
		})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("a command beside it: %+v, %v", res, err)
		}
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("the daemon of the build that still runs: %v", err)
	}
	_ = build.Stdin().Close()
	if code, err := build.Wait(); code != 0 || err != nil {
		t.Errorf("the build ends with %d, %v", code, err)
	}
	waitGone(t, pid)
}
