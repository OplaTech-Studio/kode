package procgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// MaxBackgroundOutputBytes is the default per-process in-memory ring buffer cap
// for background subprocesses. Older bytes are overwritten while keeping a
// monotonic byte counter so incremental readers see exact dropped-byte counts.
const MaxBackgroundOutputBytes = 4 << 20

// BackgroundOptions configures a background subprocess launched via StartBackground.
type BackgroundOptions struct {
	// MaxOutputBytes caps the combined stdout/stderr ring buffer in memory;
	// <= 0 uses MaxBackgroundOutputBytes.
	MaxOutputBytes int
	// Timeout optionally bounds total background execution time; <= 0 runs
	// until natural exit or Kill().
	Timeout time.Duration
	// OnExit runs asynchronously once the process and its group have exited
	// and been reaped.
	OnExit func()
}

// BackgroundState reports the live or terminal status of a Background process.
type BackgroundState struct {
	Running  bool
	ExitCode int
	Killed   bool
	TimedOut bool
}

// ringBuffer stores up to capBytes of the most recent stream output while
// tracking monotonic stream offsets for lock-safe incremental reads.
type ringBuffer struct {
	mu       sync.Mutex
	capBytes int
	buf      []byte
	start    int
	total    int64
}

func newRingBuffer(capBytes int) *ringBuffer {
	if capBytes <= 0 {
		capBytes = MaxBackgroundOutputBytes
	}
	return &ringBuffer{capBytes: capBytes}
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	switch {
	case n >= r.capBytes:
		if cap(r.buf) < r.capBytes {
			r.buf = make([]byte, r.capBytes)
		} else {
			r.buf = r.buf[:r.capBytes]
		}
		copy(r.buf, p[n-r.capBytes:])
		r.start = 0

	case len(r.buf)+n <= r.capBytes:
		r.buf = append(r.buf, p...)

	case len(r.buf) < r.capBytes:
		full := make([]byte, r.capBytes)
		keepOld := r.capBytes - n
		copy(full, r.buf[len(r.buf)-keepOld:])
		copy(full[keepOld:], p)
		r.buf = full
		r.start = 0

	default:
		first := copy(r.buf[r.start:], p)
		if first < n {
			copy(r.buf, p[first:])
		}
		r.start = (r.start + n) % r.capBytes
	}

	r.total += int64(n)
	return n, nil
}

func (r *ringBuffer) ReadSince(cursor int64) (data []byte, nextCursor int64, dropped int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if cursor < 0 {
		cursor = 0
	}
	if cursor > r.total {
		cursor = r.total
	}

	earliest := r.total - int64(len(r.buf))
	readFrom := cursor
	if readFrom < earliest {
		dropped = earliest - readFrom
		readFrom = earliest
	}

	want := int(r.total - readFrom)
	if want <= 0 {
		return nil, r.total, dropped
	}

	skip := int(readFrom - earliest)
	pos := (r.start + skip) % len(r.buf)
	out := make([]byte, want)
	n1 := copy(out, r.buf[pos:])
	if n1 < want {
		copy(out[n1:], r.buf[:want-n1])
	}
	return out, r.total, dropped
}

func (r *ringBuffer) Tail(maxBytes int) (data []byte, omitted int64) {
	if maxBytes <= 0 {
		return nil, 0
	}
	r.mu.Lock()
	from := max(int64(0), r.total-int64(maxBytes))
	r.mu.Unlock()
	out, _, _ := r.ReadSince(from)
	return out, from
}

func (r *ringBuffer) Total() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// Background manages an asynchronous subprocess running in its own session and
// process group with bounded in-memory output and full group/orphan cleanup.
type Background struct {
	ctx    context.Context
	cancel context.CancelFunc
	cmd    *exec.Cmd
	out    *ringBuffer
	done   chan struct{}

	mu       sync.Mutex
	running  bool
	exitCode int
	killed   bool
	timedOut bool
}

// StartBackground launches spec asynchronously in its own session (Setsid: true),
// detached from caller turn cancellation so it outlives the turn that started it,
// while honoring optional opts.Timeout and full group/orphan reaping on exit or Kill.
func StartBackground(ctx context.Context, spec Spec, opts BackgroundOptions) (*Background, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	baseCtx := context.WithoutCancel(ctx)
	var (
		procCtx context.Context
		cancel  context.CancelFunc
	)
	if opts.Timeout > 0 {
		procCtx, cancel = context.WithTimeout(baseCtx, opts.Timeout)
	} else {
		procCtx, cancel = context.WithCancel(baseCtx)
	}

	out := newRingBuffer(opts.MaxOutputBytes)
	cmd := exec.CommandContext(procCtx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Passing the identical io.Writer to Stdout and Stderr instructs os/exec to
	// share one pipe descriptor across fd 1 and fd 2, preserving output order.
	cmd.Stdout = out
	cmd.Stderr = out
	setGroupCancel(cmd)

	var statusR *os.File
	if spec.StatusFD {
		r, w, err := os.Pipe()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("status pipe: %w", err)
		}
		statusR = r
		cmd.ExtraFiles = []*os.File{w}
	}

	if err := startTracked(cmd); err != nil {
		closeExtraFiles(cmd)
		if statusR != nil {
			_ = statusR.Close()
		}
		cancel()
		return nil, fmt.Errorf("start %s: %w", spec.Path, err)
	}
	closeExtraFiles(cmd)

	b := &Background{
		ctx:     procCtx,
		cancel:  cancel,
		cmd:     cmd,
		out:     out,
		done:    make(chan struct{}),
		running: true,
	}
	go b.wait(statusR, opts.OnExit)
	return b, nil
}

