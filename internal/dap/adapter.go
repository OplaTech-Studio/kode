package dap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// TransportKind identifies how a debug adapter exchanges framed DAP messages.
type TransportKind uint8

const (
	// TransportStdio exchanges Content-Length DAP frames directly over the
	// adapter's stdin/stdout pipes (used by debugpy.adapter, Node DAP, and
	// test fakes).
	TransportStdio TransportKind = iota
	// TransportUnixClient passes a 0700 Unix domain socket address flag to the
	// adapter (used by Delve's `dlv dap --client-addr=unix:<path>`).
	TransportUnixClient
	// TransportUnixServer passes a Unix socket path the adapter listens at; kode
	// connects to it, more than once for adapters with child sessions.
	TransportUnixServer
)

// ResolvedAdapter pairs an AdapterSpec with its verified canonical binary path
// and SHA-256 digest outside the untrusted workspace.
type ResolvedAdapter struct {
	Spec         AdapterSpec
	BinaryPath   string
	BinarySHA256 string
	// Attach says that the adapter is to debug a process it did not start.
	Attach bool
	// Hidden is what the sandbox keeps from it and from the program, beside the usual.
	Hidden []string
}

// Starter spawns a resolved debug adapter and returns its framed DAP stream.
type Starter func(ctx context.Context, dialCtx context.Context, adapter ResolvedAdapter, ws config.WorkspacePaths, env []string) (io.ReadWriteCloser, error)

type sandboxRunnerConfig struct {
	status  sandbox.Status
	selfExe string
}

func newDefaultStarter(sb sandboxRunnerConfig) Starter {
	return func(procCtx context.Context, dialCtx context.Context, adapter ResolvedAdapter, ws config.WorkspacePaths, env []string) (io.ReadWriteCloser, error) {
		switch adapter.Spec.Transport {
		case TransportStdio:
			return startStdioAdapter(procCtx, adapter, ws, env, sb)
		case TransportUnixClient:
			return startUnixClientAdapter(procCtx, dialCtx, adapter, ws, env, sb)
		case TransportUnixServer:
			return startUnixServerAdapter(procCtx, dialCtx, adapter, ws, env, sb)
		default:
			return nil, fmt.Errorf("unsupported dap transport kind %d", adapter.Spec.Transport)
		}
	}
}

func buildAdapterSandboxPolicy(ws config.WorkspacePaths, extraWriteDirs []string, unixSockDirs []string, attach bool) sandbox.Policy {
	policy := sandbox.DefaultPolicy(ws, false)
	policy.AllowLocalDebug = true
	policy.AllowAttach = attach
	if len(extraWriteDirs) > 0 {
		policy.ExtraWritePaths = append(slices.Clone(policy.ExtraWritePaths), extraWriteDirs...)
	}
	if len(unixSockDirs) > 0 {
		policy.LocalUnixSockets = append(slices.Clone(policy.LocalUnixSockets), unixSockDirs...)
	}
	return policy
}

func wrapAdapterSpec(ctx context.Context, spec procgroup.Spec, ws config.WorkspacePaths, sb sandboxRunnerConfig, sockDirs []string, attach bool, hidden []string) (procgroup.Spec, error) {
	// Landlock keeps a process from tracing any outside its own sandbox, so
	// there an attached debugger runs without; the user was asked.
	if !sb.status.Available || (attach && sb.status.Backend == "landlock") {
		spec.Env = withScratchEnv(spec.Env, ws.SandboxTmpDir)
		return spec, nil
	}
	policy := buildAdapterSandboxPolicy(ws, sockDirs, sockDirs, attach)
	policy.DenyReadPaths = append(slices.Clone(policy.DenyReadPaths), hidden...)
	return sandbox.Wrap(ctx, sb.selfExe, spec, policy)
}

func withScratchEnv(env []string, scratchDir string) []string {
	if strings.TrimSpace(scratchDir) == "" {
		return slices.Clone(env)
	}
	_ = os.MkdirAll(scratchDir, 0o700)
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "TMPDIR=") || strings.HasPrefix(kv, "GOCACHE=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"TMPDIR="+scratchDir,
		"GOCACHE="+filepath.Join(scratchDir, "go-build"),
	)
	return out
}

// adapterProcess is a running adapter. stop cancels its own context, so a hostile
// adapter that ignores a closed stream is killed with its whole process group
// instead of blocking Wait forever.
type adapterProcess struct {
	name    string
	proc    *procgroup.Process
	kill    context.CancelFunc
	output  *adapterOutput
	sockDir string // removed with the process; empty for stdio
}

