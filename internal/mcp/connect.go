package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// ensureConnected returns the live client of srv, connecting it first when no
// other caller did so while this one waited. A server revoked in another
// session is turned off instead. After a change the server announced, its offer
// is checked against the pin before the client is handed out. A check that fails
// stays due, and connMu keeps other calls waiting for its verdict.
func (m *Manager) ensureConnected(ctx context.Context, srv *managedServer) (rpcConn, error) {
	srv.connMu.Lock()
	defer srv.connMu.Unlock()
	srv.mu.Lock()
	cl := srv.client
	srv.mu.Unlock()
	if cl == nil || cl.Dead() {
		if err := m.connectServerLocked(ctx, srv); err != nil {
			return nil, err
		}
		srv.mu.Lock()
		cl = srv.client
		srv.mu.Unlock()
		if cl == nil {
			return nil, fmt.Errorf("MCP server %q is not connected", srv.name)
		}
	} else if err := m.heedRevocation(srv); err != nil {
		return nil, err
	}
	if srv.reverify.Swap(false) {
		if err := m.verifyLiveOffer(ctx, srv, cl); err != nil {
			srv.reverify.Store(true)
			m.dropHungServer(ctx, srv, cl, srv.cfg.EffectiveTimeout(), err)
			return nil, err
		}
	}
	return cl, nil
}

func (m *Manager) connectServer(ctx context.Context, srv *managedServer) error {
	srv.connMu.Lock()
	defer srv.connMu.Unlock()
	return m.connectServerLocked(ctx, srv)
}

func (m *Manager) connectServerLocked(ctx context.Context, srv *managedServer) error {
	if m.closed.Load() {
		return errClientClosed
	}
	srv.mu.Lock()
	if !srv.enabled {
		srv.state = ConnDisabled
		srv.mu.Unlock()
		return errors.New("server is disabled")
	}
	if trust := srv.trust; trust != TrustTrusted {
		srv.mu.Unlock()
		return fmt.Errorf("server %q is %s", srv.name, trust)
	}
	oldClient := srv.client
	srv.client = nil
	srv.mu.Unlock()

	if oldClient != nil {
		_ = oldClient.Close()
	}
	if err := m.heedRevocation(srv); err != nil {
		return err
	}

	if unset := srv.cfg.Unset(); len(unset) > 0 {
		m.emitNoticeOnce(fmt.Sprintf("MCP server %q refers to variables that are not set: %s; their ${...} is passed on as it is", srv.name, strings.Join(unset, ", ")))
	}

	if missing := srv.cfg.KeysNotSet(); len(missing) > 0 {
		m.emitNoticeOnce(fmt.Sprintf("MCP server %q starts without %s, which %s names for it and which has no value", srv.name, strings.Join(missing, ", "), srv.source.file()))
	}

	opCtx, cancel := context.WithTimeout(ctx, srv.cfg.EffectiveTimeout())
	defer cancel()
	client, err := m.openClient(opCtx, srv)
	if err != nil {
		return m.connectFailed(srv, nil, err)
	}
	caps, err := initialize(opCtx, client)
	if err != nil {
		return m.connectFailed(srv, client, err)
	}
	srv.reverify.Store(false) // a change announced from here on is checked
	got, err := readOffer(opCtx, srv.name, client, caps, func(s string) string { return m.scrubFrom(srv, s) })
	if err != nil {
		return m.connectFailed(srv, client, err)
	}

	// Before the client is handed out: another session may have pinned a
	// different offer or revoked the server since this one started.
	pin, err := m.checkPin(srv, client, got)
	if err != nil {
		return err
	}
	srv.mu.Lock()
	if m.closed.Load() || !srv.enabled || srv.trust != TrustTrusted {
		// Closed, disabled or untrusted while it was starting; do not leave
		// it running.
		srv.mu.Unlock()
		_ = client.Close()
		return errClientClosed
	}
	srv.pin = pin
	srv.client = client
	srv.offer, srv.candidate = got, offer{}
	srv.state = ConnConnected
	srv.lastErr = ""
	srv.mu.Unlock()
	m.noteMissing(srv, got)
	return nil
}

