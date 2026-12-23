package mcp

import (
	"context"
	"errors"
	"fmt"
)

// ensureConnected returns the live client of srv, connecting it first when no
// other caller did so while this one waited. A server revoked in another
// session is turned off instead. After a tools/list_changed the
// tool list is checked against the pin before the client is handed out. A check
// that fails stays due, and connMu keeps other calls waiting for its verdict.
func (m *Manager) ensureConnected(ctx context.Context, srv *managedServer) (rpcClient, error) {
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
	if srv.reverifyTools.Swap(false) {
		if err := m.verifyLiveToolsDigest(ctx, srv, cl); err != nil {
			srv.reverifyTools.Store(true)
			m.dropHungServer(ctx, srv, err)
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

// dropHungServer disconnects srv when err says that a request of ours timed out,
// not one the caller gave up on: a stdio server that hangs is killed at once, so
// no runaway child survives, and the next call starts a fresh one.
func (m *Manager) dropHungServer(ctx context.Context, srv *managedServer, err error) bool {
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return false
	}
	m.disconnectServer(srv, ConnError, fmt.Sprintf("request timed out after %s", srv.cfg.EffectiveTimeout()))
	return true
}

func (m *Manager) disconnectServer(srv *managedServer, nextState ConnState, errMsg string) {
	srv.mu.Lock()
	cl := srv.client
	srv.client = nil
	srv.state = nextState
	srv.lastErr = errMsg
	srv.mu.Unlock()
	if cl != nil {
		_ = cl.Close()
	}
}
