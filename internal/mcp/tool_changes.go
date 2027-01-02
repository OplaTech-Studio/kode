package mcp

// Which tools of a server are others than those that the user has approved.

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// toolRecord has the digest of each tool, by its own name, of the list with the digest List.
type toolRecord struct {
	List  string            `json:"list"`
	Tools map[string]string `json:"tools"`
}

const maxToolRecordsBytes = 1 << 20

// toolRecordsPath is a file of its own beside the trust file, which an older kode that runs
// at the same time refuses to read, with every server in it, when it finds a new key there.
func (m *Manager) toolRecordsPath(srv *managedServer) string {
	trust := m.trustPath(srv)
	if trust == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(trust), "mcp-tools.json")
}

// readToolRecords returns the records at path by server. Trust does not hang on them: where
// there are none that can be read, kode only cannot say what has changed.
func readToolRecords(path string) map[string]toolRecord {
	records := map[string]toolRecord{}
	if raw, err := config.ReadRegularFileMax(path, maxToolRecordsBytes); err != nil || json.Unmarshal(raw, &records) != nil || records == nil {
		return map[string]toolRecord{}
	}
	return records
}

// latestTools is the digest of the tools that the user has approved last.
func latestTools(pin string) string {
	latest, _, _ := strings.Cut(strings.TrimSpace(pin), " ")
	return readApproval(latest).tools
}

// rememberTools keeps what the tools of srv are, when o is what the user has approved last.
func (m *Manager) rememberTools(srv *managedServer, pin string, o offer) {
	path := m.toolRecordsPath(srv)
	if path == "" || latestTools(pin) != o.toolsDigest || readToolRecords(path)[srv.name].List == o.toolsDigest {
		return
	}
	unlock, err := config.LockFile(path)
	if err != nil {
		m.logPersistErr(err)
		return
	}
	defer unlock()
	records := readToolRecords(path)
	records[srv.name] = toolRecord{List: o.toolsDigest, Tools: o.digests}
	encoded, err := json.Marshal(records)
	if err == nil {
		err = config.AtomicWriteFile(path, encoded, 0o600)
	}
	m.logPersistErr(err)
}

// rememberedTools are the digests of the tools that the user has approved last, nil when they
// are not known, as after a start of a kode that kept none.
func (m *Manager) rememberedTools(srv *managedServer, pin string) map[string]string {
	if record := readToolRecords(m.toolRecordsPath(srv))[srv.name]; record.List != "" && record.List == latestTools(pin) {
		return record.Tools
	}
	return nil
}

// changesSince compares the tools of o with the digests of those approved last.
func (o offer) changesSince(approved map[string]string) (c ui.MCPToolChanges) {
	if approved == nil {
		return c
	}
	c.Known = true
	for name, digest := range o.digests {
		switch was, known := approved[name]; {
		case !known:
			c.New = append(c.New, name)
		case was != digest:
			c.Changed = append(c.Changed, name)
		}
	}
	for name := range approved {
		if _, there := o.digests[name]; !there {
			c.Gone = append(c.Gone, name)
		}
	}
	slices.Sort(c.New)
	slices.Sort(c.Changed)
	slices.Sort(c.Gone)
	return c
}
