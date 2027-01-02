//go:build integration

package browser_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// servePages serves each page by its path.
func servePages(t *testing.T, pages map[string]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, ok := pages[r.URL.Path]
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if strings.HasSuffix(r.URL.Path, ".csv") {
			w.Header().Set("Content-Type", "text/csv")
			w.Header().Set("Content-Disposition", `attachment; filename="report.csv"`)
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			page = "<title>Not here</title><p>Nothing at this address</p>"
		}
		_, _ = io.WriteString(w, page)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Trouble that a person sees at once is told in the result, and none of it ends the browser.
func TestIntegrationBrowserOutlivesItsPages(t *testing.T) {
	address := servePages(t, map[string]string{
		"/":           `<title>Tools</title><a href="/report.csv">Export</a><label>File <input type="file"></label>`,
		"/report.csv": "a,b\n",
		"/loop":       `<title>Loop</title><button onclick="for(;;){}">Hang</button>`,
		"/large":      `<title>Large</title><table></table><script>document.querySelector("table").innerHTML = ("<tr>" + "<td>cell</td>".repeat(8)).repeat(2200)</script>`,
	})
	ib := startIntegrationBrowser(t, func(cfg *config.Config, opts *browser.ManagerOptions) {
		localServerOnly(cfg, opts)
		opts.LoadTimeout, opts.CallTimeout = 8*time.Second, 8*time.Second
	})
	open := func(path, want string) {
		t.Helper()
		if out := ib.run(t, "browser_open", map[string]any{"url": address + path}); !strings.Contains(out.Content, want) {
			t.Errorf("%s: want %q in %+v", path, want, out)
		}
	}
	click := func(role, label, want string) {
		t.Helper()
		snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
		if out := ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, role, label)}); !strings.Contains(out.Content, want) {
			t.Errorf("%s: want %q in %+v", label, want, out)
		}
	}
	open("/", `title="Tools"`)
	click("link", "Export", "offered a file to download")
	click("button", "File", "asked for a file of this computer")
	open("/report.csv", "a file to download, not a page")
	open("/missing", `(the server answered HTTP 404)`)
	pid := ib.mgr.PID()
	open("/large", `title="Large"`)
	if out := ib.run(t, "browser_snapshot", map[string]any{}); !out.IsError || !strings.Contains(out.Content, "more elements than can be read at once") {
		t.Errorf("the snapshot of a large page: %.300s", out.Content)
	}
	open("/loop", `title="Loop"`)
	click("button", "Hang", "does not answer")
	open("/", `title="Tools"`)
	if ib.mgr.PID() != pid {
		t.Error("the browser was started again, without what it had signed in to")
	}

	unused, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = unused.Close()
	if out := ib.run(t, "browser_open", map[string]any{"url": "http://" + unused.Addr().String() + "/"}); !strings.Contains(out.Content, "no server listens at "+unused.Addr().String()) {
		t.Errorf("a server that is not started: %+v", out)
	}
	if out := ib.run(t, "browser_snapshot", map[string]any{}); !strings.Contains(out.Content, "could not be loaded") {
		t.Errorf("the snapshot after that: %+v", out)
	}
}
