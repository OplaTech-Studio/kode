package browser

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

func filesRig(t *testing.T) (*Manager, string) {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "repo")
	for name, text := range map[string]string{
		"repo/index.html": "<h1>home</h1>", "repo/site/index.html": "<h1>site</h1>", "repo/site/app.js": "1", "repo/a b.html": "space",
		"repo/.env": "KEY=1", "repo/private/list.txt": "names", "repo/.local/token.txt": "mine", "repo/my site/50%25.html": "odd", "repo/.git/config": "x", "secret.txt": "outside",
	} {
		p := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"out.html": filepath.Join(base, "secret.txt"), "env.html": ".env", "list.html": "private/list.txt", "token.html": ".local/token.txt", "local": ".local", "home": "."} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := config.ResolveWorkspace(dir, filepath.Join(base, "kode-home"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ws.HomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws.HomeDir, "key"), []byte("kode's own"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(ws.HomeDir, "key"), filepath.Join(dir, "key.html")); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Permissions.DenyPaths = append(cfg.Permissions.DenyPaths, "private/**", ".env")
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config: cfg.Permissions, WorktreeRoot: ws.WorktreeRoot, HomeKodeDir: ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return NewManager(ManagerOptions{Config: cfg, Workspace: ws, Authorizer: auth}), ws.WorktreeRoot
}

func TestFileAddress(t *testing.T) {
	t.Parallel()
	m, dir := filesRig(t)
	host := "http://" + m.filesHost
	for given, want := range map[string]string{
		"index.html":                host + "/index.html",
		"./site/":                   host + "/site/",
		".":                         host + "/",
		"site/index.html?tab=2#end": host + "/site/index.html?tab=2#end",
		"a b.html":                  host + "/a%20b.html",
		dir + "/index.html":         host + "/index.html",
		"file://" + dir + "/site":   host + "/site/",
		"home/index.html":           host + "/home/index.html",
		"file://" + dir + "/my%20site/50%2525.html?a=1#b": host + "/my%20site/50%2525.html?a=1#b",
		"file://" + dir + "/my site/50%25.html":           host + "/my%20site/50%2525.html",
		"file://localhost" + dir + "/a%20b.html":          host + "/a%20b.html",
		"file://localhost/etc/passwd":                     "file://localhost/etc/passwd",
		"https://example.com/index.html":                  "https://example.com/index.html",
		"file:///etc/passwd":                              "file:///etc/passwd", // for the check of addresses to refuse
		"javascript:alert(1)":                             "javascript:alert(1)",
	} {
		if got, err := m.fileAddress(given); err != nil || got != want {
			t.Errorf("%s = %s, %v, want %s", given, got, err, want)
		}
	}
	for given, want := range map[string]string{
		"example.com": "no file example.com", "../secret.txt": "dot stay private", "/etc/passwd": "outside of the workspace",
		".env": "dot stay private", "private/list.txt": "private/**", "out.html": "", "list.html": "private/**", "token.html": "dot stay private", "local/token.txt": "dot stay private",
	} {
		if got, err := m.fileAddress(given); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %s, %v, want an error with %q", given, got, err, want)
		}
	}
}

func TestPagesOfTheWorkspaceComeThroughTheProxy(t *testing.T) {
	t.Parallel()
	m, _ := filesRig(t)
	p, err := startEgressProxy(context.Background(), nil, m.proxyAllow, nil, m.serveFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: p.Addr()})}}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	t.Cleanup(client.CloseIdleConnections)
	ask := func(method, address string) (int, string, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), resp.Header.Get("Content-Type")
	}
	host := "http://" + m.filesHost
	for path, want := range map[string]struct {
		code       int
		body, kind string
	}{
		"/":                      {200, "<h1>home</h1>", "text/html"},
		"/site/":                 {200, "<h1>site</h1>", "text/html"},
		"/site":                  {301, "", ""},
		"/site/app.js":           {200, "1", "text/javascript"},
		"/none.css":              {404, "", ""},
		"/.env":                  {403, "", ""},
		"/.git/config":           {403, "", ""},
		"/env.html":              {403, "", ""},
		"/private/list.txt":      {403, "", ""},
		"/list.html":             {403, "", ""},
		"/out.html":              {403, "", ""},
		"/key.html":              {403, "", ""},
		"/site/../../secret.txt": {404, "", ""},
		"/%2e%2e/secret.txt":     {404, "", ""},
	} {
		if code, body, kind := ask(http.MethodGet, host+path); code != want.code || body != want.body || !strings.HasPrefix(kind, want.kind) {
			t.Errorf("%s = %d %q %q, want %+v", path, code, body, kind, want)
		}
	}
	if code, body, _ := ask(http.MethodHead, host+"/index.html"); code != 200 || body != "" {
		t.Errorf("HEAD = %d %q", code, body)
	}
	if code, _, _ := ask(http.MethodPost, host+"/index.html"); code != 405 {
		t.Errorf("POST = %d", code)
	}
	// A page of the workspace tells the name of the host to each site that it leads to, and a
	// page there could read any script of the project with it.
	script := m.serveFile(httptest.NewRequestWithContext(t.Context(), http.MethodGet, host+"/site/app.js", nil))
	_ = script.Body.Close()
	if script.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" || script.Header.Get("Referrer-Policy") != "same-origin" {
		t.Errorf("headers of a script: %v", script.Header)
	}
	// Who does not know the name gets nothing.
	for _, other := range []string{"http://workspace.localhost/index.html", "http://" + p.Addr() + "/index.html", host + ":80/index.html"} {
		if resp := m.serveFile(httptest.NewRequestWithContext(t.Context(), http.MethodGet, other, nil)); resp != nil {
			_ = resp.Body.Close()
			t.Errorf("%s = %d", other, resp.StatusCode)
		}
	}
}