func startAdapter(procCtx context.Context, adapter ResolvedAdapter, args []string, ws config.WorkspacePaths, env []string, sb sandboxRunnerConfig, sockDir string) (*adapterProcess, error) {
	var sockDirs []string
	if sockDir != "" {
		sockDirs = []string{sockDir}
	}
	dir := ws.WorktreeRoot
	if adapter.Attach {
		// Away from files of the repository a debugger might read as its own,
		// such as .lldbinit: nothing of the repository runs in this sandbox.
		dir = ws.SandboxTmpDir
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	runSpec, err := wrapAdapterSpec(procCtx, procgroup.Spec{
		Path: adapter.BinaryPath,
		Args: slices.Concat(adapter.Spec.Args, args),
		Dir:  dir,
		Env:  env,
	}, ws, sb, sockDirs, adapter.Attach, adapter.Hidden)
	if err != nil {
		return nil, err
	}
	procCtx, kill := context.WithCancel(procCtx)
	proc, err := procgroup.Start(procCtx, runSpec)
	if err != nil {
		kill()
		return nil, err
	}
	p := &adapterProcess{name: adapter.Spec.Name, proc: proc, kill: kill, sockDir: sockDir}
	streams := []io.Reader{proc.Stderr()}
	if adapter.Spec.Transport != TransportStdio {
		streams = append(streams, proc.Stdout())
		// The program has the same input. One that asks for something finds it empty, as a
		// command of the shell does, and does not wait for an answer that nobody can give.
		_ = proc.Stdin().Close()
	}
	p.output = drainAdapter(streams)
	return p, nil
}

func (p *adapterProcess) stop() error {
	p.kill()
	_, err := p.proc.Wait()
	if p.sockDir != "" {
		_ = os.RemoveAll(p.sockDir)
	}
	return err
}

// fail stops an adapter that did not come up and says why. It is killed before
// the wait, so a hostile binary cannot hang debug_start past its launch timeout.
func (p *adapterProcess) fail(what string, cause error) error {
	_ = p.stop()
	err := fmt.Errorf("%s %s", p.name, what)
	if cause != nil {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	if detail := p.stderrStart(); detail != "" {
		err = fmt.Errorf("%w (%s)", err, detail)
	}
	return err
}

func (p *adapterProcess) stderrStart() string { return p.output.start() }

type stdioAdapterTransport struct {
	*adapterProcess
	closeOnce sync.Once
	closeErr  error
}

func (t *stdioAdapterTransport) Read(b []byte) (int, error)  { return t.proc.Stdout().Read(b) }
func (t *stdioAdapterTransport) Write(b []byte) (int, error) { return t.proc.Stdin().Write(b) }
func (t *stdioAdapterTransport) Close() error {
	t.closeOnce.Do(func() {
		_ = t.proc.Stdin().Close()
		t.closeErr = t.stop()
	})
	return t.closeErr
}

func startStdioAdapter(procCtx context.Context, adapter ResolvedAdapter, ws config.WorkspacePaths, env []string, sb sandboxRunnerConfig) (io.ReadWriteCloser, error) {
	p, err := startAdapter(procCtx, adapter, nil, ws, env, sb, "")
	if err != nil {
		return nil, err
	}
	return &stdioAdapterTransport{adapterProcess: p}, nil
}

type unixAdapterTransport struct {
	net.Conn
	*adapterProcess
	sockPath  string
	closeOnce sync.Once
	closeErr  error
}

func (t *unixAdapterTransport) Close() error {
	t.closeOnce.Do(func() {
		connErr := t.Conn.Close()
		t.closeErr = errors.Join(connErr, t.stop())
	})
	return t.closeErr
}

// childDialer is a transport over which the adapter takes further sessions.
type childDialer interface {
	DialChild(ctx context.Context) (io.ReadWriteCloser, error)
}

// DialChild connects once more to an adapter that listens.
func (t *unixAdapterTransport) DialChild(ctx context.Context) (io.ReadWriteCloser, error) {
	conn, err := t.dial(ctx)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

var errOtherPeer = errors.New("another program answers at its socket")

// dial connects to the adapter. The adapter can write where its socket is, so
// it is made sure that no other program answers there.
func (t *unixAdapterTransport) dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", t.sockPath)
	if err != nil {
		return nil, err
	}
	if !t.proc.IsPeerOf(conn) {
		_ = conn.Close()
		return nil, errOtherPeer
	}
	return conn, nil
}

// adapterOutput is what an adapter prints outside the protocol.
type adapterOutput struct {
	mu    sync.Mutex
	text  strings.Builder
	line  int           // the bytes of the line at hand
	ended chan struct{} // closed once the streams have ended: the adapter is gone
}

// drainAdapter reads the streams to their end and keeps the start of the first.
func drainAdapter(streams []io.Reader) *adapterOutput {
	o := &adapterOutput{ended: make(chan struct{})}
	var readers sync.WaitGroup
	for i, stream := range streams {
		to := io.Discard
		if i == 0 {
			to = o
		}
		readers.Go(func() {
			defer crash.Recover()
			_, _ = io.Copy(to, stream)
		})
	}
	go func() {
		defer crash.Recover()
		readers.Wait()
		close(o.ended)
	}()
	return o
}

// maxAdapterLine is how much of a line is kept. Node prints the line of its program that has
// failed, before the error, and an adapter that is packed into one file has very long ones.
const maxAdapterLine = 300

// Write keeps the first 4 KiB, without the rest of long lines: they say why an adapter did not start.
func (o *adapterOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, b := range p {
		if o.line++; b == '\n' {
			o.line = 0
		}
		if o.line <= maxAdapterLine && o.text.Len() < 4096 {
			_ = o.text.WriteByte(b)
		}
	}
	return len(p), nil
}

func (o *adapterOutput) start() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.TrimSpace(o.text.String())
}

// newSocketDir makes a fresh 0700 directory owned by kode, so that no other
// local user can reach the socket in it. Its path is short: a socket path has at
// most 104 bytes on macOS.
func newSocketDir() (string, error) {
	raw, err := os.MkdirTemp("", "kdap-*")
	if err != nil {
		return "", fmt.Errorf("create dap socket dir: %w", err)
	}
	if err := os.Chmod(raw, 0o700); err != nil {
		_ = os.RemoveAll(raw)
		return "", fmt.Errorf("chmod dap socket dir: %w", err)
	}
	canon, err := sandbox.CanonicalPath(raw)
	if err != nil {
		_ = os.RemoveAll(raw)
		return "", fmt.Errorf("canonicalize dap socket dir: %w", err)
	}
	info, err := os.Lstat(canon)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		_ = os.RemoveAll(raw)
		return "", errors.New("dap socket dir failed 0700 ownership check")
	}
	return canon, nil
}

