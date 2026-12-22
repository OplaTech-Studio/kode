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
	if srv.source.IsProject() {
		path = m.projectTrustPath
	}
	return updateTrustFile(path, func(tf *config.MCPTrustFile) {
		rec, recorded := tf.Servers[srv.name]
		edit(&rec, recorded)
		if tf.Servers == nil {
			tf.Servers = make(map[string]config.MCPServerTrust)
		}
		tf.Servers[srv.name] = rec
	})
}

// persistServerTrust records the user's decision about srv.
func (m *Manager) persistServerTrust(srv *managedServer, trusted bool, toolsDigest string) error {
	return m.updateServerTrust(srv, func(rec *config.MCPServerTrust, _ bool) {
		rec.Trusted, rec.DefinitionSHA256, rec.ToolsSHA256 = trusted, srv.defDigest, toolsDigest
	})
}

// pinFirstUse records the tool list a trusted server offered while it had no
// pin. A revocation, or a pin another session saved meanwhile, stays.
func (m *Manager) pinFirstUse(srv *managedServer, toolsDigest string) error {
	return m.updateServerTrust(srv, func(rec *config.MCPServerTrust, recorded bool) {
		if recorded && (!rec.Trusted || rec.DefinitionSHA256 == srv.defDigest && rec.ToolsSHA256 != "") {
			return
		}
		rec.Trusted, rec.DefinitionSHA256, rec.ToolsSHA256 = true, srv.defDigest, toolsDigest
	})
}
