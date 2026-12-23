package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// updateTrustFile applies edit to the trust file at path while holding a flock,
// so servers that connect in parallel, and other kode processes, never lose
// each other's records.
func updateTrustFile(path string, edit func(*config.MCPTrustFile)) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create MCP trust dir: %w", err)
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open MCP trust lock: %w", err)
	}
	defer func() { _ = lock.Close() }() // closing drops the flock
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock MCP trust file: %w", err)
	}
	tf, err := config.LoadMCPTrust(path)
	if err != nil {
		return fmt.Errorf("not saved, fix or delete the trust file: %w", err)
	}
	edit(&tf)
	return config.SaveMCPTrust(path, tf)
}

// updateServerTrust edits the saved record of srv. recorded says whether the
// file already has one, for this definition or an older one.
func (m *Manager) updateServerTrust(srv *managedServer, edit func(rec *config.MCPServerTrust, recorded bool)) error {
	path := m.globalTrustPath
	folder := false
	if srv.source.IsProject() {
		path = m.projectTrustPath
		m.mu.Lock()
		folder = m.projectTrusted
		m.mu.Unlock()
	}
	return updateTrustFile(path, func(tf *config.MCPTrustFile) {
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

// persistServerTrust records the user's decision about srv.
func (m *Manager) persistServerTrust(srv *managedServer, trusted bool, toolsDigest string) error {
	return m.updateServerTrust(srv, func(rec *config.MCPServerTrust, _ bool) {
		rec.Trusted, rec.DefinitionSHA256, rec.ToolsSHA256 = trusted, srv.defDigest, toolsDigest
	})
}

// pinInForce returns the digest that the tool list srv offers has to match: the
// pin of this session or, on first use, offered itself, which is then saved. A
// pin that another session saved meanwhile for this definition stays and is the
// one returned. A revocation stays too.
func (m *Manager) pinInForce(srv *managedServer, offered string) string {
	srv.mu.Lock()
	pin := srv.pinnedToolsDigest
	srv.mu.Unlock()
	if pin != "" {
		return pin
	}
	pin = offered
	m.logPersistErr(m.updateServerTrust(srv, func(rec *config.MCPServerTrust, recorded bool) {
		if recorded && !rec.Trusted {
			return
		}
		if recorded && rec.DefinitionSHA256 == srv.defDigest && rec.ToolsSHA256 != "" {
			pin = rec.ToolsSHA256
			return
		}
		rec.Trusted, rec.DefinitionSHA256, rec.ToolsSHA256 = true, srv.defDigest, offered
	}))
	return pin
}
