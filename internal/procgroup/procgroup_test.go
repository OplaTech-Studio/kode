package procgroup_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("KODE_TEST_HELPER_MODE")
	if mode == "" {
		return
	}

	switch mode {
	case "echo":
		_, _ = fmt.Fprint(os.Stdout, "out-ok")
		_, _ = fmt.Fprint(os.Stderr, "err-ok")
		os.Exit(0)
	case "exit42":
		_, _ = fmt.Fprint(os.Stderr, "failed-42")
		os.Exit(42)
	case "grandchild_block":
		// Spawn a grandchild of the test binary that blocks until killed.
		child := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperProcess$")
		child.Env = append(os.Environ(), "KODE_TEST_HELPER_MODE=sleep_forever")
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "start grandchild: %v", err)
			os.Exit(1)
		}
		_, _ = fmt.Fprintf(os.Stdout, "%d\n", child.Process.Pid)
		_ = child.Wait()
		os.Exit(0)
	case "background_leftover":
		// Like `zsh -c 'server &'`: start a grandchild that inherits stdout, then exit at once.
		child := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperProcess$")
		child.Env = append(os.Environ(), "KODE_TEST_HELPER_MODE=sleep_forever")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "start grandchild: %v", err)
			os.Exit(1)
		}
		_, _ = fmt.Fprintf(os.Stdout, "%d\n", child.Process.Pid)
		os.Exit(0)
	case "sleep_forever":
		// A bare select{} makes the runtime abort with "all goroutines are asleep";
		// a sleeping timer keeps the process alive until it is killed.
		for {
			time.Sleep(time.Hour)
		}
	case "flood":
		chunk := make([]byte, 1<<20)
		for range procgroup.MaxOutputBytes/len(chunk) + 2 {
			_, _ = os.Stdout.Write(chunk)
		}
		_, _ = fmt.Fprint(os.Stderr, "done")
		os.Exit(0)
	case "build":
		// A long log with the reason for the failure at its end.
		_, _ = fmt.Fprintln(os.Stdout, "first line")
		for range procgroup.MaxOutputBytes>>20 + 2 {
			_, _ = os.Stdout.Write(bytes.Repeat([]byte("log\n"), 1<<18))
		}
		_, _ = fmt.Fprintln(os.Stdout, "error: last line")
		_, _ = fmt.Fprint(os.Stderr, "short")
		os.Exit(1)
	case "session":
		sid, err := unix.Getsid(0)
		_, _ = fmt.Fprintf(os.Stdout, "%d %d %v", sid, os.Getpid(), err)
		os.Exit(0)
	case "listen", "listen_from_child":
		if mode == "listen_from_child" {
			child := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperProcess$")
			child.Env = append(os.Environ(), "KODE_TEST_HELPER_MODE=listen")
			child.Stdout = os.Stdout
			_ = child.Run()
			os.Exit(0)
		}
		if _, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", os.Getenv("KODE_TEST_SOCKET")); err != nil {
			_, _ = fmt.Fprintln(os.Stdout, err)
			os.Exit(1)
		}
		_, _ = fmt.Fprintln(os.Stdout, "ready")
		for {
			time.Sleep(time.Hour)
		}
	case "ignore_term":
		signal.Ignore(syscall.SIGTERM)
		_, _ = fmt.Fprintln(os.Stdout, "ready")
		for {
			time.Sleep(time.Hour)
		}
	case "detach":
		// Like `setsid server &` or daemon(3): start a grandchild in its own
		// session, outside the process group kode kills, and exit at once.
		child := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperProcess$")
		child.Env = append(os.Environ(), "KODE_TEST_HELPER_MODE=sleep_forever")
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "start grandchild: %v", err)
			os.Exit(1)
		}
		_, _ = fmt.Fprintf(os.Stdout, "%d\n", child.Process.Pid)
		os.Exit(0)
	case "daemon_and_stay":
		// A build tool: what it starts is a daemon with a session of its own and none of the
		// environment, whose parent has ended, and the tool goes on.
		tool := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperProcess$")
		tool.Env, tool.Stdout = []string{"KODE_TEST_HELPER_MODE=detach"}, os.Stdout
		if err := tool.Run(); err != nil {
			os.Exit(1)
		}
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		os.Exit(0)
	case "status_then_kill":
		// A wrapper that reports its command's status on fd 3 and then dies of
		// SIGKILL, like the macOS sandbox reaper.
		status := os.NewFile(3, "status")
		_, _ = fmt.Fprint(status, "7\n")
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		time.Sleep(time.Hour)
	case "stdio_ping":
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := sc.Text()
			if line == "quit" {
				os.Exit(0)
			}
			_, _ = fmt.Fprintf(os.Stdout, "pong:%s\n", line)
		}
		os.Exit(0)
	}
}

