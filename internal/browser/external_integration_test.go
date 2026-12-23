//go:build integration

package browser_test

import (
	"compress/gzip"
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

// noSuchApp is a scheme nothing registers, so a failing test opens nothing.
const noSuchApp = "x-kode-test-noapp:"

// bothLoopbackNames lets a page embed a frame of another origin: the same
// server under its other name, which Chrome puts in a process of its own.
func bothLoopbackNames(cfg *config.Config, opts *browser.ManagerOptions) {
	localServerOnly(cfg, opts)
	cfg.Permissions.AllowDomains = append(cfg.Permissions.AllowDomains, "localhost")
}

// htmlPages serves each body as a page. OTHER in a body stands for the same
// server under its other name.
func htmlPages(mux *http.ServeMux, bodies map[string]string) {
	for path, body := range bodies {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			_, port, _ := net.SplitHostPort(r.Host)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, strings.ReplaceAll(body, "OTHER", "http://localhost:"+port))
		})
	}
}

// settled is the page's snapshot once it holds want.
func (ib *integrationBrowser) settled(t *testing.T, want string) {
	t.Helper()
	var last string
	for range 30 {
		if last = ib.run(t, "browser_snapshot", map[string]any{}).Content; strings.Contains(last, want) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the page never showed %q:\n%s", want, last)
}

// The ways an address reaches another application are shut: a page and its
// frames of another origin get no popup, the page cannot send itself off the
// web, a service worker cannot answer around kode, and a redirect off the web
// is refused.
func TestIntegrationBrowserPageStaysOnTheWeb(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	htmlPages(mux, map[string]string{
		"/popup": `<p id=o></p><script>o.textContent = "popup refused " + (window.open("about:blank") === null)</script>`,
		"/frame": `<p id=o>waiting</p><script>onmessage = e => o.textContent = e.data</script>` +
			`<iframe src="OTHER/inner"></iframe>`,
		"/inner": `<script>parent.postMessage("frame popup refused " + (window.open("about:blank") === null), "*")</script>`,
		"/leave": `<p id=o>waiting</p><script>navigation.addEventListener("navigate", e => o.textContent = "leaving refused " + e.defaultPrevented);` +
			`location.href = "` + noSuchApp + `top"</script>`,
		"/worker":      `<p id=o>waiting</p><script>navigator.serviceWorker.register("/sw.js").then(() => navigator.serviceWorker.ready).then(() => o.textContent = "worker ready")</script>`,
		"/from-worker": `<p>served by the server</p>`,
	})
	mux.HandleFunc("/sw.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = io.WriteString(w, `self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", e => e.waitUntil(clients.claim()));
self.addEventListener("fetch", e => { if (e.request.url.endsWith("/from-worker"))
  e.respondWith(new Response("<p>served by the worker</p>", {headers: {"Content-Type": "text/html"}})) })`)
	})
	mux.HandleFunc("/away", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", noSuchApp+"redirected")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/popup", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ib := startIntegrationBrowser(t, bothLoopbackNames)
	open := func(path string) string {
		t.Helper()
		out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + path})
		if out.IsError {
			t.Fatalf("browser_open %s: %s", path, out.Content)
		}
		return out.Content
	}
	for path, want := range map[string]string{
		"/popup": "popup refused true",
		"/frame": "frame popup refused true",
		"/leave": "leaving refused true",
		"/moved": "popup refused true",
	} {
		open(path)
		ib.settled(t, want)
	}

	open("/worker")
	ib.settled(t, "worker ready")
	open("/from-worker")
	ib.settled(t, "served by the server")

	if out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/away"}); !out.IsError || !strings.Contains(out.Content, "blocked") {
		t.Fatalf("a redirect off the web = %+v", out)
	}
}

// Handing a document back to Chrome keeps what the server sent: a compressed
// body longer than one read, text outside ASCII and every cookie. A document too
// long to hand back is refused with the reason.
func TestIntegrationBrowserDocumentArrivesWhole(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/packed", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Set-Cookie", "first=1")
		w.Header().Add("Set-Cookie", "second=2")
		zw := gzip.NewWriter(w)
		defer func() { _ = zw.Close() }()
		_, _ = io.WriteString(zw, `<title>Packed</title><!--`+strings.Repeat("filler ", 400_000)+`-->`+
			`<p id=end></p><script>end.textContent = "đến cuối trang " + document.cookie</script>`)
	})
	mux.HandleFunc("/huge", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<p>"+strings.Repeat("a", 9<<20))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ib := newIntegrationBrowser(t)
	if out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/packed"}); out.IsError {
		t.Fatalf("browser_open /packed: %s", out.Content)
	}
	ib.settled(t, "đến cuối trang first=1; second=2")

	out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/huge"})
	if !out.IsError || !strings.Contains(out.Content, "larger than 8 MiB") {
		t.Fatalf("a document over the limit = %+v", out)
	}
}
