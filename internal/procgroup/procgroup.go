// Package procgroup spawns child processes in a new session (Setsid: true), which
// also makes each child the leader of its own process group, and guarantees
// negative-PGID termination on context cancellation so grandchildren are never
// left orphaned. A new session has no controlling terminal: children cannot write
// escape sequences to /dev/tty behind kode's output filtering, and a password
// prompt from sudo or ssh fails at once instead of stopping on SIGTTIN. It is the
// only package permitted to call os/exec.Command*.
package procgroup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const defaultWaitDelay = 200 * time.Millisecond

// MaxOutputBytes caps how much of each output stream Run keeps in memory.
const MaxOutputBytes = 10 << 20

// headOfEnds and tailOfEnds are how much Spec.KeepEnds keeps of the start and of
// the end. With notes around them they stay below MaxOutputBytes, the size up to
// which read_file opens the log they are saved to.
const (
	headOfEnds = 1 << 20
	tailOfEnds = MaxOutputBytes - headOfEnds - 64<<10
)

// Spec describes a subprocess invocation. Stdin of a one-shot Run is /dev/null
// unless Spec.Stdin is non-nil.
type Spec struct {
	Path  string
	Args  []string
	Dir   string
	Env   []string
	Stdin []byte
	// StatusFD gives a one-shot Run child a pipe as fd 3. A wrapper whose last
	// act also kills itself (the macOS sandbox reaper sends SIGKILL to its whole
	// sandbox, the sender included) writes the wrapped command's decimal exit
	// status there first, and Run reports that status instead of the kill.
	StatusFD bool
	// KeepEnds keeps the start and the end of a stream of some MaxOutputBytes and
	// more, with a line between them that says how much is missing, where
	// otherwise the start alone stays: a failing build says why at the end.
	KeepEnds bool
	// ExtraFiles become the child's descriptors from fd 3 on (exec.Cmd
	// semantics). procgroup owns them: the parent's copies are closed once the
	// child has started or the launch failed. They cannot be combined with
	// StatusFD, which also claims fd 3.
	ExtraFiles []*os.File
	// OwnMounts starts the child on Linux with mounts of its own, which it may
	// change: in a mount namespace and, unless kode runs as root, a user namespace
	// in which it has its user and CAP_SYS_ADMIN. The start fails where the system
	// does not allow that.
	OwnMounts bool
	// OwnNetwork, with OwnMounts, gives the child a network of its own too: nothing
	// but a loopback device, which is down and which it may bring up.
	OwnNetwork bool
}

// Result holds captured output and exit status from a finished one-shot subprocess.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	// Truncated reports that stdout or stderr exceeded MaxOutputBytes.
	Truncated bool
}

// cappedBuffer keeps the first bytes written to it, up to limit, and with rest
// the last ones after those. It drops the others while still accepting writes,
// so the child never blocks on a full pipe.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
	rest  *ringBuffer // nil keeps the start only
	lost  bool
}

func newCappedBuffer(keepEnds bool) *cappedBuffer {
	if keepEnds {
		return &cappedBuffer{limit: headOfEnds, rest: newRingBuffer(tailOfEnds)}
	}
	return &cappedBuffer{limit: MaxOutputBytes}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	room := min(n, c.limit-c.buf.Len())
	c.buf.Write(p[:room])
	switch {
	case room == n:
	case c.rest == nil:
		c.lost = true
	default:
		_, _ = c.rest.Write(p[room:])
	}
	return n, nil
}

// output returns what was kept, and whether some was dropped.
func (c *cappedBuffer) output() ([]byte, bool) {
	if c.rest == nil {
		return c.buf.Bytes(), c.lost
	}
	end, _, dropped := c.rest.ReadSince(0)
	if dropped > 0 {
		_, _ = fmt.Fprintf(&c.buf, "\n[%d bytes left out]\n", dropped)
	}
	c.buf.Write(end)
	return c.buf.Bytes(), dropped > 0
}

