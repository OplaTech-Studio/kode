package slash_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
)

// The next session connects, fails, and says why: with the key that /import had moved away?
func TestErrorsShowNoImportedKey(t *testing.T) {
	ws, _ := importHome(t)
	const key, webKey, namedKey = "a1b2c3d4e5f6a7b8c9d0", "f0e1d2c3b4a5f6e7d8c9", "0f9e8d7c6b5a4f3e2d1c"
	// Many a server names the path in its 404.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Cannot POST "+r.URL.Path, http.StatusNotFound)
	}))
	defer srv.Close()
	text := `{"mcpServers":{
	"web":{"type":"http","url":"` + srv.URL + `/s/` + webKey + `/mcp"},
	"pos":{"command":"/bin/sh","args":["-c","echo \"bad key $0\" >&2; exit 1","` + key + `"]},
	"named":{"command":"/bin/sh","args":["-c","echo \"bad key $1\" >&2; exit 1","--token","` + namedKey + `"]}}}`
	if err := os.WriteFile(filepath.Join(ws.UserHomeDir, ".claude.json"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	_, out := importChosen(t, ws, []string{"web", "pos", "named"})
	if !strings.Contains(out, "3 MCP servers imported") {
		t.Fatal(out)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(ws.HomeDir, "config.yaml")), config.WithDotEnvPath(filepath.Join(ws.HomeDir, ".env")), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	m, err := mcp.NewManager(mcp.ManagerOptions{Config: cfg, Workspace: ws})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	_ = m.DiscoverStartup(t.Context()) // none of them can be reached
	for _, s := range m.Status() {
		for _, k := range []string{key, webKey, namedKey} {
			if strings.Contains(s.Error+s.Endpoint, k) {
				t.Errorf("the status of %s shows its key", s.Name)
			}
		}
	}
	for _, n := range m.Notices() {
		if strings.Contains(n, key) || strings.Contains(n, webKey) || strings.Contains(n, namedKey) {
			t.Errorf("a notice shows the key: %s", n)
		}
	}
}