func TestRunCapturesStdoutStderrAndExitCode(t *testing.T) {
	t.Parallel()

	res, err := procgroup.Run(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=echo"),
	})
	if err != nil {
		t.Fatalf("Run echo: %v", err)
	}
	if res.ExitCode != 0 || string(res.Stdout) != "out-ok" || string(res.Stderr) != "err-ok" {
		t.Errorf("unexpected result: code=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}

	res42, err := procgroup.Run(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=exit42"),
	})
	if err != nil {
		t.Fatalf("Run exit42 should return ExitCode without transport error: %v", err)
	}
	if res42.ExitCode != 42 || string(res42.Stderr) != "failed-42" {
		t.Errorf("unexpected exit42 result: code=%d stderr=%q", res42.ExitCode, res42.Stderr)
	}
}

func TestStartTerminatesEntireProcessGroupIncludingGrandchild(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proc, err := procgroup.Start(ctx, procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=grandchild_block"),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	reader := bufio.NewReader(proc.Stdout())
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read grandchild pid: %v", err)
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("parse grandchild pid %q: %v", line, err)
	}

	// Confirm grandchild is alive right now.
	if killErr := syscall.Kill(grandchildPID, 0); killErr != nil {
		t.Fatalf("expected grandchild %d alive before cancel: %v", grandchildPID, killErr)
	}

	cancel()
	_, waitErr := proc.Wait()
	if waitErr != nil && !errors.Is(waitErr, context.Canceled) {
		t.Fatalf("Wait after cancel: %v", waitErr)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		err := syscall.Kill(grandchildPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
			t.Fatalf("grandchild pid %d survived process-group cancellation (err=%v)", grandchildPID, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestStartInteractiveStdioPipes(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	proc, err := procgroup.Start(ctx, procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=stdio_ping"),
	})
	if err != nil {
		t.Fatalf("Start stdio_ping: %v", err)
	}

	if _, err := io.WriteString(proc.Stdin(), "hello\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	rd := bufio.NewReader(proc.Stdout())
	reply, err := rd.ReadString('\n')
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	if strings.TrimSpace(reply) != "pong:hello" {
		t.Errorf("reply = %q, want pong:hello", reply)
	}

	_, _ = io.WriteString(proc.Stdin(), "quit\n")
	code, err := proc.Wait()
	if err != nil || code != 0 {
		t.Errorf("Wait: code=%d err=%v", code, err)
	}
}

func TestRunKillsLeftoverBackgroundChildrenAndKeepsOutput(t *testing.T) {
	t.Parallel()

	res, err := procgroup.Run(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=background_leftover"),
	})
	if err != nil {
		t.Fatalf("Run should succeed when the leader exits 0 and leaves a background child: %v", err)
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(res.Stdout)))
	if convErr != nil {
		t.Fatalf("stdout should keep the grandchild pid, got %q", res.Stdout)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("background child pid %d survived after Run returned (err=%v)", pid, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestRunCapsCapturedOutput(t *testing.T) {
	t.Parallel()

	// A command such as `yes` or a runaway test log must not exhaust kode's memory.
	res, err := procgroup.Run(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=flood"),
	})
	if err != nil {
		t.Fatalf("Run flood: %v", err)
	}
	if len(res.Stdout) != procgroup.MaxOutputBytes || !res.Truncated {
		t.Errorf("len(Stdout) = %d, Truncated = %v; want %d, true", len(res.Stdout), res.Truncated, procgroup.MaxOutputBytes)
	}
	if string(res.Stderr) != "done" || res.ExitCode != 0 {
		t.Errorf("Stderr = %q, ExitCode = %d; want the child to run to completion", res.Stderr, res.ExitCode)
	}
}

// The end of a long build log says why it failed.
func TestRunKeepsBothEndsOfLongOutput(t *testing.T) {
	t.Parallel()
	res, err := procgroup.Run(context.Background(), procgroup.Spec{
		Path:     os.Args[0],
		Args:     []string{"-test.run=^TestHelperProcess$"},
		Env:      append(os.Environ(), "KODE_TEST_HELPER_MODE=build"),
		KeepEnds: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	out := string(res.Stdout)
	if !strings.HasPrefix(out, "first line\nlog\n") || !strings.HasSuffix(out, "log\nerror: last line\n") {
		t.Errorf("output starts %.20q and ends %q", out, out[len(out)-20:])
	}
	written := len("first line\n") + (procgroup.MaxOutputBytes>>20+2)<<20 + len("error: last line\n")
	var leftOut int
	_, note, _ := strings.Cut(out, "\n[")
	if _, err := fmt.Sscanf(note, "%d bytes left out]\n", &leftOut); err != nil || !res.Truncated {
		t.Fatalf("no note of what is missing: %v, truncated %v", err, res.Truncated)
	}
	if kept := len(out) - len(fmt.Sprintf("\n[%d bytes left out]\n", leftOut)); kept+leftOut != written || len(out) >= procgroup.MaxOutputBytes || kept < 9<<20 {
		t.Errorf("%d bytes kept and %d left out of %d", kept, leftOut, written)
	}
	if string(res.Stderr) != "short" || res.ExitCode != 1 {
		t.Errorf("stderr %q, exit %d", res.Stderr, res.ExitCode)
	}
}

func TestRunDetachesChildFromTerminal(t *testing.T) {
	t.Parallel()

	// A session leader has no controlling terminal, so it cannot write escape
	// sequences to /dev/tty or stop on SIGTTIN waiting for a password.
	res, err := procgroup.Run(context.Background(), procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=session"),
	})
	if err != nil {
		t.Fatalf("Run session: %v", err)
	}
	var sid, pid int
	if _, err := fmt.Sscanf(string(res.Stdout), "%d %d", &sid, &pid); err != nil || sid != pid {
		t.Errorf("child sid/pid = %q, want the child to lead its own session", res.Stdout)
	}
}

func TestRunKillsLeaderThatIgnoresSIGTERM(t *testing.T) {
	t.Parallel()

	// SIGTERM goes to the group first; a leader that ignores it must still be
	// killed shortly after, without waiting for the command to finish.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := procgroup.Run(ctx, procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=ignore_term"),
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Errorf("Run took %v after cancel, want the leader killed within WaitDelay", elapsed)
	}
}

func TestRunReportsTheStatusAWrapperWroteBeforeKillingItself(t *testing.T) {
	t.Parallel()

	spec := procgroup.Spec{
		Path: os.Args[0],
		Args: []string{"-test.run=^TestHelperProcess$"},
		Env:  append(os.Environ(), "KODE_TEST_HELPER_MODE=status_then_kill"),
	}
	res, err := procgroup.Run(context.Background(), spec)
	if err != nil || res.ExitCode != 128+int(syscall.SIGKILL) {
		t.Fatalf("without StatusFD a SIGKILL is reported as such: code=%d err=%v", res.ExitCode, err)
	}
	spec.StatusFD = true
	res, err = procgroup.Run(context.Background(), spec)
	if err != nil || res.ExitCode != 7 {
		t.Fatalf("StatusFD status = %d (err %v), want 7", res.ExitCode, err)
	}
}

func TestStartReportsTheStatusAWrapperWroteBeforeKillingItself(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		statusFD bool
		want     int
	}{
		{statusFD: false, want: 128 + int(syscall.SIGKILL)},
		{statusFD: true, want: 7},
	} {
		proc, err := procgroup.Start(context.Background(), procgroup.Spec{
			Path:     os.Args[0],
			Args:     []string{"-test.run=^TestHelperProcess$"},
			Env:      append(os.Environ(), "KODE_TEST_HELPER_MODE=status_then_kill"),
			StatusFD: tc.statusFD,
		})
		if err != nil {
			t.Fatalf("Start(StatusFD=%v): %v", tc.statusFD, err)
		}
		go func() { _, _ = io.Copy(io.Discard, proc.Stdout()) }()
		go func() { _, _ = io.Copy(io.Discard, proc.Stderr()) }()
		if code, err := proc.Wait(); err != nil || code != tc.want {
			t.Fatalf("Start(StatusFD=%v) Wait = %d, %v; want %d", tc.statusFD, code, err, tc.want)
		}
	}
}

// The program decides what its socket path leads to, so only the process at the
// other end tells whether it is the one that was started.
func TestIsPeerOf(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "peer") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dial := func(path string) net.Conn {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	other, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, "other"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	for _, mode := range []string{"listen", "listen_from_child"} {
		path := filepath.Join(dir, mode)
		ctx, stop := context.WithCancel(context.Background())
		proc, err := procgroup.Start(ctx, procgroup.Spec{
			Path: os.Args[0], Args: []string{"-test.run=^TestHelperProcess$"},
			Env: append(os.Environ(), "KODE_TEST_HELPER_MODE="+mode, "KODE_TEST_SOCKET="+path),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stop()
			_, _ = proc.Wait()
		})
		if line, _ := bufio.NewReader(proc.Stdout()).ReadString('\n'); line != "ready\n" {
			t.Fatalf("helper said %q", line)
		}
		if !proc.IsPeerOf(dial(path)) {
			t.Errorf("%s: its own socket is not taken for its own", mode)
		}
		if proc.IsPeerOf(dial(other.Addr().String())) {
			t.Errorf("%s: another program's socket is taken for its own", mode)
		}
	}
}

// A session goes on for days, and its folder may be deleted under it. The system says the same
// then as of a program that is gone.
func TestAFolderThatIsGoneIsNamed(t *testing.T) {
	t.Parallel()
	gone := filepath.Join(t.TempDir(), "gone")
	_, err := procgroup.Run(t.Context(), procgroup.Spec{Path: "/bin/sh", Args: []string{"-c", "true"}, Dir: gone})
	if err == nil || !strings.Contains(err.Error(), "working directory is gone") || !strings.Contains(err.Error(), gone) {
		t.Errorf("without its folder: %v", err)
	}
	_, err = procgroup.Run(t.Context(), procgroup.Spec{Path: filepath.Join(gone, "sh"), Dir: t.TempDir()})
	if err == nil || strings.Contains(err.Error(), "working directory") {
		t.Errorf("without the program: %v", err)
	}
}
