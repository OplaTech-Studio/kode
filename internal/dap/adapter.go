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
)

// LaunchTarget describes the workspace-confined target to launch under a DAP adapter.
type LaunchTarget struct {
	Mode       string   // "debug" (program) or "test" (test package/file)
	TargetPath string   // workspace-relative path (or ".")
	Args       []string // target program/test CLI flags or arguments
	Worktree   string   // canonical worktree root
	ScratchDir string   // sandbox-writable scratch dir for temporary compiled binaries
}

// AdapterSpec defines a language's DAP adapter executable and launch contract.
// New adapters (such as debugpy for Python or js-debug for Node) plug into
// DefaultAdapters without changing the DAP client, session manager, or tools.
type AdapterSpec struct {
	Language        string
	Name            string
	Binary          string
	Extensions      []string
	Transport       TransportKind
	Args            []string
	ClientAddrArg   func(sockPath string) string
	AdapterID       string
	BuildLaunchArgs func(target LaunchTarget) (map[string]any, error)
}

// ResolvedAdapter pairs an AdapterSpec with its verified canonical binary path
// and SHA-256 digest outside the untrusted workspace.
type ResolvedAdapter struct {
	Spec         AdapterSpec
	BinaryPath   string
	BinarySHA256 string
}

// Starter spawns a resolved debug adapter and returns its framed DAP stream.
type Starter func(ctx context.Context, dialCtx context.Context, adapter ResolvedAdapter, ws config.WorkspacePaths, env []string) (io.ReadWriteCloser, error)

// DefaultAdapters returns the built-in debug adapter catalog (Delve first;
// structured so debugpy and Node DAP plug in cleanly next).
func DefaultAdapters() []AdapterSpec {
	return []AdapterSpec{
		delveAdapterSpec(),
	}
}

func delveAdapterSpec() AdapterSpec {
	return AdapterSpec{
		Language:   "go",
		Name:       "dlv",
		Binary:     "dlv",
		Extensions: []string{".go"},
		Transport:  TransportUnixClient,
		Args:       []string{"dap"},
		ClientAddrArg: func(sockPath string) string {
			return "--client-addr=unix:" + sockPath
		},
		AdapterID: "dlv",
		BuildLaunchArgs: func(target LaunchTarget) (map[string]any, error) {
			mode := target.Mode
			if mode != "debug" && mode != "test" {
				return nil, fmt.Errorf("unsupported Go debug launch mode %q", mode)
			}
			prog := dotRelativeTarget(target.TargetPath)
			launch := map[string]any{
				"request": "launch",
				"mode":    mode,
				"program": prog,
				"cwd":     target.Worktree,
				// The sandbox keeps .git read-only, so VCS stamping (which runs
				// git and may refresh the index) cannot work there.
				"buildFlags": "-buildvcs=false",
				// Without this the program writes to dlv's own stdout and
				// stderr, which nothing shows; "remote" sends output events.
				"outputMode": "remote",
			}
			if strings.TrimSpace(target.ScratchDir) != "" {
				launch["output"] = filepath.Join(target.ScratchDir, "__kode_debug_bin")
			}
			if len(target.Args) > 0 {
				launch["args"] = slices.Clone(target.Args)
			}
			return launch, nil
		},
	}
}

func dotRelativeTarget(slashRel string) string {
	cleaned := filepath.ToSlash(filepath.Clean(slashRel))
	if cleaned == "." {
		return "."
	}
	if strings.HasPrefix(cleaned, "./") {
		return cleaned
	}
	return "./" + cleaned
}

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
		default:
			return nil, fmt.Errorf("unsupported dap transport kind %d", adapter.Spec.Transport)
		}
	}
}