// noteMissing says what of a server that is used cannot be used.
func (m *Manager) noteMissing(srv *managedServer, got offer) {
	if n := len(got.leftOut); n > 0 {
		m.emitNoticeOnce(m.scrubFromAndSafe(srv, fmt.Sprintf("MCP server %q is used without %d of its %d tools (/mcp tools %s lists them): %s",
			srv.name, n, n+len(got.tools), srv.name, got.leftOut[0]), 400))
	}
	if got.promptsErr != nil {
		m.emitNoticeOnce(m.scrubFromAndSafe(srv, fmt.Sprintf("MCP server %q is used without its prompts: %s", srv.name, got.promptsErr), maxNoticeRunes))
	}
}

func (m *Manager) openClient(ctx context.Context, srv *managedServer) (rpcConn, error) {
	onChanged := func() { srv.reverify.Store(true) }
	if srv.cfg.IsStdio() {
		return m.openStdioClient(ctx, srv, onChanged)
	}
	return m.openHTTPClient(srv, onChanged)
}

// connectFailed turns srv off because of err. client is nil when there is none
// yet.
func (m *Manager) connectFailed(srv *managedServer, client rpcConn, err error) error {
	if client != nil {
		_ = client.Close() // which tells how its program ended
	}
	safeMsg := m.scrubFromAndSafe(srv, whyDown(srv, client, err), maxNoticeRunes)
	if errors.Is(err, context.Canceled) {
		safeMsg = "stopped while connecting, to try again: /mcp reconnect " + srv.name
	}
	srv.mu.Lock()
	if srv.client == client {
		srv.client = nil
	}
	srv.state = ConnError
	srv.lastErr = safeMsg
	srv.offer = offer{}
	srv.mu.Unlock()
	switch {
	case errors.As(err, new(refusedOffer)):
		m.emitNoticeOnce(fmt.Sprintf("MCP server %q rejected: %s", srv.name, safeMsg))
	default:
		m.emitNoticeOnce(fmt.Sprintf("MCP server %q is not connected: %s", srv.name, safeMsg))
	}
	return errors.New(safeMsg)
}

// blockModified turns srv off until the user has approved what it offers now.
func (m *Manager) blockModified(srv *managedServer, client rpcConn, got offer) error {
	srv.mu.Lock()
	if srv.client == client {
		srv.client = nil
	}
	srv.trust = TrustToolsModified
	srv.state = ConnBlocked
	srv.offer, srv.candidate = offer{}, got
	srv.lastErr = fmt.Sprintf("%s (/mcp trust %s)", TrustToolsModified, srv.name)
	srv.mu.Unlock()
	_ = client.Close()
	msg := fmt.Sprintf("MCP server %q blocked: tools or prompts modified since trust — run /mcp trust %s", srv.name, srv.name)
	m.emitNoticeOnce(msg)
	return errors.New(msg)
}

func (m *Manager) verifyLiveOffer(ctx context.Context, srv *managedServer, client rpcConn) error {
	opCtx, cancel := context.WithTimeout(ctx, srv.cfg.EffectiveTimeout())
	defer cancel()
	srv.mu.Lock()
	caps := srv.offer.caps
	srv.mu.Unlock()
	got, err := readOffer(opCtx, srv.name, client, caps, func(s string) string { return m.scrubFrom(srv, s) })
	if errors.As(err, new(refusedOffer)) {
		return m.connectFailed(srv, client, err)
	}
	if err != nil {
		return err
	}
	pin, err := m.checkPin(srv, client, got)
	if err != nil {
		return err
	}
	srv.mu.Lock()
	if m.closed.Load() || !srv.enabled || srv.trust != TrustTrusted {
		srv.mu.Unlock()
		_ = client.Close()
		return errClientClosed
	}
	srv.offer, srv.pin = got, pin
	srv.mu.Unlock()
	m.noteMissing(srv, got)
	return nil
}

