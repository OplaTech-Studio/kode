//go:build integration

package procgroup_test

import (
	"bufio"
	"context"
	"errors"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestZshProcessGroupTerminationKillsGrandchild(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proc, err := procgroup.Start(ctx, procgroup.Spec{
		Path: "zsh",
		Args: []string{"-c", "sleep 60 & echo $!; wait"},
	})
	if err != nil {
		t.Fatalf("Start zsh: %v", err)
	}

	line, err := bufio.NewReader(proc.Stdout()).ReadString('\n')
	if err != nil {
		t.Fatalf("read sleep pid: %v", err)
	}
	sleepPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("parse sleep pid %q: %v", line, err)
	}

	cancel()
	_, _ = proc.Wait()

	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(sleepPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(sleepPID, syscall.SIGKILL)
			t.Fatalf("zsh grandchild sleep pid %d survived context cancellation", sleepPID)
		}
		time.Sleep(15 * time.Millisecond)
	}
}
