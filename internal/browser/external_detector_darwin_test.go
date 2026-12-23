//go:build integration

package browser_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// openDetector kills a process the moment it asks macOS to open something, so
// no application is ever opened. Pages here may name a real scheme only because
// Chrome runs under it.
const openDetector = `(version 1)(allow default)(deny lsopen (with send-signal SIGKILL))`

// requireDetector fails unless the profile still kills. The probe asks for
// Finder, hidden and in the background: it is already running, so a detector
// that stopped working shows nothing.
func requireDetector(t *testing.T) {
	t.Helper()
	res, err := procgroup.Run(t.Context(), procgroup.Spec{
		Path: "/usr/bin/sandbox-exec",
		Args: []string{"-p", openDetector, "/usr/bin/open", "-g", "-j", "-b", "com.apple.finder"},
	})
	if res.ExitCode == 0 {
		t.Fatalf("the open detector let an application be opened (err=%v)", err)
	}
}

// No page reaches another application: not by script, link, form, refresh or
// redirect, from the page itself or from a frame of any kind or origin, with or
// without a click. Chrome hands mailto: to the mail application without asking,
// so it stands for all of them. With the protections off, every page here and
// every click whose address kode cannot see reached that hand-off.
func TestIntegrationBrowserOpensNoOtherApplication(t *testing.T) {
	requireDetector(t)

	const mail = "mailto:nobody@example.invalid"
	loads := map[string]string{
		"/location":       `<script>location.href = "` + mail + `"</script>`,
		"/upper":          `<script>location.href = "  MailTo:nobody@example.invalid"</script>`,
		"/replace":        `<script>setTimeout(() => location.replace("` + mail + `"), 100)</script>`,
		"/anchor":         `<a id=a href="` + mail + `">x</a><script>a.click()</script>`,
		"/meta":           `<meta http-equiv=refresh content="0;url=` + mail + `">`,
		"/form":           `<form id=f action="` + mail + `"></form><script>f.submit()</script>`,
		"/post":           `<form id=f method=post action="` + mail + `"><input name=a></form><script>f.submit()</script>`,
		"/iframe":         `<iframe src="` + mail + `"></iframe>`,
		"/srcdoc":         `<iframe srcdoc="<script>location.href='` + mail + `'</script>"></iframe>`,
		"/blank-frame":    `<iframe id=f></iframe><script>f.contentWindow.location = "` + mail + `"</script>`,
		"/object":         `<object data="` + mail + `" type="text/html"></object>`,
		"/allow-attr":     `<iframe sandbox="allow-scripts allow-popups allow-top-navigation" srcdoc="<script>location.href='` + mail + `'</script>"></iframe>`,
		"/frame":          `<iframe src="OTHER/location"></iframe>`,
		"/frame-meta":     `<iframe src="OTHER/meta"></iframe>`,
		"/frame-redirect": `<iframe src="OTHER/redirect"></iframe>`,
		"/nested":         `<iframe src="OTHER/frame"></iframe>`,
		"/vector":         `<iframe src="/drawing"></iframe>`,
	}
	// The address is not on the element, so kode's own check of a click's
	// target cannot see it.
	hidden := map[string]string{
		"/popup": `<button onclick="window.open('` + mail + `')">go</button>`,
		"/later": `<button onclick="setTimeout(() => location.href = '` + mail + `', 100)">go</button>`,
	}
	// The address is on the element, and kode refuses the click itself.
	named := map[string][2]string{
		"/link":       {"link", `<a href="` + mail + `">go</a>`},
		"/link-blank": {"link", `<a href="` + mail + `" target=_blank>go</a>`},
		"/form-blank": {"button", `<form action="` + mail + `" target=_blank><button>go</button></form>`},
	}
	mux := http.NewServeMux()
	htmlPages(mux, loads)
	htmlPages(mux, hidden)
	for path, element := range named {
		htmlPages(mux, map[string]string{path: element[1]})
	}
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", mail)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/refresh-header", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Refresh", "0;url="+mail)
		_, _ = io.WriteString(w, "<p>x</p>")
	})
	mux.HandleFunc("/drawing", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"><script>location.href="`+mail+`"</script></svg>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var launches atomic.Int32
	ib := startIntegrationBrowser(t, func(cfg *config.Config, opts *browser.ManagerOptions) {
		bothLoopbackNames(cfg, opts)
		// Chrome cannot start its own sandbox inside the detector's, so it
		// runs without one here, on these pages only.
		opts.Starter = func(ctx context.Context, spec procgroup.Spec, bg procgroup.BackgroundOptions) (*procgroup.Background, error) {
			launches.Add(1)
			spec.Args = append([]string{"-p", openDetector, spec.Path, "--no-sandbox"}, spec.Args...)
			spec.Path = "/usr/bin/sandbox-exec"
			return procgroup.StartBackground(ctx, spec, bg)
		}
	})

	alive := func(after string) {
		t.Helper()
		time.Sleep(300 * time.Millisecond) // Chrome hands an address over after the page settles
		if launches.Load() != 1 || !ib.mgr.Running() {
			t.Fatalf("%s, or a page just before it, asked macOS to open an application", after)
		}
	}
	open := func(path string) {
		t.Helper()
		if out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + path}); out.IsError {
			alive(path)
			t.Fatalf("%s did not load, so it checks nothing: %s", path, out.Content)
		}
	}
	click := func(path, role string) tools.CallOutput {
		t.Helper()
		open(path)
		snap := ib.run(t, "browser_snapshot", map[string]any{})
		return ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap.Content, role, "go")})
	}

	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/redirect"})
	alive("/redirect")
	open("/refresh-header")
	alive("/refresh-header")
	for path := range loads {
		open(path)
		alive(path)
	}
	for path := range hidden {
		click(path, "button")
		alive(path)
	}
	for path, element := range named {
		if out := click(path, element[0]); !out.IsError || !strings.Contains(out.Content, "blocked") {
			t.Errorf("%s: a click on another application's address = %+v", path, out)
		}
		alive(path)
	}
	time.Sleep(2 * time.Second)
	alive("the last page")
}