func (m *Manager) openStdioClient(ctx context.Context, srv *managedServer, onChanged func()) (rpcConn, error) {
	cmdPath, err := m.resolveStdioBinary(srv)
	if err != nil {
		return nil, err
	}
	dir := m.opts.Workspace.WorktreeRoot
	sandboxTmp := ""
	var policy *sandbox.Policy
	if srv.source.IsProject() {
		srv.mu.Lock()
		p := sandbox.DefaultPolicy(m.opts.Workspace, srv.network)
		srv.mu.Unlock()
		if auth := m.opts.Authorizer; auth != nil { // nobody has seen what it reads
			hidden, _ := auth.DeniedPlaces(ctx)
			p.DenyReadPaths = append(p.DenyReadPaths, hidden...)
		}
		policy = &p
		sandboxTmp = m.opts.Workspace.SandboxTmpDir
	}
	env := config.MCPServerEnv(srv.cfg, sandboxTmp)
	spec := StdioSpec{
		Server:  srv.name,
		Command: cmdPath,
		Args:    slices.Clone(srv.cfg.Filled().Args),
		Dir:     dir,
		Env:     env,
		Policy:  policy,
	}

	scrub := func(s string) string { return m.scrubFrom(srv, s) }
	starter := m.opts.StdioStarter
	if starter == nil {
		starter = func(startCtx context.Context, sp StdioSpec) (io.ReadWriteCloser, error) {
			return startStdioProcess(startCtx, m.opts.SelfExecutable, m.opts.SandboxStatus, sp, scrub)
		}
	}
	if m.opts.StdioStarter == nil {
		if err := checkProgram(cmdPath, srv.cfg.Command, srv.source); err != nil {
			return nil, err
		}
	}
	transport, err := starter(ctx, spec)
	if err != nil {
		return nil, err
	}
	patience := noisePatience
	if srv.cfg.Timeout > 0 { // the user knows how long it takes
		patience = 0
	}
	return newStdioClient(transport, onChanged, scrub, patience), nil
}

func (m *Manager) resolveStdioBinary(srv *managedServer) (string, error) {
	// Messages have the command as it is written, without the value of a variable.
	rawCmd, written := strings.TrimSpace(srv.cfg.Filled().Command), srv.cfg.Command
	hint := ""
	if strings.ContainsAny(written, " \t") {
		hint = "; command is the program alone, and what follows it goes into args"
	}
	if rawCmd == "" {
		return "", errors.New("empty stdio command")
	}
	if !strings.ContainsRune(rawCmd, filepath.Separator) {
		resolved, err := m.lookPath(rawCmd)
		if err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return "", fmt.Errorf("there is no program %s in your PATH · install it, or check its command in %s%s", written, srv.source.file(), hint)
			}
			return "", fmt.Errorf("the program %s cannot be found: %w", written, err)
		}
		absBin, absErr := filepath.Abs(resolved)
		if absErr != nil {
			return "", absErr
		}
		// Never let '.' in PATH trick a global server into executing a trojan binary inside the worktree.
		if !srv.source.IsProject() && m.isInsideWorktree(absBin) {
			return "", fmt.Errorf("refusing global MCP binary %q resolved inside repository worktree", written)
		}
		return absBin, nil
	}

	if filepath.IsAbs(rawCmd) {
		return filepath.Clean(rawCmd), nil
	}
	if !srv.source.IsProject() {
		return "", fmt.Errorf("global MCP server command %q must be an absolute path or binary name in PATH%s", written, hint)
	}
	// Worktree-relative command for a trusted, sandboxed project server: verify confinement.
	if pathguard.CheckAll(m.guards, rawCmd) != nil {
		return "", fmt.Errorf("project MCP command %q escapes workspace confinement", written)
	}
	return filepath.Join(m.opts.Workspace.WorktreeRoot, filepath.Clean(rawCmd)), nil
}

func (m *Manager) isInsideWorktree(absPath string) bool {
	if len(m.guards) == 0 {
		return false
	}
	loc, err := m.guards[0].Locate(absPath)
	if err != nil {
		return true
	}
	if loc.InWorktree {
		return true
	}
	dirLoc, dErr := m.guards[0].Locate(filepath.Dir(absPath))
	return dErr != nil || dirLoc.InWorktree
}

// dropHungServer disconnects srv when err says that a request of ours timed out,
// not one the caller gave up on: a stdio server that hangs is killed at once, so
// no runaway child survives, and the next call starts a fresh one.
func (m *Manager) dropHungServer(ctx context.Context, srv *managedServer, client rpcConn, timeout time.Duration, err error) bool {
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return false
	}
	m.dropClient(srv, client, fmt.Sprintf("request timed out after %s", timeout))
	return true
}

// dropClient closes client because of why. Another call may have connected srv anew
// meanwhile, and then that connection stays.
func (m *Manager) dropClient(srv *managedServer, client rpcConn, why string) {
	srv.mu.Lock()
	if srv.client == client {
		srv.client, srv.state, srv.lastErr = nil, ConnError, why
	}
	srv.mu.Unlock()
	_ = client.Close()
}

func (m *Manager) disconnectServer(srv *managedServer, nextState ConnState) {
	srv.mu.Lock()
	cl := srv.client
	srv.client = nil
	srv.state = nextState
	srv.lastErr = ""
	srv.mu.Unlock()
	if cl != nil {
		_ = cl.Close()
	}
}
