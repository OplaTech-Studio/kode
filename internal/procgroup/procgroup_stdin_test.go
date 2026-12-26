package procgroup_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestRunFeedsStdinAndKillsHangingProcessGroup(t *testing.T) {
	t.Parallel()

	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("sh required: %v", err)
	}

	t.Run("passes Spec.Stdin bytes to child process", func(t *testing.T) {
		t.Parallel()
		want := `{"hook_event_name":"SessionStart","session_id":"s1"}`
		res, runErr := procgroup.Run(context.Background(), procgroup.Spec{
			Path:  shPath,
			Args:  []string{"-c", "cat"},
			Stdin: []byte(want),
		})
		if runErr != nil {
			t.Fatalf("Run: %v", runErr)
		}
		if res.ExitCode != 0 || string(res.Stdout) != want {
			t.Fatalf("got code=%d stdout=%q, want %q", res.ExitCode, string(res.Stdout), want)
		}
	})

	t.Run("nil Spec.Stdin reads immediate EOF from /dev/null", func(t *testing.T) {
		t.Parallel()
		res, runErr := procgroup.Run(context.Background(), procgroup.Spec{
			Path: shPath,
			Args: []string{"-c", "cat"},
		})
		if runErr != nil {
			t.Fatalf("Run: %v", runErr)
		}
		if res.ExitCode != 0 || len(res.Stdout) != 0 {
			t.Fatalf("got code=%d stdout=%q, want empty", res.ExitCode, string(res.Stdout))
		}
	})

	t.Run("timeout kills hanging process and backgrounded grandchild without orphan", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child.pid")
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		_, runErr := procgroup.Run(ctx, procgroup.Spec{
			Path: shPath,
			Args: []string{"-c", "sleep 60 & echo $! > child.pid; wait"},
			Dir:  dir,
		})
		if !errors.Is(runErr, context.DeadlineExceeded) {
			t.Fatalf("Run err = %v, want DeadlineExceeded", runErr)
		}

		raw, rErr := os.ReadFile(pidFile)
		if rErr == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 1 {
				deadline := time.Now().Add(30 * time.Second)
				for time.Now().Before(deadline) {
					if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("grandchild pid %d survived timeout reaping", pid)
			}
		}
	})
}
