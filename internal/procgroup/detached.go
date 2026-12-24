package procgroup

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// StartDetached starts spec for good: in a session of its own, without a
// terminal, writing to log, and not ended by the end of this process or of ctx.
// A payload is handed over as ReexecSelf does it: the variable fdEnv names a
// descriptor to read it from. It returns once the process was started.
func StartDetached(ctx context.Context, spec Spec, log *os.File, fdEnv string, payload []byte) (pid int, err error) {
	cmd := exec.CommandContext(context.WithoutCancel(ctx), spec.Path, spec.Args...)
	cmd.Dir, cmd.Env = spec.Dir, spec.Env
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if len(payload) > 0 {
		f, err := payloadReader(payload)
		if err != nil {
			return 0, err
		}
		defer func() { _ = f.Close() }()
		cmd.ExtraFiles = []*os.File{f} // descriptor 3 in the child
		cmd.Env = append(cmd.Env[:len(cmd.Env):len(cmd.Env)], fdEnv+"=3")
	}
	if err := startTracked(cmd); err != nil {
		return 0, fmt.Errorf("start %s: %w", spec.Path, err)
	}
	pid = cmd.Process.Pid
	go func() { // so that it does not stay as a zombie when it ends first
		_ = cmd.Wait()
		untrack(pid)
	}()
	return pid, nil
}

// payloadReader is payloadFD as a file that only the next child inherits: a pipe
// that holds all of payload, or else an unlinked file, since nobody writes to a
// pipe any more once this process has ended.
func payloadReader(payload []byte) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("pipe: %w", err)
	}
	// What does not fit into the pipe waits until the deadline.
	_ = w.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
	_, err = w.Write(payload)
	_ = w.Close()
	if err == nil {
		return r, nil
	}
	_ = r.Close()
	return payloadFile(payload)
}