// notStarted says why a program did not start. Of a folder that is gone the system says the same
// as of a program that is: that there is no such file.
func notStarted(spec Spec, err error) error {
	if _, gone := os.Stat(spec.Dir); spec.Dir != "" && gone != nil {
		return fmt.Errorf("start %s: its working directory is gone: %w", spec.Path, gone)
	}
	return fmt.Errorf("start %s: %w", spec.Path, err)
}

// Run executes spec to completion, capturing stdout, stderr, and exit status.
// Non-zero exit codes from the child process are returned via Result.ExitCode
// with a nil error (unless ctx was canceled or the process failed to launch).
func Run(ctx context.Context, spec Spec) (Result, error) {
	defer closeFiles(spec.ExtraFiles)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	cmd := exec.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.SysProcAttr = childAttr(spec)
	if spec.Stdin != nil {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}

	stdout, stderr := newCappedBuffer(spec.KeepEnds), newCappedBuffer(spec.KeepEnds)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	result := func(code int) Result {
		out, outCut := stdout.output()
		errOut, errCut := stderr.output()
		return Result{Stdout: out, Stderr: errOut, ExitCode: code, Truncated: outCut || errCut}
	}

	setGroupCancel(cmd)

	statusR, err := attachExtraFiles(cmd, spec)
	if err != nil {
		return Result{}, err
	}
	if statusR != nil {
		defer func() { _ = statusR.Close() }()
	}
	if err := startTracked(cmd); err != nil {
		closeExtraFiles(cmd)
		return Result{}, notStarted(spec, err)
	}
	closeExtraFiles(cmd)
	err = cmd.Wait()
	reapGroup(cmd.Process.Pid)
	untrack(cmd.Process.Pid)
	reapOrphans()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The leader exited 0 but a background child kept stdout open past WaitDelay.
		err = nil
	}
	if code, ok := readStatus(statusR); ok && ctx.Err() == nil {
		return result(code), nil
	}

	if err == nil {
		return result(0), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return result(exitCodeFromError(err)), ctxErr
	}
	if code := exitCodeFromError(err); code >= 0 {
		return result(code), nil
	}

	return Result{}, fmt.Errorf("wait %s: %w", spec.Path, err)
}

// RunAttached runs spec to completion with the given files as its standard
// streams, for a program the user drives at the terminal (their editor). It
// still runs in a new session, so it has no controlling terminal and reads
// and writes the terminal only through these descriptors; the caller hands
// the terminal over first. It returns the exit code.
func RunAttached(ctx context.Context, spec Spec, stdin, stdout, stderr *os.File) (int, error) {
	defer closeFiles(spec.ExtraFiles)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	cmd := exec.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.SysProcAttr = childAttr(spec)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.ExtraFiles = spec.ExtraFiles
	setGroupCancel(cmd)
	if err := startTracked(cmd); err != nil {
		return 0, notStarted(spec, err)
	}
	err := cmd.Wait()
	reapGroup(cmd.Process.Pid)
	untrack(cmd.Process.Pid)
	reapOrphans()
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return 0, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return exitCodeFromError(err), ctxErr
	}
	if code := exitCodeFromError(err); code >= 0 {
		return code, nil
	}
	return 0, fmt.Errorf("wait %s: %w", spec.Path, err)
}

// Process represents a running subprocess with interactive stdio pipes (e.g. LSP server).
type Process struct {
	ctx     context.Context
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	stderr  io.ReadCloser
	statusR *os.File
	waitMu  sync.Once
	code    int
	waitErr error
}

// Start launches spec in its own process group with piped stdin, stdout, and stderr.
func Start(ctx context.Context, spec Spec) (*Process, error) {
	defer closeFiles(spec.ExtraFiles)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.SysProcAttr = childAttr(spec)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}

	setGroupCancel(cmd)
	statusR, err := attachExtraFiles(cmd, spec)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, err
	}
	if err := startTracked(cmd); err != nil {
		closeExtraFiles(cmd)
		if statusR != nil {
			_ = statusR.Close()
		}
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, notStarted(spec, err)
	}
	closeExtraFiles(cmd)

	return &Process{
		ctx:     ctx,
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		stderr:  stderr,
		statusR: statusR,
	}, nil
}