func buildAdapterSandboxPolicy(ws config.WorkspacePaths, extraWriteDirs []string, unixSockDirs []string) sandbox.Policy {
	policy := sandbox.DefaultPolicy(ws, false)
	policy.AllowLocalDebug = true
	if len(extraWriteDirs) > 0 {
		policy.ExtraWritePaths = append(slices.Clone(policy.ExtraWritePaths), extraWriteDirs...)
	}
	if len(unixSockDirs) > 0 {
		policy.LocalUnixSockets = append(slices.Clone(policy.LocalUnixSockets), unixSockDirs...)
	}
	return policy
}

func wrapAdapterSpec(spec procgroup.Spec, ws config.WorkspacePaths, sb sandboxRunnerConfig, extraWriteDirs, unixSockDirs []string) (procgroup.Spec, error) {
	if !sb.status.Available {
		spec.Env = withScratchEnv(spec.Env, ws.SandboxTmpDir)
		return spec, nil
	}
	policy := buildAdapterSandboxPolicy(ws, extraWriteDirs, unixSockDirs)
	return sandbox.Wrap(sb.selfExe, spec, policy)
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

// Both transports cancel the adapter's own context on Close, so a hostile
// adapter that ignores a closed stream is killed with its whole process group
// instead of blocking Wait forever.
type stdioAdapterTransport struct {
	proc      *procgroup.Process
	kill      context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

func (t *stdioAdapterTransport) Read(b []byte) (int, error)  { return t.proc.Stdout().Read(b) }
func (t *stdioAdapterTransport) Write(b []byte) (int, error) { return t.proc.Stdin().Write(b) }
func (t *stdioAdapterTransport) Close() error {
	t.closeOnce.Do(func() {
		_ = t.proc.Stdin().Close()
		t.kill()
		_, t.closeErr = t.proc.Wait()
	})
	return t.closeErr
}

func startStdioAdapter(procCtx context.Context, adapter ResolvedAdapter, ws config.WorkspacePaths, env []string, sb sandboxRunnerConfig) (io.ReadWriteCloser, error) {
	rawSpec := procgroup.Spec{
		Path: adapter.BinaryPath,
		Args: slices.Clone(adapter.Spec.Args),
		Dir:  ws.WorktreeRoot,
		Env:  env,
	}
	runSpec, err := wrapAdapterSpec(rawSpec, ws, sb, nil, nil)
	if err != nil {
		return nil, err
	}
	procCtx, kill := context.WithCancel(procCtx)
	proc, err := procgroup.Start(procCtx, runSpec)
	if err != nil {
		kill()
		return nil, err
	}
	go func() {
		defer crash.Recover()
		_, _ = io.Copy(io.Discard, proc.Stderr())
	}()
	return &stdioAdapterTransport{proc: proc, kill: kill}, nil
}

type unixAdapterTransport struct {
	conn      net.Conn
	proc      *procgroup.Process
	kill      context.CancelFunc
	sockDir   string
	closeOnce sync.Once
	closeErr  error
}

func (t *unixAdapterTransport) Read(b []byte) (int, error)  { return t.conn.Read(b) }
func (t *unixAdapterTransport) Write(b []byte) (int, error) { return t.conn.Write(b) }
func (t *unixAdapterTransport) Close() error {
	t.closeOnce.Do(func() {
		connErr := t.conn.Close()
		t.kill()
		_, waitErr := t.proc.Wait()
		_ = os.RemoveAll(t.sockDir)
		t.closeErr = errors.Join(connErr, waitErr)
	})
	return t.closeErr
}

// adapterOutput is what an adapter prints before it connects.
type adapterOutput struct {
	mu     sync.Mutex
	stderr strings.Builder
	ended  chan struct{} // closed once both streams have ended: the adapter is gone
}

func drainAdapter(proc *procgroup.Process) *adapterOutput {
	o := &adapterOutput{ended: make(chan struct{})}
	var streams sync.WaitGroup
	streams.Go(func() {
		defer crash.Recover()
		_, _ = io.Copy(io.Discard, proc.Stdout())
	})
	streams.Go(func() {
		defer crash.Recover()
		_, _ = io.Copy(o, proc.Stderr())
	})
	go func() {
		defer crash.Recover()
		streams.Wait()
		close(o.ended)
	}()
	return o
}

// Write keeps the first 4 KiB, which say why an adapter did not start.
func (o *adapterOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, _ = o.stderr.Write(p[:min(len(p), 4096-o.stderr.Len())])
	return len(p), nil
}

func (o *adapterOutput) stderrStart() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.TrimSpace(o.stderr.String())
}

func startUnixClientAdapter(
	procCtx context.Context,
	dialCtx context.Context,
	adapter ResolvedAdapter,
	ws config.WorkspacePaths,
	env []string,
	sb sandboxRunnerConfig,
) (io.ReadWriteCloser, error) {
	// Keep the socket path short (< 104 bytes on macOS sun_path) and inside a
	// fresh 0700 directory owned by kode so no other local user can race to
	// connect to it.
	rawSockDir, err := os.MkdirTemp("", "kdap-*")
	if err != nil {
		return nil, fmt.Errorf("create dap socket dir: %w", err)
	}
	cleanupSockDir := func() { _ = os.RemoveAll(rawSockDir) }

	if err := os.Chmod(rawSockDir, 0o700); err != nil {
		cleanupSockDir()
		return nil, fmt.Errorf("chmod dap socket dir: %w", err)
	}
	canonSockDir, err := sandbox.CanonicalPath(rawSockDir)
	if err != nil {
		cleanupSockDir()
		return nil, fmt.Errorf("canonicalize dap socket dir: %w", err)
	}
	info, err := os.Lstat(canonSockDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		cleanupSockDir()
		return nil, errors.New("dap socket dir failed 0700 ownership check")
	}

	sockPath := filepath.Join(canonSockDir, "s")
	var lc net.ListenConfig
	ln, err := lc.Listen(dialCtx, "unix", sockPath)
	if err != nil {
		cleanupSockDir()
		return nil, fmt.Errorf("listen dap unix socket: %w", err)
	}
	defer func() { _ = ln.Close() }()

	args := slices.Clone(adapter.Spec.Args)
	if adapter.Spec.ClientAddrArg == nil {
		cleanupSockDir()
		return nil, fmt.Errorf("adapter %s missing ClientAddrArg", adapter.Spec.Name)
	}
	args = append(args, adapter.Spec.ClientAddrArg(sockPath))

	rawSpec := procgroup.Spec{
		Path: adapter.BinaryPath,
		Args: args,
		Dir:  ws.WorktreeRoot,
		Env:  env,
	}
	runSpec, err := wrapAdapterSpec(rawSpec, ws, sb, []string{canonSockDir}, []string{canonSockDir})
	if err != nil {
		cleanupSockDir()
		return nil, err
	}

	procCtx, kill := context.WithCancel(procCtx)
	proc, err := procgroup.Start(procCtx, runSpec)
	if err != nil {
		kill()
		cleanupSockDir()
		return nil, err
	}
	// An adapter that never dials in (or fails to) is killed before Wait so a
	// hostile binary cannot hang debug_start past its launch timeout.
	abort := func() {
		_ = ln.Close()
		kill()
		_, _ = proc.Wait()
		cleanupSockDir()
	}
	output := drainAdapter(proc)
	fail := func(what string, cause error) error {
		abort()
		err := fmt.Errorf("%s %s", adapter.Spec.Name, what)
		if cause != nil {
			err = fmt.Errorf("%w: %w", err, cause)
		}
		if detail := output.stderrStart(); detail != "" {
			err = fmt.Errorf("%w (%s)", err, detail)
		}
		return err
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
			return nil, fail("could not connect", res.err)
		}
		// Unlink the socket immediately once the single adapter connection is
		// accepted so no second process can ever connect.
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return &unixAdapterTransport{
			conn:    res.conn,
			proc:    proc,
			kill:    kill,
			sockDir: canonSockDir,
		}, nil

	case <-output.ended:
		return nil, fail("exited before it connected", nil)

	case <-dialCtx.Done():
		return nil, fail("did not connect before timeout", dialCtx.Err())
	}
}