func startUnixClientAdapter(
	procCtx context.Context,
	dialCtx context.Context,
	adapter ResolvedAdapter,
	ws config.WorkspacePaths,
	env []string,
	sb sandboxRunnerConfig,
) (io.ReadWriteCloser, error) {
	sockDir, err := newSocketDir()
	if err != nil {
		return nil, err
	}
	sockPath := filepath.Join(sockDir, "s")
	var lc net.ListenConfig
	ln, err := lc.Listen(dialCtx, "unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		return nil, fmt.Errorf("listen dap unix socket: %w", err)
	}
	defer func() { _ = ln.Close() }()

	p, err := startAdapter(procCtx, adapter, []string{adapter.Spec.AddrArg(sockPath)}, ws, env, sb, sockDir)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		return nil, err
	}

	type acceptRes struct {
		conn net.Conn
		err  error
	}
	accCh := make(chan acceptRes, 1)
	go func() {
		defer crash.Recover()
		c, aErr := ln.Accept()
		accCh <- acceptRes{conn: c, err: aErr}
	}()

	select {
	case res := <-accCh:
		if res.err != nil {
			return nil, p.fail("could not connect", res.err)
		}
		// Unlink the socket immediately once the single adapter connection is
		// accepted so no second process can ever connect.
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return &unixAdapterTransport{Conn: res.conn, adapterProcess: p}, nil

	case <-p.output.ended:
		return nil, p.fail("exited before it connected", nil)

	case <-dialCtx.Done():
		return nil, p.fail("did not connect before timeout", dialCtx.Err())
	}
}

func startUnixServerAdapter(
	procCtx context.Context,
	dialCtx context.Context,
	adapter ResolvedAdapter,
	ws config.WorkspacePaths,
	env []string,
	sb sandboxRunnerConfig,
) (io.ReadWriteCloser, error) {
	sockDir, err := newSocketDir()
	if err != nil {
		return nil, err
	}
	// The adapter talks to the program over sockets in its TMPDIR, whose usual
	// path is too long for one.
	ws.SandboxTmpDir = sockDir
	t := &unixAdapterTransport{sockPath: filepath.Join(sockDir, "s")}
	t.adapterProcess, err = startAdapter(procCtx, adapter, []string{adapter.Spec.AddrArg(t.sockPath)}, ws, env, sb, sockDir)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		return nil, err
	}
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		if t.Conn, err = t.dial(dialCtx); err == nil {
			return t, nil
		}
		if errors.Is(err, errOtherPeer) {
			return nil, t.fail("cannot be trusted", err)
		}
		select {
		case <-poll.C:
		case <-t.output.ended:
			return nil, t.fail("exited before it listened", nil)
		case <-dialCtx.Done():
			return nil, t.fail("did not listen before timeout", err)
		}
	}
}