func (p *Process) Stdin() io.WriteCloser { return p.stdin }
func (p *Process) Stdout() io.ReadCloser { return p.stdout }
func (p *Process) Stderr() io.ReadCloser { return p.stderr }

// IsPeerOf reports whether the other end of a Unix socket is a process of p's
// group. A path does not tell: p may have put a link there.
func (p *Process) IsPeerOf(conn net.Conn) bool {
	c, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var pid int
	var peerErr error
	if err := raw.Control(func(fd uintptr) { pid, peerErr = peerPID(int(fd)) }); err != nil || peerErr != nil || pid <= 0 {
		return false
	}
	group, err := unix.Getpgid(pid)
	return err == nil && group == p.cmd.Process.Pid
}

// Wait waits for the process to exit and ensures its process group is cleaned up.
func (p *Process) Wait() (int, error) {
	p.waitMu.Do(func() {
		defer func() {
			if p.statusR != nil {
				_ = p.statusR.Close()
			}
		}()
		_ = p.stdin.Close()
		err := p.cmd.Wait()
		reapGroup(p.cmd.Process.Pid)
		untrack(p.cmd.Process.Pid)
		reapOrphans()
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
		if code, ok := readStatus(p.statusR); ok && p.ctx.Err() == nil {
			p.code = code
			return
		}

		if err == nil {
			p.code = 0
			return
		}
		p.code = exitCodeFromError(err)
		if ctxErr := p.ctx.Err(); ctxErr != nil {
			p.waitErr = ctxErr
			return
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			p.waitErr = nil
			return
		}
		p.waitErr = err
	})
	return p.code, p.waitErr
}

// setGroupCancel makes context cancellation send SIGTERM to the whole group.
// If the leader is still alive after WaitDelay, exec kills it, Wait returns, and
// reapGroup then SIGKILLs whatever is left of the group.
func setGroupCancel(cmd *exec.Cmd) {
	cmd.WaitDelay = defaultWaitDelay
	cmd.Cancel = func() error {
		return killGroup(cmd.Process.Pid, syscall.SIGTERM)
	}
}

// reapGroup kills whatever is still running in the group after its leader has
// exited and been reaped, such as children started with `cmd &`.
// ponytail: a pgid stays reserved while any member lives, so the only race is a
// brand-new process taking the same id in the instant after the group empties.
func reapGroup(pgid int) {
	_ = killGroup(pgid, syscall.SIGKILL)
}

func killGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// attachExtraFiles gives the child either the StatusFD pipe's write end or
// spec.ExtraFiles from fd 3 on, and returns the status pipe's read end.
func attachExtraFiles(cmd *exec.Cmd, spec Spec) (*os.File, error) {
	if !spec.StatusFD {
		cmd.ExtraFiles = spec.ExtraFiles
		return nil, nil
	}
	if len(spec.ExtraFiles) > 0 {
		return nil, errors.New("StatusFD and ExtraFiles both claim fd 3")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("status pipe: %w", err)
	}
	cmd.ExtraFiles = []*os.File{w}
	return r, nil
}

func closeFiles(files []*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}

func closeExtraFiles(cmd *exec.Cmd) {
	for _, f := range cmd.ExtraFiles {
		_ = f.Close()
	}
}

// readStatus reads the exit status a StatusFD wrapper wrote. The writer is
// dead by now, but a deadline keeps a stray holder of the pipe from blocking.
func readStatus(r *os.File) (int, bool) {
	if r == nil {
		return 0, false
	}
	_ = r.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	buf := make([]byte, 16)
	n, _ := io.ReadFull(r, buf)
	code, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil || code < 0 || code > 255 {
		return 0, false
	}
	return code, true
}

func exitCodeFromError(err error) int {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return -1
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return exitErr.ExitCode()
}
