package procgroup_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestDetachedHelperProcess(t *testing.T) {
	mode := os.Getenv("KODE_DETACHED_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "echo":
		_, _ = fmt.Fprint(os.Stdout, "detached ok")
		os.Exit(0)
	case "payload":
		fd, err := strconv.Atoi(os.Getenv("KODE_TEST_PAYLOAD"))
		if err != nil {
			_, _ = fmt.Fprint(os.Stderr, err)
			os.Exit(1)
		}
		data, err := procgroup.ReadInheritedFD(fd, 4096)
		if err != nil {
			_, _ = fmt.Fprint(os.Stderr, err)
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(data)
		os.Exit(0)
	}
}

func readPipeUntilChildExits(t *testing.T, r io.Reader) string {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(r)
		done <- result{data, err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("read log: %v", res.err)
		}
		return string(res.data)
	case <-time.After(10 * time.Second):
		t.Fatal("detached child did not finish")
		return ""
	}
}

func TestStartDetachedRunsWithLogAndInheritedPayload(t *testing.T) {
	t.Run("writes to the log even after ctx ended", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		pid, err := procgroup.StartDetached(ctx, procgroup.Spec{
			Path: os.Args[0],
			Args: []string{"-test.run=^TestDetachedHelperProcess$"},
			Env:  append(os.Environ(), "KODE_DETACHED_HELPER_MODE=echo"),
		}, w, "KODE_TEST_PAYLOAD", nil)
		_ = w.Close()
		if err != nil {
			t.Fatalf("StartDetached: %v", err)
		}
		t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		if pid <= 0 {
			t.Errorf("pid = %d", pid)
		}
		if got := readPipeUntilChildExits(t, r); got != "detached ok" {
			t.Errorf("log = %q, want detached ok", got)
		}
	})
	t.Run("delivers the payload through its descriptor", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		payload := []byte("payload for the detached child")
		pid, err := procgroup.StartDetached(t.Context(), procgroup.Spec{
			Path: os.Args[0],
			Args: []string{"-test.run=^TestDetachedHelperProcess$"},
			Env:  append(os.Environ(), "KODE_DETACHED_HELPER_MODE=payload"),
		}, w, "KODE_TEST_PAYLOAD", payload)
		_ = w.Close()
		if err != nil {
			t.Fatalf("StartDetached: %v", err)
		}
		t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		if got := readPipeUntilChildExits(t, r); got != string(payload) {
			t.Errorf("child read %q, want %q", got, payload)
		}
	})
	t.Run("reports a program that cannot start", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(); _ = w.Close() }()
		pid, err := procgroup.StartDetached(t.Context(), procgroup.Spec{
			Path: os.Args[0], Dir: filepath.Join(t.TempDir(), "missing-dir"),
		}, w, "KODE_TEST_PAYLOAD", nil)
		if err == nil || pid != 0 {
			t.Errorf("StartDetached of missing program = %d, %v", pid, err)
		}
	})
}

