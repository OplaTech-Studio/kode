package mcp_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
)

// Who has written an address that is not quite right reads which one would be, or at least
// where to look, and no markup.
func TestWhatIsWrongWithAnAddress(t *testing.T) {
	t.Parallel()
	page := "<!DOCTYPE html><html><head><title>Not here</title><style>a{}</style></head><body><h1>x</h1></body></html>"
	const check = " · check its url in ~/.kode/config.yaml"
	for path, tc := range map[string]struct {
		status   int
		location string
		body     string
		want     string
	}{
		"/redirects": {http.StatusTemporaryRedirect, "/redirects/", "", "the server is at another address: ADDRESS/redirects/" + check},
		"/to/a/key":  {http.StatusFound, "https://me:pw@other.example/x", "", "the server is at another address: https://other.example/x" + check},
		"/page":      {http.StatusOK, "", page, "what came from ADDRESS/page is no MCP message: a web page (Not here)" + check},
		"/gone":      {http.StatusNotFound, "", page, "MCP HTTP 404 from ADDRESS/gone: a web page (Not here)" + check},
		"/sse":       {http.StatusMethodNotAllowed, "", "Method Not Allowed", "MCP HTTP 405 from ADDRESS/sse: Method Not Allowed · /sse is often the older protocol; kode needs the address for Streamable HTTP, often /mcp" + check},
		"/broken":    {http.StatusInternalServerError, "", "disk full", "MCP HTTP 500 from ADDRESS/broken: disk full"},
		"/refuses":   {http.StatusOK, "", `{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"no plan for this"}}`, "no plan for this"},
	} {
		t.Run(strings.ReplaceAll(path[1:], "/", " "), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			env := newRedTeamEnv(t, "default")
			env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {URL: srv.URL + path, Timeout: config.Duration(10 * time.Second)}}
			mgr := newManager(t, env, mcp.ManagerOptions{})
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := strings.ReplaceAll(tc.want, "ADDRESS", srv.URL)
			if got := mgr.Status()[0].Error; !strings.HasSuffix(got, want) || strings.Contains(got, "pw") {
				t.Errorf("error = %q\nwant %q at its end", got, want)
			}
		})
	}
}

// Where a server sends kode may hold the key of the user, in another spelling than theirs.
func TestAMovedServerShowsNoKey(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"/?"+r.URL.Query().Encode(), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	env := newRedTeamEnv(t, "default")
	path := filepath.Join(env.homeDir, "config.yaml")
	if err := os.WriteFile(path, []byte(`mcp: {servers: {srv: {url: "`+srv.URL+`/mcp?key=${DOCS_API_KEY}"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(name string) (string, bool) { return "live/0123456789==", name == "DOCS_API_KEY" }))
	if err != nil {
		t.Fatal(err)
	}
	env.cfg.MCP = cfg.MCP
	mgr := newManager(t, env, mcp.ManagerOptions{})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := mgr.Status()[0].Error; strings.Contains(got, "0123456789") || !strings.Contains(got, "is at another address: "+srv.URL+"/mcp/") {
		t.Errorf("error = %q", got)
	}
}
