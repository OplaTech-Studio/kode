package procgroup_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestBackgroundHelperProcess(t *testing.T) {
	mode := os.Getenv("KODE_BG_HELPER_MODE")
	if mode == "" {
		return
	}

	switch mode {
	case "phased_output":
		_, _ = fmt.Fprintln(os.Stdout, "INFO boot ok")
		_, _ = fmt.Fprintln(os.Stderr, "WARN warm cache")
		time.Sleep(120 * time.Millisecond)
		_, _ = fmt.Fprintln(os.Stdout, "ERROR disk full")
		os.Exit(7)

	case "flood_stream":
		line := bytes.Repeat([]byte("A"), 1023)
		line = append(line, '\n')
		for i := range 256 {
			if i == 255 {
				_, _ = fmt.Fprintln(os.Stdout, "FINAL_TAIL_MARKER")
			} else {
				_, _ = os.Stdout.Write(line)
			}
		}
		os.Exit(0)

	case "spawn_grandchild_and_ignore_term":
		signal.Ignore(syscall.SIGTERM)
		child := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestBackgroundHelperProcess$")
		child.Env = append(os.Environ(), "KODE_BG_HELPER_MODE=ignore_term_child")
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "start child: %v\n", err)
			os.Exit(1)
		}
		_, _ = fmt.Fprintf(os.Stdout, "%d\n", child.Process.Pid)
		for {
			time.Sleep(time.Hour)
		}

	case "ignore_term_child":
		signal.Ignore(syscall.SIGTERM)
		for {
			time.Sleep(time.Hour)
		}

	case "status_fd_exit":
		_, _ = fmt.Fprintln(os.Stdout, "wrapped-out")
		status := os.NewFile(3, "status")
		_, _ = fmt.Fprint(status, "19\n")
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		time.Sleep(time.Hour)
	}
}

func TestStartBackgroundIncrementalReadTailAndNaturalExit(t *testing.T) {
	t.Parallel()

	turnCtx, cancelTurn := context.WithCancel(context.Background())
	bg, err := procgroup.StartBackground(turnCtx, procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestBackgroundHelperProcess$"},
		Env:  append(os.Environ(), "KODE_BG_HELPER_MODE=phased_output"),
	}, procgroup.BackgroundOptions{})
	if err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	t.Cleanup(func() { bg.Kill() })

	// Canceling the caller turn context must NOT kill a detached background process.
	cancelTurn()

	// Wait until initial lines appear.
	var cursor int64
	var firstChunk string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		data, next, dropped := bg.ReadSince(cursor)
		cursor = next
		if dropped != 0 {
			t.Fatalf("unexpected dropped bytes: %d", dropped)
		}
		firstChunk += string(data)
		if strings.Contains(firstChunk, "WARN warm cache") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(firstChunk, "INFO boot ok") || !strings.Contains(firstChunk, "WARN warm cache") {
		t.Fatalf("missing initial output in first poll: %q", firstChunk)
	}

	// Wait for natural exit and verify only incremental output is returned on the next read.
	select {
	case <-bg.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("background process did not exit in time")
	}

	st := bg.State()
	if st.Running || st.ExitCode != 7 || st.Killed || st.TimedOut {
		t.Fatalf("unexpected final state: %+v", st)
	}

	rest, next, dropped := bg.ReadSince(cursor)
	if dropped != 0 {
		t.Fatalf("unexpected dropped bytes: %d", dropped)
	}
	if strings.Contains(string(rest), "INFO boot ok") {
		t.Errorf("incremental ReadSince repeated already-consumed bytes: %q", rest)
	}
	if !strings.Contains(firstChunk+string(rest), "ERROR disk full") {
		t.Errorf("missing final line across incremental reads: first=%q rest=%q", firstChunk, rest)
	}
	if empty, next2, _ := bg.ReadSince(next); len(empty) != 0 || next2 != next {
		t.Errorf("expected empty read at EOF cursor, got %q (next=%d)", empty, next2)
	}

	tail, omitted := bg.Tail(32)
	if len(tail) > 32 || !strings.Contains(string(tail), "ERROR disk full") || omitted <= 0 {
		t.Errorf("unexpected Tail(32): tail=%q omitted=%d", tail, omitted)
	}
}