func TestReexecHelperProcess(t *testing.T) {
	if os.Getenv("KODE_REEXEC_STAGE") == "" {
		if os.Getenv("KODE_REEXEC_HELPER_MODE") == "" {
			return
		}
		env := append(os.Environ(), "KODE_REEXEC_STAGE=child")
		if err := procgroup.ReexecSelf(env, "KODE_TEST_PAYLOAD", []byte("secret value")); err != nil {
			_, _ = fmt.Fprint(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	fd, err := strconv.Atoi(os.Getenv("KODE_TEST_PAYLOAD"))
	if err != nil {
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}
	data, err := procgroup.ReadInheritedFD(fd, 4096)
	if err != nil {
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}
	_, _ = fmt.Fprintf(os.Stdout, "got:%s", data)
	os.Exit(0)
}

func TestReexecSelfKeepsThePayloadOffTheEnvironment(t *testing.T) {
	t.Parallel()
	res, err := procgroup.Run(t.Context(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestReexecHelperProcess$"},
		Env:  append(os.Environ(), "KODE_REEXEC_HELPER_MODE=parent"),
	})
	if err != nil {
		t.Fatalf("Run reexec helper: %v", err)
	}
	if res.ExitCode != 0 || string(res.Stdout) != "got:secret value" {
		t.Fatalf("reexec helper = code %d stdout %q stderr %q", res.ExitCode, res.Stdout, res.Stderr)
	}
}

func writeFile(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), name)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestRunAttachedUsesGivenStreamsAndReportsExit(t *testing.T) {
	t.Parallel()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out := writeFile(t, "out")
	errOut := writeFile(t, "err")
	code, err := procgroup.RunAttached(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=echo"),
	}, in, out, errOut)
	nameOut, nameErr := out.Name(), errOut.Name()
	_ = out.Close()
	_ = errOut.Close()
	if err != nil || code != 0 {
		t.Fatalf("RunAttached echo = %d, %v", code, err)
	}
	if got, _ := os.ReadFile(nameOut); string(got) != "out-ok" {
		t.Errorf("stdout = %q", got)
	}
	if got, _ := os.ReadFile(nameErr); string(got) != "err-ok" {
		t.Errorf("stderr = %q", got)
	}

	out = writeFile(t, "out42")
	errOut = writeFile(t, "err42")
	code, err = procgroup.RunAttached(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=exit42"),
	}, in, out, errOut)
	_ = out.Close()
	_ = errOut.Close()
	if err != nil || code != 42 {
		t.Errorf("RunAttached exit42 = %d, %v", code, err)
	}
}

func TestRunAttachedRefusesBadLaunchAndStopsOnCancel(t *testing.T) {
	t.Parallel()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out := writeFile(t, "out")
	defer func() { _ = out.Close() }()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if code, err := procgroup.RunAttached(canceled, procgroup.Spec{Path: os.Args[0]}, in, out, out); !errors.Is(err, context.Canceled) || code != 0 {
		t.Errorf("already canceled RunAttached = %d, %v", code, err)
	}
	if code, err := procgroup.RunAttached(t.Context(), procgroup.Spec{Path: os.Args[0], Dir: filepath.Join(t.TempDir(), "missing-dir")}, in, out, out); err == nil || code != 0 {
		t.Errorf("bad directory RunAttached = %d, %v", code, err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	code, err := procgroup.RunAttached(ctx, procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=sleep_forever"),
	}, in, out, out)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timed out RunAttached = %d, %v", code, err)
	}
}

func TestStartAndBackgroundRefuseBadLaunches(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := procgroup.Start(t.Context(), procgroup.Spec{
		Path:       os.Args[0],
		Args:       []string{"-test.run=^TestHelperProcess$"},
		StatusFD:   true,
		ExtraFiles: []*os.File{w},
	}); err == nil {
		t.Fatal("Start accepted StatusFD with ExtraFiles")
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("Start left ExtraFiles open after refusing the launch")
	}

	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Close() }()
	if _, err := procgroup.StartBackground(t.Context(), procgroup.Spec{
		Path:       os.Args[0],
		Args:       []string{"-test.run=^TestHelperProcess$"},
		StatusFD:   true,
		ExtraFiles: []*os.File{w2},
	}, procgroup.BackgroundOptions{}); err == nil {
		t.Fatal("StartBackground accepted StatusFD with ExtraFiles")
	}
	if _, err := w2.Write([]byte("x")); err == nil {
		t.Fatal("StartBackground left ExtraFiles open after refusing the launch")
	}

	missingDir := filepath.Join(t.TempDir(), "missing-dir")
	if _, err := procgroup.Start(t.Context(), procgroup.Spec{Path: os.Args[0], Dir: missingDir}); err == nil {
		t.Error("Start launched in a missing directory")
	}
	if _, err := procgroup.StartBackground(t.Context(), procgroup.Spec{Path: os.Args[0], Dir: missingDir}, procgroup.BackgroundOptions{}); err == nil {
		t.Error("StartBackground launched in a missing directory")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := procgroup.Start(ctx, procgroup.Spec{Path: os.Args[0]}); !errors.Is(err, context.Canceled) {
		t.Errorf("Start with canceled ctx = %v", err)
	}
	if _, err := procgroup.StartBackground(ctx, procgroup.Spec{Path: os.Args[0]}, procgroup.BackgroundOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("StartBackground with canceled ctx = %v", err)
	}
}

