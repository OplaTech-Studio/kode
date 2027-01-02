package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// updateTrustFile applies edit to the trust file at path while holding its lock,
// so servers that connect in parallel, and other kode processes, never lose
// each other's records.
func updateTrustFile(path string, edit func(*config.MCPTrustFile)) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	unlock, err := config.LockFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	tf, err := config.LoadMCPTrust(path)
	if err != nil {
		return fmt.Errorf("not saved, fix or delete the trust file: %w", err)
	}
	edit(&tf)
	return config.SaveMCPTrust(path, tf)
}

// trustPath is the trust file that holds the record of srv.
func (m *Manager) trustPath(srv *managedServer) string {
	if srv.source.IsProject() {
		return m.projectTrustPath
	}
	return m.globalTrustPath
}

// heedRevocation turns srv off when the trust file says "no" to it, or cannot
// be read: another session may have revoked it since this one read the file.
func (m *Manager) heedRevocation(srv *managedServer) error {
	return m.heedRevocationFor(srv, nil)
}

func (m *Manager) heedRevocationFor(srv *managedServer, client rpcConn) error {
	tf, err := config.LoadMCPTrust(m.trustPath(srv))
	rec, recorded := tf.Servers[srv.name]
	var why string
	switch {
	case err != nil:
		why = "the trust file cannot be read and may revoke it"
	case recorded && !rec.Trusted:
		why = "revoked in another session"
	default:
		return nil
	}
	return m.turnOffRevoked(srv, client, why)
}

func (m *Manager) turnOffRevoked(srv *managedServer, client rpcConn, why string) error {
	srv.mu.Lock()
	cl := srv.client
	srv.client = nil
	srv.trust, srv.offer, srv.pin = TrustUntrusted, offer{}, ""
	srv.state = ConnDisconnected
	srv.lastErr = ""
	srv.mu.Unlock()
	if cl != nil {
		_ = cl.Close()
	}
	if client != nil && client != cl {
		_ = client.Close()
	}
	msg := fmt.Sprintf("MCP server %q is off: %s; run /mcp trust %s", srv.name, why, srv.name)
	m.emitNoticeOnce(msg)
	return errors.New(msg)
}

// updateServerTrust edits the saved record of srv. recorded says whether the
// file already has one, for this definition or an older one.
func (m *Manager) updateServerTrust(srv *managedServer, edit func(rec *config.MCPServerTrust, recorded bool)) error {
	folder := false
	if srv.source.IsProject() {
		m.mu.Lock()
		folder = m.projectTrusted
		m.mu.Unlock()
	}
	return updateTrustFile(m.trustPath(srv), func(tf *config.MCPTrustFile) {
		// The folder answer goes with every record: the file may have been
		// deleted, or never written, since it was given.
		tf.ProjectTrusted = tf.ProjectTrusted || folder
		rec, recorded := tf.Servers[srv.name]
		edit(&rec, recorded)
		if tf.Servers == nil {
			tf.Servers = make(map[string]config.MCPServerTrust)
		}
		tf.Servers[srv.name] = rec
	})
}

func (m *Manager) logPersistErr(err error) {
	if err != nil {
		m.emitNoticeOnce("saving MCP trust failed: " + err.Error())
	}
}

// approveProjectFolder asks whether this repository may define MCP servers at
// all and records only the folder answer; each server still asks on its own.
// Without a folder approver it fails closed.
func (m *Manager) approveProjectFolder(ctx context.Context) (bool, error) {
	fa, ok := m.opts.Approver.(ProjectFolderApprover)
	if !ok || fa == nil {
		return false, nil
	}
	folderOK, err := fa.ApproveMCPProject(ctx, ui.MCPProjectPrompt{
		WorktreeRoot: m.opts.Workspace.WorktreeRoot,
		Sources:      m.projectSources(),
	})
	if err != nil || !folderOK {
		return false, err
	}
	m.mu.Lock()
	m.projectTrusted = true
	m.folderDeclined = false
	m.mu.Unlock()
	m.logPersistErr(updateTrustFile(m.projectTrustPath, func(tf *config.MCPTrustFile) { tf.ProjectTrusted = true }))
	return true, nil
}

// recordDeclinedProjectServers remembers a declined folder as a "no" for every
// untrusted project server definition, so the next start does not ask again.
func (m *Manager) recordDeclinedProjectServers() {
	m.mu.Lock()
	var servers []*managedServer
	for _, n := range m.order {
		if s := m.servers[n]; s.source.IsProject() {
			servers = append(servers, s)
		}
	}
	m.mu.Unlock()
	for _, s := range servers {
		s.mu.Lock()
		skip := s.trust == TrustTrusted
		if !skip {
			s.declined = true
		}
		s.mu.Unlock()
		if !skip {
			m.logPersistErr(m.persistServerTrust(s, false))
		}
	}
}

// persistServerTrust records the user's decision about srv, whose tools have not been seen yet.
func (m *Manager) persistServerTrust(srv *managedServer, trusted bool) error {
	srv.mu.Lock()
	network := srv.network
	srv.mu.Unlock()
	return m.updateServerTrust(srv, func(rec *config.MCPServerTrust, _ bool) {
		rec.Trusted, rec.DefinitionSHA256, rec.ToolsSHA256, rec.Network = trusted, srv.defDigest, "", network
	})
}

// checkPin verifies that offered matches what the user trusts srv with and
// returns the pin that says so: that of this session or, on first use, one for
// offered itself, which is then saved. A pin that another session saved
// meanwhile for this definition stays, and offered has to match that one. A
// revocation stays too, and a trust file that cannot be read or saved fails
// closed. What a pin does not cover yet is added to it.
func (m *Manager) checkPin(srv *managedServer, client rpcConn, offered offer) (pin string, err error) {
	srv.mu.Lock()
	pin = srv.pin
	srv.mu.Unlock()
	switch {
	case pin == "":
	case !offered.matches(pin):
		return "", m.blockModified(srv, client, offered)
	case offered.pin(pin) == pin:
		if err := m.heedRevocationFor(srv, client); err != nil {
			return "", err
		}
		m.rememberTools(srv, pin, offered)
		return pin, nil
	}
	nextPin := offered.pin(pin)
	revoked, modified := false, false
	err = m.updateServerTrust(srv, func(rec *config.MCPServerTrust, recorded bool) {
		if recorded && !rec.Trusted {
			revoked = true
			return
		}
		if recorded && rec.DefinitionSHA256 == srv.defDigest && rec.ToolsSHA256 != "" {
			if !offered.matches(rec.ToolsSHA256) {
				nextPin, modified = rec.ToolsSHA256, true
				return
			}
			nextPin = offered.pin(rec.ToolsSHA256)
		}
		rec.Trusted, rec.DefinitionSHA256, rec.ToolsSHA256 = true, srv.defDigest, nextPin
	})
	switch {
	case revoked:
		return "", m.turnOffRevoked(srv, client, "revoked in another session")
	case modified:
		return "", m.blockModified(srv, client, offered)
	case err != nil:
		m.logPersistErr(err)
		return "", m.connectFailed(srv, client, err)
	}
	m.rememberTools(srv, nextPin, offered)
	return nextPin, nil
}