func TestStartBackgroundBoundsFloodAndReportsDroppedBytes(t *testing.T) {
	t.Parallel()

	const capBytes = 32 << 10 // 32 KiB ring cap for deterministic wrap testing
	bg, err := procgroup.StartBackground(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestBackgroundHelperProcess$"},
		Env:  append(os.Environ(), "KODE_BG_HELPER_MODE=flood_stream"),
	}, procgroup.BackgroundOptions{
		MaxOutputBytes: capBytes,
	})
	if err != nil {
		t.Fatalf("StartBackground flood: %v", err)
	}
	t.Cleanup(func() { bg.Kill() })

	select {
	case <-bg.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("flood process hung on stdout pipe instead of draining cleanly")
	}

	data, next, dropped := bg.ReadSince(0)
	if len(data) != capBytes {
		t.Fatalf("len(data) = %d, want exact ring cap %d", len(data), capBytes)
	}
	if dropped <= 0 || next != int64(len(data))+dropped {
		t.Fatalf("expected dropped > 0 and next == cap+dropped, got len=%d next=%d dropped=%d", len(data), next, dropped)
	}
	if !strings.Contains(string(data), "FINAL_TAIL_MARKER") {
		t.Errorf("ring buffer did not retain most recent output tail: %q", data[max(0, len(data)-128):])
	}
}

func TestStartBackgroundKillReapsGrandchildIgnoringSIGTERM(t *testing.T) {
	t.Parallel()

	bg, err := procgroup.StartBackground(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestBackgroundHelperProcess$"},
		Env:  append(os.Environ(), "KODE_BG_HELPER_MODE=spawn_grandchild_and_ignore_term"),
	}, procgroup.BackgroundOptions{})
	if err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	t.Cleanup(func() { bg.Kill() })

	var grandchildPID int
	var rawOut string
	var cursor int64
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		chunk, next, _ := bg.ReadSince(cursor)
		cursor = next
		rawOut += string(chunk)
		if nl := strings.IndexByte(rawOut, '\n'); nl >= 0 {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(rawOut[:nl]))
			if parseErr != nil {
				t.Fatalf("parse grandchild pid %q: %v", rawOut[:nl], parseErr)
			}
			grandchildPID = pid
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if grandchildPID <= 0 {
		t.Fatal("timed out waiting for grandchild pid")
	}
	if err := syscall.Kill(grandchildPID, 0); err != nil {
		t.Fatalf("expected grandchild %d alive before Kill: %v", grandchildPID, err)
	}

	st := bg.Kill()
	if st.Running || !st.Killed {
		t.Fatalf("expected killed non-running state, got %+v", st)
	}

	reapDeadline := time.Now().Add(2 * time.Second)
	for !errors.Is(syscall.Kill(grandchildPID, 0), syscall.ESRCH) {
		if time.Now().After(reapDeadline) {
			_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
			t.Fatalf("grandchild %d survived Background.Kill()", grandchildPID)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestStartBackgroundHonorsStatusFDWrapperExitCode(t *testing.T) {
	t.Parallel()

	bg, err := procgroup.StartBackground(context.Background(), procgroup.Spec{
		Path:     os.Args[0],
		Args:     []string{"-test.run=^TestBackgroundHelperProcess$"},
		Env:      append(os.Environ(), "KODE_BG_HELPER_MODE=status_fd_exit"),
		StatusFD: true,
	}, procgroup.BackgroundOptions{})
	if err != nil {
		t.Fatalf("StartBackground StatusFD: %v", err)
	}
	t.Cleanup(func() { bg.Kill() })

	select {
	case <-bg.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("status_fd_exit did not finish")
	}

	st := bg.State()
	if st.Running || st.ExitCode != 19 {
		t.Fatalf("StatusFD state = %+v, want Running=false ExitCode=19", st)
	}
	out, _, _ := bg.ReadSince(0)
	if !strings.Contains(string(out), "wrapped-out") {
		t.Errorf("missing output before StatusFD self-kill: %q", out)
	}
}