func waitDone(t *testing.T, bg *procgroup.Background) {
	t.Helper()
	select {
	case <-bg.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("background process did not finish")
	}
}

func TestBackgroundReportsTotalsPIDAndTimeout(t *testing.T) {
	t.Parallel()
	t.Run("totals and exit callback", func(t *testing.T) {
		exited := make(chan struct{})
		bg, err := procgroup.StartBackground(t.Context(), procgroup.Spec{
			Path: os.Args[0],
			Args: []string{"-test.run=^TestHelperProcess$"},
			Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=echo"),
		}, procgroup.BackgroundOptions{OnExit: func() { close(exited) }})
		if err != nil {
			t.Fatalf("StartBackground: %v", err)
		}
		if bg.PID() <= 0 {
			t.Errorf("PID = %d", bg.PID())
		}
		waitDone(t, bg)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Fatal("OnExit was not called")
		}
		st := bg.State()
		total := bg.TotalBytes()
		data, _, _ := bg.ReadSince(0)
		if st.Running || st.ExitCode != 0 || total != int64(len(data)) || total == 0 {
			t.Errorf("state = %+v, total = %d, data %d bytes", st, total, len(data))
		}
		if tail, omitted := bg.Tail(0); tail != nil || omitted != 0 {
			t.Errorf("Tail(0) = %q, %d", tail, omitted)
		}
	})
	t.Run("timeout ends the process", func(t *testing.T) {
		exited := make(chan struct{})
		bg, err := procgroup.StartBackground(t.Context(), procgroup.Spec{
			Path: os.Args[0],
			Args: []string{"-test.run=^TestHelperProcess$"},
			Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=sleep_forever"),
		}, procgroup.BackgroundOptions{Timeout: time.Second, OnExit: func() { close(exited) }}) // it counts from before the start, which takes its time on a busy machine
		if err != nil {
			t.Fatalf("StartBackground: %v", err)
		}
		waitDone(t, bg)
		st := bg.State()
		if st.Running || !st.TimedOut {
			t.Errorf("state = %+v, want timed out and not running", st)
		}
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Fatal("OnExit was not called after timeout")
		}
	})
}

func TestProcessIsPeerOfItsOwnUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp(".", "peer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "own")
	ctx, stop := context.WithCancel(context.Background())
	proc, err := procgroup.Start(ctx, procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=listen", "KODE_TEST_SOCKET="+path),
	})
	if err != nil {
		stop()
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stop()
		_, _ = proc.Wait()
	})
	if line, err := bufio.NewReader(proc.Stdout()).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("helper said %q, %v", line, err)
	}
	own, err := (&net.Dialer{}).DialContext(t.Context(), "unix", path)
	if err != nil {
		t.Fatalf("dial own socket: %v", err)
	}
	if !proc.IsPeerOf(own) {
		t.Error("the process did not own its own socket")
	}
	_ = own.Close()
	if proc.IsPeerOf(own) {
		t.Error("a closed socket was reported as the process's own")
	}

	otherPath := filepath.Join(dir, "other")
	other, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", otherPath)
	if err != nil {
		t.Fatalf("listen other: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	otherConn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", otherPath)
	if err != nil {
		t.Fatalf("dial other: %v", err)
	}
	t.Cleanup(func() { _ = otherConn.Close() })
	if proc.IsPeerOf(otherConn) {
		t.Error("the process claimed another program's socket")
	}
	left, right := net.Pipe()
	t.Cleanup(func() { _ = left.Close(); _ = right.Close() })
	if proc.IsPeerOf(left) {
		t.Error("a non-Unix connection was reported as the process's own")
	}
}

func TestInspectRejectsInvalidPIDsAndFindsSelf(t *testing.T) {
	t.Parallel()
	for _, pid := range []int{0, -7} {
		if info, err := procgroup.Inspect(pid); err == nil {
			t.Errorf("Inspect(%d) = %+v, want an error", pid, info)
		}
	}
	if !procgroup.IsSelfOrAncestor(os.Getpid()) {
		t.Error("this process is not its own ancestor")
	}
	if procgroup.IsSelfOrAncestor(1 << 29) {
		t.Error("an unused process id was taken as an ancestor")
	}
}