// NewSimulatedBackground constructs an in-memory Background backed by fn, used
// when a caller injects a fake synchronous runner in unit tests that must not
// spawn OS processes.
func NewSimulatedBackground(ctx context.Context, opts BackgroundOptions, fn func(ctx context.Context) (Result, error)) (*Background, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	baseCtx := context.WithoutCancel(ctx)
	var (
		procCtx context.Context
		cancel  context.CancelFunc
	)
	if opts.Timeout > 0 {
		procCtx, cancel = context.WithTimeout(baseCtx, opts.Timeout)
	} else {
		procCtx, cancel = context.WithCancel(baseCtx)
	}

	b := &Background{
		ctx:     procCtx,
		cancel:  cancel,
		out:     newRingBuffer(opts.MaxOutputBytes),
		done:    make(chan struct{}),
		running: true,
	}
	go func() {
		defer func() {
			b.cancel()
			close(b.done)
			if opts.OnExit != nil {
				opts.OnExit()
			}
		}()
		res, err := fn(procCtx)
		if len(res.Stdout) > 0 {
			_, _ = b.out.Write(res.Stdout)
		}
		if len(res.Stderr) > 0 {
			_, _ = b.out.Write(res.Stderr)
		}
		ctxErr := procCtx.Err()
		b.mu.Lock()
		wasKilled := b.killed
		b.running = false
		switch {
		case wasKilled:
			b.exitCode = -1
		case errors.Is(ctxErr, context.DeadlineExceeded):
			b.timedOut = true
			b.exitCode = -1
		case err != nil:
			b.exitCode = -1
		default:
			b.exitCode = res.ExitCode
		}
		b.mu.Unlock()
	}()
	return b, nil
}

func (b *Background) wait(statusR *os.File, onExit func()) {
	defer func() {
		if statusR != nil {
			_ = statusR.Close()
		}
		b.cancel()
		close(b.done)
		if onExit != nil {
			onExit()
		}
	}()

	err := b.cmd.Wait()
	reapGroup(b.cmd.Process.Pid)
	untrack(b.cmd.Process.Pid)
	reapOrphans()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	ctxErr := b.ctx.Err()
	statusCode, hasStatus := readStatus(statusR)

	b.mu.Lock()
	wasKilled := b.killed
	b.running = false
	switch {
	case hasStatus && !wasKilled && ctxErr == nil:
		b.exitCode = statusCode
	case err == nil:
		b.exitCode = 0
	default:
		b.exitCode = exitCodeFromError(err)
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) && !wasKilled {
		b.timedOut = true
	}
	b.mu.Unlock()
}

// State returns a snapshot of the background process's status.
func (b *Background) State() BackgroundState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BackgroundState{
		Running:  b.running,
		ExitCode: b.exitCode,
		Killed:   b.killed,
		TimedOut: b.timedOut,
	}
}

// Done returns a channel closed once the process has exited and its group has been reaped.
func (b *Background) Done() <-chan struct{} {
	return b.done
}

// ReadSince returns new output written after cursor, the updated cursor, and any
// unread bytes overwritten by the ring buffer before cursor.
func (b *Background) ReadSince(cursor int64) (data []byte, nextCursor int64, dropped int64) {
	return b.out.ReadSince(cursor)
}

// Tail returns up to maxBytes of the latest buffered output and how many earlier bytes precede it.
func (b *Background) Tail(maxBytes int) (data []byte, omitted int64) {
	return b.out.Tail(maxBytes)
}

// TotalBytes returns the total byte count written to stdout/stderr since launch.
func (b *Background) TotalBytes() int64 {
	return b.out.Total()
}

// PID returns the process ID (and process-group ID, since Setsid is true) of
// the leader process, or 0 for a simulated background task.
func (b *Background) PID() int {
	if b == nil || b.cmd == nil || b.cmd.Process == nil {
		return 0
	}
	return b.cmd.Process.Pid
}

// Kill terminates the background process group (SIGTERM -> WaitDelay grace -> SIGKILL + orphan reap)
// and blocks until cleanup is complete.
func (b *Background) Kill() BackgroundState {
	b.mu.Lock()
	if b.running {
		b.killed = true
	}
	b.mu.Unlock()

	b.cancel()
	<-b.done
	return b.State()
}
