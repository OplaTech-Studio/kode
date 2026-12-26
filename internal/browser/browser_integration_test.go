//go:build integration

package browser_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

type integrationBrowser struct {
	reg      *tools.Registry
	mgr      *browser.Manager
	store    *artifact.Store
	worktree string
}

// newIntegrationBrowser is a real browser that may open the local test server
// on 127.0.0.1 and nothing else.
func newIntegrationBrowser(t *testing.T) *integrationBrowser {
	t.Helper()
	return startIntegrationBrowser(t, localServerOnly)
}

func localServerOnly(cfg *config.Config, _ *browser.ManagerOptions) {
	cfg.Web.AllowPrivate = true
	cfg.Permissions.AllowDomains = []string{"127.0.0.1"}
}

// shortLimits is localServerOnly with time limits a test can wait out.
func shortLimits(cfg *config.Config, opts *browser.ManagerOptions) {
	localServerOnly(cfg, opts)
	opts.LoadTimeout, opts.CallTimeout = 2*time.Second, 5*time.Second
}

// run executes one browser tool and fails the test on anything but a result.
func (ib *integrationBrowser) run(t *testing.T, name string, args map[string]any) tools.CallOutput {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	out, err := ib.reg.Execute(ctx, name, mustRawJSON(t, args))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

// startIntegrationBrowser locates a real Chrome (skipping with a reason when
// none is installed) and wires a Manager from config.DefaultConfig() and what
// setup changes.
func startIntegrationBrowser(t *testing.T, setup func(*config.Config, *browser.ManagerOptions)) *integrationBrowser {
	t.Helper()
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "kode-home")
	if err := os.MkdirAll(filepath.Join(worktree, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	ws, err := config.ResolveWorkspace(worktree, homeDir)
	if err != nil {
		t.Fatalf("ResolveWorkspace: %v", err)
	}

	if _, err := browser.LocateChromeBinary(browser.LocateOptions{Workspace: ws}); err != nil {
		if errors.Is(err, browser.ErrChromeNotFound) {
			t.Skip("skipping browser integration test: Chrome or Chromium executable is not installed")
		}
		t.Fatalf("LocateChromeBinary: %v", err)
	}

	cfg := config.DefaultConfig()
	var opts browser.ManagerOptions
	setup(&cfg, &opts)

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}

	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	artStore := artifact.NewStore(filepath.Join(ws.ProjectStateDir, "artifacts"))
	opts.Config, opts.Workspace, opts.Artifacts, opts.Authorizer = cfg, ws, artStore, auth
	mgr := browser.NewManager(opts)
	t.Cleanup(func() { _ = mgr.Close() })

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(context.Background(), browser.NewProvider(mgr)); err != nil {
		t.Fatal(err)
	}
	return &integrationBrowser{reg: reg, mgr: mgr, store: artStore, worktree: ws.WorktreeRoot}
}

func TestIntegrationBrowserEndToEndIsolationAndProcessGroupReaping(t *testing.T) {
	ib := newIntegrationBrowser(t)
	reg, mgr, artStore := ib.reg, ib.mgr, ib.store

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Kode Test Portal</title></head>
<body>
  <h1>Sign In Portal</h1>
  <label for="user">Agent Name</label>
  <input id="user" type="text" aria-label="Agent Name" />
  <button id="submit-btn" type="button" onclick="
    const v = document.getElementById('user').value;
    document.getElementById('status').textContent = 'Submitted: ' + v;
    console.error('audit-event:' + v);
    fetch('/api/missing-status').catch(() => {});
  ">Submit Form</button>
  <p id="status">Idle</p>
  <a id="bad-file" href="file:///etc/passwd">Read Local Passwd</a>
  <a id="dl-link" href="/download.bin" download="secret.bin">Download File</a>
</body>
</html>`))
	})
	mux.HandleFunc("/api/missing-status", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "missing", http.StatusNotFound)
	})
	mux.HandleFunc("/download.bin", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="secret.bin"`)
		_, _ = w.Write([]byte("sensitive-download-payload"))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// 1. Open local test server.
	openOut, err := reg.Execute(ctx, "browser_open", mustRawJSON(t, map[string]any{"url": srv.URL + "/"}))
	if err != nil || openOut.IsError {
		t.Fatalf("browser_open: err=%v out=%+v", err, openOut)
	}
	if !strings.Contains(openOut.Content, "Kode Test Portal") {
		t.Fatalf("browser_open missing page title: %s", openOut.Content)
	}

	pid1 := mgr.PID()
	profileDir1 := mgr.ProfileDir()
	if pid1 <= 0 || profileDir1 == "" {
		t.Fatalf("expected active PID (%d) and profileDir (%q)", pid1, profileDir1)
	}
	pInfo, err := os.Lstat(profileDir1)
	if err != nil || pInfo.Mode().Perm() != 0o700 {
		t.Fatalf("profileDir %q stat err=%v mode=%v, want 0700", profileDir1, err, pInfo.Mode().Perm())
	}
	assertChromeHasNoDevToolsListener(t, pid1, profileDir1)

	// 2. Snapshot accessibility tree and locate refs.
	snapOut, err := reg.Execute(ctx, "browser_snapshot", mustRawJSON(t, map[string]any{}))
	if err != nil || snapOut.IsError {
		t.Fatalf("browser_snapshot: err=%v out=%+v", err, snapOut)
	}
	inputRef := findRefForLabel(t, snapOut.Content, "textbox", "Agent Name")
	submitRef := findRefForLabel(t, snapOut.Content, "button", "Submit Form")

	// 3. Type into input and click submit.
	typeOut, err := reg.Execute(ctx, "browser_type", mustRawJSON(t, map[string]any{"ref": inputRef, "text": "axolotl"}))
	if err != nil || typeOut.IsError {
		t.Fatalf("browser_type: err=%v out=%+v", err, typeOut)
	}
	clickOut, err := reg.Execute(ctx, "browser_click", mustRawJSON(t, map[string]any{"ref": submitRef}))
	if err != nil || clickOut.IsError {
		t.Fatalf("browser_click submit: err=%v out=%+v", err, clickOut)
	}

	// Poll snapshot briefly until DOM update reflects "Submitted: axolotl".
	deadline := time.Now().Add(30 * time.Second)
	var latestSnap string
	sawSubmitted := false
	for time.Now().Before(deadline) {
		afterSnap, sErr := reg.Execute(ctx, "browser_snapshot", mustRawJSON(t, map[string]any{}))
		if sErr == nil && !afterSnap.IsError {
			latestSnap = afterSnap.Content
			if strings.Contains(latestSnap, "Submitted: axolotl") {
				sawSubmitted = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !sawSubmitted {
		t.Fatalf("DOM did not reflect 'Submitted: axolotl' after browser_type + browser_click:\n%s", latestSnap)
	}

	badFileRef := findRefForLabel(t, latestSnap, "link", "Read Local Passwd")
	dlRef := findRefForLabel(t, latestSnap, "link", "Download File")

	// 4. Attempting file:// click must fail closed; attempting download must not write secret.bin.
	badFileOut, err := reg.Execute(ctx, "browser_click", mustRawJSON(t, map[string]any{"ref": badFileRef}))
	if err != nil || !badFileOut.IsError {
		t.Fatalf("expected file:// link click to fail closed, got err=%v out=%+v", err, badFileOut)
	}
	_, _ = reg.Execute(ctx, "browser_click", mustRawJSON(t, map[string]any{"ref": dlRef}))
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(ib.worktree, "secret.bin")); err == nil {
		t.Fatal("download wrote secret.bin into worktree")
	}

	// 5. Console output must capture both JS console.error and failed HTTP 404.
	var conText string
	conDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(conDeadline) {
		conOut, cErr := reg.Execute(ctx, "browser_console", mustRawJSON(t, map[string]any{}))
		if cErr == nil && !conOut.IsError {
			conText = conOut.Content
			if strings.Contains(conText, "audit-event:axolotl") && strings.Contains(conText, "404") {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(conText, "audit-event:axolotl") || !strings.Contains(conText, "404") {
		t.Fatalf("browser_console missing expected JS error or HTTP 404:\n%s", conText)
	}

	// 6. Screenshot stored in artifact.Store with 0600 permissions and valid PNG signature.
	shotOut, err := reg.Execute(ctx, "browser_screenshot", mustRawJSON(t, map[string]any{}))
	if err != nil || shotOut.IsError {
		t.Fatalf("browser_screenshot: err=%v out=%+v", err, shotOut)
	}
	arts, err := artStore.List(ctx)
	if err != nil || len(arts) != 1 {
		t.Fatalf("artStore.List: err=%v arts=%+v", err, arts)
	}
	pngPath, err := artStore.MediaPath(arts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	pngStat, err := os.Lstat(pngPath)
	if err != nil || pngStat.Mode().Perm() != 0o600 {
		t.Fatalf("screenshot stat err=%v perm=%04o, want 0600", err, pngStat.Mode().Perm())
	}
	pngBytes, err := os.ReadFile(pngPath)
	if err != nil || !bytes.HasPrefix(pngBytes, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatalf("invalid PNG artifact at %s (len=%d err=%v)", pngPath, len(pngBytes), err)
	}

	// 7. Close via browser_close and verify leader PID, process group, and profile dir are gone.
	closeOut, err := reg.Execute(ctx, "browser_close", mustRawJSON(t, map[string]any{}))
	if err != nil || closeOut.IsError {
		t.Fatalf("browser_close: err=%v out=%+v", err, closeOut)
	}
	waitProcessGroupGone(t, pid1)
	if _, err := os.Lstat(profileDir1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profileDir1 %q still exists after browser_close", profileDir1)
	}

	// 8. Re-open and close via Manager.Close() (simulating app exit without browser_close).
	openOut2, err := reg.Execute(ctx, "browser_open", mustRawJSON(t, map[string]any{"url": srv.URL + "/"}))
	if err != nil || openOut2.IsError {
		t.Fatalf("second browser_open: err=%v out=%+v", err, openOut2)
	}
	pid2 := mgr.PID()
	profileDir2 := mgr.ProfileDir()
	if pid2 <= 0 || profileDir2 == "" {
		t.Fatalf("expected second PID (%d) and profileDir (%q)", pid2, profileDir2)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	waitProcessGroupGone(t, pid2)
	if _, err := os.Lstat(profileDir2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profileDir2 %q still exists after Manager.Close", profileDir2)
	}
}

// Under the default configuration (web.allow_private off) a public https page
// opens, although Chrome reports the egress proxy's 127.0.0.1 as the address of
// every response, and its requests for loopback and private hosts are never
// dialed.
func TestIntegrationBrowserPublicPageOpensUnderDefaultConfig(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<title>Public Page</title><p>hello</p>
<img src="https://127.0.0.1/loopback.png"><img src="https://private.example/private.png">`))
	}))
	defer srv.Close()

	var mu sync.Mutex
	var dialed []string
	ib := startIntegrationBrowser(t, func(cfg *config.Config, opts *browser.ManagerOptions) {
		cfg.Permissions.AllowDomains = []string{"site.example", "private.example", "127.0.0.1"}
		opts.LookupAddr = func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "private.example" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		opts.DialContext = func(ctx context.Context, network, ipPort string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, ipPort)
			mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		}
		opts.Starter = func(ctx context.Context, spec procgroup.Spec, bg procgroup.BackgroundOptions) (*procgroup.Background, error) {
			spec.Args = append([]string{"--ignore-certificate-errors"}, spec.Args...)
			return procgroup.StartBackground(ctx, spec, bg)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	open, err := ib.reg.Execute(ctx, "browser_open", mustRawJSON(t, map[string]any{"url": "https://site.example/"}))
	if err != nil || open.IsError || !strings.Contains(open.Content, "Public Page") {
		t.Fatalf("browser_open of a public page: err=%v out=%+v", err, open)
	}
	snap, err := ib.reg.Execute(ctx, "browser_snapshot", mustRawJSON(t, map[string]any{}))
	if err != nil || !strings.Contains(snap.Content, "hello") {
		t.Fatalf("browser_snapshot: err=%v out=%+v", err, snap)
	}
	con, err := ib.reg.Execute(ctx, "browser_console", mustRawJSON(t, map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, blocked := range []string{"https://127.0.0.1/loopback.png", "https://private.example/private.png"} {
		if !strings.Contains(con.Content, "[network blocked] "+blocked) {
			t.Errorf("request for %s was not blocked:\n%s", blocked, con.Content)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	for _, addr := range dialed {
		if addr != "93.184.216.34:443" {
			t.Errorf("egress proxy dialed %s; only the public page may be dialed", addr)
		}
	}
}

// The address reported after browser_open is the one Chrome is on: also when
// the load limit ends the wait, and when the page has left for about:blank.
func TestIntegrationBrowserSlowPageIsReportedUnderItsOwnAddress(t *testing.T) {
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/landed", http.StatusFound)
	})
	mux.HandleFunc("/landed", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<title>Landed</title><p>text</p><img src="/hang.png">`))
	})
	mux.HandleFunc("/hang.png", func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/leaves", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<title>Leaving</title><script>location.replace("about:blank")</script>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer close(release)
	ib := startIntegrationBrowser(t, shortLimits)

	slow := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/start"})
	for _, want := range []string{"which is still loading", `url="` + srv.URL + `/landed"`, `title="Landed"`} {
		if !strings.Contains(slow.Content, want) {
			t.Errorf("browser_open of a slow redirect lacks %q:\n%s", want, slow.Content)
		}
	}

	left := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/leaves"})
	if !strings.Contains(left.Content, `url="about:blank"`) || strings.Contains(left.Content, "/leaves") {
		t.Errorf("browser_open of a page that left for about:blank:\n%s", left.Content)
	}
}

// Reopening the open document with another #fragment answers at once, and
// without the fragment it is a real load again.
func TestIntegrationBrowserFragmentOpenDoesNotWaitForALoad(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<title>Docs</title><h1 id="a">A</h1><h1 id="b">B</h1>`))
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, shortLimits)
	for n, path := range []string{"/#a", "/#b", "/#b", "/"} {
		out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + path})
		// Chrome gives the frame's address without its fragment.
		if strings.Contains(out.Content, "still loading") || !strings.Contains(out.Content, `url="`+srv.URL+`/" title="Docs"`) {
			t.Fatalf("browser_open %s:\n%s", path, out.Content)
		}
		if stayed := n == 1 || n == 2; strings.Contains(out.Content, "not reloaded") != stayed {
			t.Fatalf("browser_open %s, not reloaded = %v:\n%s", path, stayed, out.Content)
		}
	}
}

// A dialog never wedges the page, and the result of an action that raised one
// says so: a dismissed confirm means the page did not do what was asked.
func TestIntegrationBrowserJavaScriptDialogsAreAnswered(t *testing.T) {
	pages := map[string]string{
		"/": `<title>Alerting</title><h1>Body</h1><script>alert("cookies!")</script>
<button onclick="document.title = confirm('delete?') ? 'deleted' : 'kept'">Delete</button>
<form onsubmit="document.title = confirm('send?') ? 'sent' : 'not sent'; return false"><input aria-label="Name"></form>`,
		"/guarded": `<title>Guarded</title><button onclick="window.onbeforeunload = e => e.preventDefault()">Arm</button>`,
		"/next":    `<title>Next</title>`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(pages[r.URL.Path]))
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, shortLimits)
	const note = "opened a JavaScript dialog"
	expect := func(out tools.CallOutput, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(out.Content, want) {
				t.Fatalf("result lacks %q:\n%s", want, out.Content)
			}
		}
	}
	ref := func(role, label string) string {
		t.Helper()
		return findRefForLabel(t, ib.run(t, "browser_snapshot", map[string]any{}).Content, role, label)
	}

	expect(ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"}), "Opened the page;", note, `title="Alerting"`)
	expect(ib.run(t, "browser_click", map[string]any{"ref": ref("button", "Delete")}), note, `title="kept"`)
	expect(ib.run(t, "browser_type", map[string]any{"ref": ref("textbox", "Name"), "text": "a", "submit": true}), note)
	expect(ib.run(t, "browser_snapshot", map[string]any{}), `title="not sent"`)

	expect(ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/guarded"}), `title="Guarded"`)
	ib.run(t, "browser_click", map[string]any{"ref": ref("button", "Arm")})
	expect(ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/next"}), "Opened the page;", `title="Next"`)
	expect(ib.run(t, "browser_console", map[string]any{}), "[dialog.beforeunload]", "(accepted by kode)")
}

// Leaving a page must work whatever it does on the way out. Chrome refuses to
// answer a dialog raised while the next document is taking the page over, so
// kode launches it so that none of these leaves a dialog open.
func TestIntegrationBrowserLeavingAPageWithADialogDoesNotWedge(t *testing.T) {
	for name, script := range map[string]string{
		"alert in pagehide":         `onpagehide = () => alert("x")`,
		"confirm in pagehide":       `onpagehide = () => confirm("x")`,
		"alert in visibilitychange": `document.onvisibilitychange = () => alert("x")`,
		"alert in an interval":      `setInterval(() => alert("x"), 0)`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				if r.URL.Path == "/next" {
					_, _ = w.Write([]byte(`<title>Next</title><h1>next page</h1>`))
					return
				}
				_, _ = w.Write([]byte(`<title>Start</title><script>` + script + `</script>`))
			}))
			defer srv.Close()
			ib := startIntegrationBrowser(t, shortLimits)
			for round := range 3 {
				ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
				next := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/next"})
				snap := ib.run(t, "browser_snapshot", map[string]any{})
				if next.IsError || !strings.Contains(next.Content, `title="Next"`) || !strings.Contains(snap.Content, "next page") {
					t.Fatalf("round %d, leaving the page:\n%s\n%s", round, next.Content, snap.Content)
				}
			}
		})
	}
}

// A frame from another site that keeps showing dialogs shares the process the
// page is about to move into. A dialog raised there could not be answered and
// stopped the new page for good.
func TestIntegrationBrowserDialogsOfAForeignFrameDoNotWedgeANavigation(t *testing.T) {
	var port string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/next":
			time.Sleep(150 * time.Millisecond)
			_, _ = w.Write([]byte(`<title>Next</title><h1>next page</h1>`))
		case "/noisy":
			_, _ = w.Write([]byte(`<script>setInterval(() => alert("n"), 1)</script>`))
		default:
			_, _ = fmt.Fprintf(w, `<title>Start</title><iframe src="http://localhost:%[1]s/noisy"></iframe>
<button onclick="location.href='http://localhost:%[1]s/next'">Go</button>`, port)
		}
	}))
	defer srv.Close()
	port = srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	ib := startIntegrationBrowser(t, func(cfg *config.Config, opts *browser.ManagerOptions) {
		shortLimits(cfg, opts)
		cfg.Permissions.AllowDomains = []string{"127.0.0.1", "localhost"}
	})
	for round := range 4 {
		ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
		ref := findRefForLabel(t, ib.run(t, "browser_snapshot", map[string]any{}).Content, "button", "Go")
		ib.run(t, "browser_click", map[string]any{"ref": ref})
		time.Sleep(500 * time.Millisecond) // the server answers after 150 ms
		if snap := ib.run(t, "browser_snapshot", map[string]any{}); !strings.Contains(snap.Content, "next page") {
			t.Fatalf("round %d, after leaving for the frame's site:\n%s", round, snap.Content)
		}
	}
}

// What a click or Enter leads to is reported once it is there, however long the
// server takes, and a click that leads to no page does not wait for one.
func TestIntegrationBrowserReportsThePageAnInputLeadsTo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/none":
			w.WriteHeader(http.StatusNoContent)
			return
		case "/file":
			w.Header().Set("Content-Disposition", "attachment; filename=a.txt")
			_, _ = w.Write([]byte("x"))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/found" {
			time.Sleep(600 * time.Millisecond)
			_, _ = fmt.Fprintf(w, `<title>Found %s</title>`, r.URL.Query().Get("q"))
			return
		}
		_, _ = w.Write([]byte(`<title>Start</title><form action="/found"><input name="q" aria-label="Query"><button>Search</button></form>
<a href="/none">None</a> <a href="/file">File</a> <a href="#part">Part</a>`))
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, localServerOnly)
	for _, tc := range []struct{ role, label, tool, want string }{
		{"textbox", "Query", "browser_type", `title="Found shoes"`},
		{"button", "Search", "browser_click", `title="Found"`},
		{"link", "None", "browser_click", `title="Start"`},
		{"link", "File", "browser_click", `title="Start"`},
		{"link", "Part", "browser_click", `title="Start"`},
	} {
		ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
		args := map[string]any{"ref": findRefForLabel(t, ib.run(t, "browser_snapshot", map[string]any{}).Content, tc.role, tc.label)}
		if tc.tool == "browser_type" {
			args["text"], args["submit"] = "shoes", true
		}
		began := time.Now()
		out := ib.run(t, tc.tool, args)
		if out.IsError || !strings.Contains(out.Content, tc.want) {
			t.Errorf("%s: %+v, want %q", tc.label, out, tc.want)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("%s took %s", tc.label, took)
		}
	}
}

// Everything browser_act does, against a real page.
func TestIntegrationBrowserAct(t *testing.T) {
	const page = `<title>Start</title><style>#box{height:100px;overflow:auto}#box p,main p{height:900px}</style>
<select aria-label="Size" onchange="document.title='size '+this.value"><option value="s">Small</option><option value="l">Very
 large</option><option disabled>None</option></select>
<button onmouseover="document.title='hovered'">Menu</button>
<input aria-label="Field" value="old" onkeydown="if (event.key === 'Escape') document.title='escaped'">
<button onclick="setTimeout(() => document.body.append('all done'), 500)">Work</button>
<button onclick="history.pushState({}, '', '/step')">Step</button>
<script>matchMedia('(prefers-color-scheme: dark)').onchange = e => document.title = e.matches ? 'dark' : 'light'</script>
<div id="box"><button>Inner</button><p>long</p></div><main><p>tall</p><p>tall</p></main>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/next" {
			_, _ = w.Write([]byte(`<title>Next</title>`))
			return
		}
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, localServerOnly)
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
	snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
	do := func(action, ref, value, want string) {
		t.Helper()
		out := ib.run(t, "browser_act", map[string]any{"action": action, "ref": ref, "value": value})
		if !strings.Contains(out.Content, want) {
			t.Errorf("%s %s %q = %+v, want %q", action, ref, value, out, want)
		}
	}
	size, menu, field := findRefForLabel(t, snap, "combobox", "Size"), findRefForLabel(t, snap, "button", "Menu"), findRefForLabel(t, snap, "textbox", "Field")
	do("select", size, "Very large", `title="size l"`)
	do("select", size, "s", `title="size s"`)
	do("select", size, "None", "disabled")
	do("select", size, "Huge", "no such option")
	do("select", menu, "x", "not a select list")
	do("hover", menu, "", `title="hovered"`)
	do("press_key", field, "Escape", `title="escaped"`)
	do("press_key", field, "Control+a", `focus: input text "Field" value="old"`)
	do("press_key", "", "Z", "Pressed")
	if after := ib.run(t, "browser_snapshot", map[string]any{}).Content; !strings.Contains(after, `value="Z"`) {
		t.Errorf("typing over the selected text left:\n%s", after)
	}
	do("press_key", "", "Tab", `focus: button "Work"`)
	if after := ib.run(t, "browser_snapshot", map[string]any{}).Content; !strings.Contains(after, `button "Work" focused=true`) {
		t.Errorf("the snapshot does not show the focus:\n%s", after)
	}
	do("scroll", findRefForLabel(t, snap, "button", "Inner"), "", "Scrolled down, now 80 of 8")
	do("scroll", "", "bottom", "Scrolled bottom")
	do("scroll", "", "up", "Scrolled up")
	do("scroll", "", "top", "now 0 of")
	ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, "button", "Work")})
	do("wait_for", "", "all done", "is on the page")
	do("resize", "", "390x844", "390x844")
	do("color_scheme", "", "dark", `title="dark"`)
	do("color_scheme", "", "light", `title="light"`)
	do("back", "", "", "no page to go back to")

	ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, "button", "Step")})
	do("back", "", "", srv.URL+`/" title="`)
	do("forward", "", "", srv.URL+"/step")
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/next"})
	do("back", "", "", srv.URL+`/step" title="Start"`)
	do("forward", "", "", `/next" title="Next"`)
	do("reload", "", "", `/next" title="Next"`)
}

// Chrome typed a date into the part of the field under the cursor, so that an
// agent went through day, month and year key by key.
func TestIntegrationBrowserTypesIntoFieldsWithAPicker(t *testing.T) {
	const page = `<title>Start</title><form onsubmit="event.preventDefault(); document.title='sent '+new URLSearchParams(new FormData(this))">
<input type="date" name="d" aria-label="Day" value="2025-01-02" onchange="document.title='day '+this.value">
<input type="month" name="m" aria-label="Month"><input type="time" name="t" aria-label="At">
<input type="date" aria-label="Fixed" value="2025-01-02" readonly><input name="n" aria-label="Note" value="old"><button>Send</button></form>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, localServerOnly)
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
	snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
	if strings.Contains(snap, "spinbutton") {
		t.Errorf("the parts of a date are listed:\n%s", snap)
	}
	for _, tc := range []struct {
		role, field, text string
		submit            bool
		want              string
	}{
		{"Date", "Day", "26/12/2026", false, "a date field takes text like 2026-12-31"},
		{"Date", "Fixed", "2026-12-26", false, "a date field takes"},
		{"Date", "Day", "2026-12-26", false, "Typed 10"},
		{"Date", "Day", "2026-11-15", false, "Typed 10"},
		{"DateTime", "Month", "2026-12", false, "Typed 7"},
		{"InputTime", "At", "09:30", false, "Typed 5"},
		{"textbox", "Note", "new", true, `title="sent d=2026-11-15&m=2026-12&t=09%3A30&n=new"`},
	} {
		out := ib.run(t, "browser_type", map[string]any{"ref": findRefForLabel(t, snap, tc.role, tc.field), "text": tc.text, "submit": tc.submit})
		if !strings.Contains(out.Content, tc.want) {
			t.Errorf("%s %q = %+v, want %q\n%s", tc.field, tc.text, out, tc.want, snap)
		}
	}
}

// A click that took effect is not reported as a failure when the page is too
// busy to answer afterwards, or while still inside the click handler.
func TestIntegrationBrowserClickOnABusyPageIsReportedAsSent(t *testing.T) {
	const busy = `const end = Date.now() + 3500; while (Date.now() < end);`
	// A posted message runs right after the handler, but a slow machine still
	// lets the page answer in between; the answer is the page then.
	for name, handler := range map[string]string{
		"busy after the handler": `fetch('/paid', {method: 'POST'}); const c = new MessageChannel(); c.port1.onmessage = () => { ` + busy + ` }; c.port2.postMessage(0)`,
		"busy in the handler":    `fetch('/paid', {method: 'POST'}); ` + busy,
	} {
		t.Run(name, func(t *testing.T) {
			var paid atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					paid.Add(1)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<title>Shop</title><button onclick="` + handler + `">Pay</button>`))
			}))
			defer srv.Close()
			ib := startIntegrationBrowser(t, func(cfg *config.Config, opts *browser.ManagerOptions) {
				localServerOnly(cfg, opts)
				opts.CallTimeout = 2 * time.Second
			})
			ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
			ref := findRefForLabel(t, ib.run(t, "browser_snapshot", map[string]any{}).Content, "button", "Pay")

			out := ib.run(t, "browser_click", map[string]any{"ref": ref})
			answered := name == "busy after the handler" && strings.Contains(out.Content, "the page is now")
			if out.IsError || !strings.Contains(out.Content, "Clicked [") && !answered {
				t.Errorf("click on a busy page = %+v", out)
			}
			time.Sleep(2 * time.Second) // the page is free again
			if n := paid.Load(); n != 1 {
				t.Errorf("the server saw %d payments, want 1", n)
			}
		})
	}
}

// A popup is closed and leaves the page that opened it usable, on load or on a
// click, and also when the popup shows a dialog of its own.
func TestIntegrationBrowserPopupDoesNotStopItsOpener(t *testing.T) {
	pages := map[string]string{
		"/on-load":       `<title>Start</title><script>window.open("/popup")</script>`,
		"/on-load-alert": `<title>Start</title><script>window.open("/alerting")</script>`,
		"/on-click":      `<title>Start</title><button onclick="window.open('/popup')">Go</button>`,
		"/popup":         `<title>Popup</title>`,
		"/alerting":      `<title>Popup</title><script>alert("from the popup")</script>`,
		"/next":          `<title>Next</title><h1>next page</h1>`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(pages[r.URL.Path]))
	}))
	defer srv.Close()
	for _, start := range []string{"/on-load", "/on-load-alert", "/on-click"} {
		t.Run(start[1:], func(t *testing.T) {
			ib := startIntegrationBrowser(t, shortLimits)
			ib.run(t, "browser_open", map[string]any{"url": srv.URL + start})
			if start == "/on-click" {
				snap := ib.run(t, "browser_snapshot", map[string]any{})
				ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap.Content, "button", "Go")})
			}
			for range 2 {
				next := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/next"})
				snap := ib.run(t, "browser_snapshot", map[string]any{})
				if strings.Contains(next.Content, "still loading") || !strings.Contains(next.Content, `title="Next"`) || !strings.Contains(snap.Content, "next page") {
					t.Fatalf("after a popup:\n%s\n%s", next.Content, snap.Content)
				}
			}
		})
	}
}

// Chrome names the frame each document request is for: a refused frame does not
// fail the click that was accepted, a refused page does.
func TestIntegrationBrowserRefusedFrameDoesNotFailTheClick(t *testing.T) {
	var port string
	var paid atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/pay":
			paid.Add(1)
			_, _ = fmt.Fprintf(w, `<title>Thanks</title><h1>paid</h1><iframe src="http://localhost:%s/ad"></iframe>`, port)
		case "/moved":
			http.Redirect(w, r, "http://localhost:"+port+"/elsewhere", http.StatusSeeOther)
		default:
			_, _ = w.Write([]byte(`<title>Shop</title><form action="/pay" method="post"><button>Pay</button></form><a href="/moved">Leave</a>`))
		}
	}))
	defer srv.Close()
	port = srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	ib := startIntegrationBrowser(t, shortLimits)
	click := func(role, label string) tools.CallOutput {
		t.Helper()
		ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
		snap := ib.run(t, "browser_snapshot", map[string]any{})
		return ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap.Content, role, label)})
	}
	for round := range 3 {
		out := click("button", "Pay")
		if out.IsError {
			t.Fatalf("click on a page with a refused frame = %+v", out)
		}
		// A click can be reported before the page its form leads to is shown.
		for start := time.Now(); !strings.Contains(out.Content, "Thanks"); {
			if time.Since(start) > 5*time.Second {
				t.Fatalf("round %d: %d forms posted, the page shows %+v", round, paid.Load(), out)
			}
			time.Sleep(50 * time.Millisecond)
			out = ib.run(t, "browser_snapshot", map[string]any{})
		}
		if out := click("link", "Leave"); !out.IsError || !strings.Contains(out.Content, "localhost") {
			t.Fatalf("click to a refused page = %+v", out)
		}
	}
}

// A script redirect to a server that is slower than the time limits leaves
// Chrome silent about the page, which is not a failure to open it.
func TestIntegrationBrowserRedirectToASlowServerIsNotAFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/slow" {
			select {
			case <-time.After(6 * time.Second):
			case <-r.Context().Done():
			}
			_, _ = w.Write([]byte(`<title>Slow</title><h1>slow page</h1>`))
			return
		}
		_, _ = w.Write([]byte(`<title>Start</title><script>location.href = "/slow"</script>`))
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, func(cfg *config.Config, opts *browser.ManagerOptions) {
		localServerOnly(cfg, opts)
		opts.LoadTimeout, opts.CallTimeout = 2*time.Second, 2*time.Second
	})
	out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
	if out.IsError || !strings.Contains(out.Content, "navigating on") || !strings.Contains(out.Content, `url="`+srv.URL+`/"`) {
		t.Fatalf("browser_open = %+v", out)
	}
	time.Sleep(4 * time.Second)
	if snap := ib.run(t, "browser_snapshot", map[string]any{}); !strings.Contains(snap.Content, "slow page") {
		t.Fatalf("the slow page a moment later:\n%s", snap.Content)
	}
}

// The tabs share their cookies, and each draws and logs for itself.
func TestIntegrationBrowserTabs(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		w.Header().Set("Content-Type", "text/html")
		seen, _ := r.Cookie("login")
		http.SetCookie(w, &http.Cookie{Name: "login", Value: "me"})
		_, _ = fmt.Fprintf(w, `<title>%s</title><h1>%s, signed in %t</h1><p id="r">loading</p>
<script>console.log("log of", location.pathname); requestAnimationFrame(() => { r.textContent = "rendered" })</script>
<a href="/linked" target="_blank" rel="noopener">Link</a><button onclick="window.open('/scripted')">Script</button>
<form method="post" action="/posted" target="_blank"><button>Send</button></form>`, r.URL.Path, r.URL.Path, seen != nil)
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, shortLimits)
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/first"})
	if out := ib.run(t, "browser_open", openInNewTab(srv.URL+"/second")); out.IsError {
		t.Fatalf("a second tab = %+v", out)
	}
	shows := func(page string) string {
		t.Helper()
		if out := ib.run(t, "browser_act", act("wait_for", "", "rendered")); out.IsError {
			t.Fatalf("%s does not draw: %+v", page, out)
		}
		if out := ib.run(t, "browser_screenshot", map[string]any{}); out.IsError {
			t.Fatalf("screenshot of %s = %+v", page, out)
		}
		if out := ib.run(t, "browser_console", map[string]any{}); strings.Count(out.Content, "log of") != 1 || !strings.Contains(out.Content, "log of "+page) {
			t.Fatalf("console of %s:\n%s", page, out.Content)
		}
		snap := ib.run(t, "browser_snapshot", map[string]any{})
		if !strings.Contains(snap.Content, page+", signed in "+strconv.FormatBool(page != "/first")) {
			t.Fatalf("snapshot of %s:\n%s", page, snap.Content)
		}
		return snap.Content
	}
	shows("/second")
	click := func(role, label string) tools.CallOutput {
		t.Helper()
		ib.run(t, "browser_act", act("tab", "", "1"))
		return ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, shows("/first"), role, label)})
	}
	for page, label := range map[string][2]string{"/linked": {"link", "Link"}, "/scripted": {"button", "Script"}} {
		if out := click(label[0], label[1]); out.IsError || !strings.Contains(out.Content, "opened a new tab") {
			t.Fatalf("click on %s = %+v", label[1], out)
		}
		shows(page)
	}
	if out := click("button", "Send"); !out.IsError || !strings.Contains(out.Content, "nothing was sent") || posts.Load() != 0 {
		t.Fatalf("a form for a new window = %+v, %d sent", out, posts.Load())
	}
	for _, tab := range []string{"3", "1"} {
		if out := ib.run(t, "browser_act", act("close_tab", "", tab)); out.IsError {
			t.Fatalf("close tab %s = %+v", tab, out)
		}
	}
	shows("/second")
}

// A new tab that is still waiting for its server is closed too. Left open it
// stays in front, and later pages get no animation frames.
func TestIntegrationBrowserSlowNewTabIsClosed(t *testing.T) {
	pages := map[string]string{
		"/link": `<title>Start</title><a href="/slow" target="_blank">Go</a>`,
		"/form": `<title>Start</title><form action="/slow" target="_blank" rel="noopener"><button>Go</button></form>`,
		"/app": `<title>App</title><div id="r">loading</div>
<script>requestAnimationFrame(() => { r.textContent = "rendered" })</script>`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/slow" {
			select {
			case <-time.After(10 * time.Second):
			case <-r.Context().Done():
			}
		}
		_, _ = w.Write([]byte(pages[r.URL.Path]))
	}))
	defer srv.Close()
	for start, role := range map[string]string{"/link": "link", "/form": "button"} {
		t.Run(start[1:], func(t *testing.T) {
			ib := startIntegrationBrowser(t, shortLimits)
			ib.run(t, "browser_open", map[string]any{"url": srv.URL + start})
			snap := ib.run(t, "browser_snapshot", map[string]any{})
			ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap.Content, role, "Go")})
			time.Sleep(3 * time.Second)
			ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/app"})
			time.Sleep(500 * time.Millisecond)
			if snap := ib.run(t, "browser_snapshot", map[string]any{}); !strings.Contains(snap.Content, "rendered") {
				t.Fatalf("a page opened after the new tab does not render:\n%s", snap.Content)
			}
		})
	}
}

// The page being left finishing its load while the next one is requested does
// not end browser_open's wait for the next one.
func TestIntegrationBrowserOpenIgnoresTheLoadOfThePageBeingLeft(t *testing.T) {
	finishA, finishB, askedB := make(chan struct{}), make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/a":
			_, _ = w.Write([]byte(`<title>Page A</title><img src="/a.png">`))
		case "/a.png":
			<-finishA
			w.WriteHeader(http.StatusNotFound)
		case "/b":
			close(askedB)
			<-finishB
			_, _ = w.Write([]byte(`<p>early</p>`))
			_ = http.NewResponseController(w).Flush()
			time.Sleep(700 * time.Millisecond)
			_, _ = w.Write([]byte(`<title>Page B</title>`))
		}
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, shortLimits)
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/a"})
	go func() {
		<-askedB
		close(finishA) // page A loads while page B is on its way
		time.Sleep(300 * time.Millisecond)
		close(finishB)
	}()
	out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/b"})
	if !strings.Contains(out.Content, `title="Page B"`) {
		t.Fatalf("browser_open returned before page B loaded:\n%s", out.Content)
	}
}

// WebRTC can send UDP straight from the browser, past the egress proxy and its
// address and domain checks. No datagram may leave that way.
func TestIntegrationBrowserWebRTCSendsNoUDPAroundTheEgressProxy(t *testing.T) {
	var lc net.ListenConfig
	udp, err := lc.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp.Close() }()
	var datagrams atomic.Int32
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, _, err := udp.ReadFrom(buf); err != nil {
				return
			}
			datagrams.Add(1)
		}
	}()
	page := strings.ReplaceAll(`<title>P</title><script>
const pc = new RTCPeerConnection({iceServers: [{urls: "stun:ADDR"}, {urls: "turn:ADDR?transport=udp", username: "u", credential: "c"}]});
pc.createDataChannel("x");
pc.createOffer().then(offer => pc.setLocalDescription(offer));
</script>`, "ADDR", udp.LocalAddr().String())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()

	ib := newIntegrationBrowser(t)
	if out := ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"}); out.IsError {
		t.Fatalf("browser_open = %+v", out)
	}
	time.Sleep(1500 * time.Millisecond) // ICE gathering starts at once
	if n := datagrams.Load(); n != 0 {
		t.Errorf("%d UDP datagrams left the browser around the egress proxy", n)
	}
}

// A page reaches the network around the Fetch interceptor through
// WebSockets and worker requests. Every connection must still pass the
// egress proxy's domain policy: 127.0.0.1 is allowed, "localhost" (same
// server, unapproved domain) is not and must never reach the server.
func TestIntegrationBrowserWebSocketAndWorkerTrafficGoThroughEgressPolicy(t *testing.T) {
	ib := newIntegrationBrowser(t)

	var mu sync.Mutex
	hits := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		port := r.Host[strings.LastIndex(r.Host, ":")+1:]
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Egress</title></head><body><p>egress</p><script>
for (const h of ["127.0.0.1", "localhost"]) {
  try { new WebSocket("ws://" + h + ":` + port + `/sock"); } catch (e) {}
}
new Worker("/worker.js");
</script></body></html>`))
	})
	mux.HandleFunc("/worker.js", func(w http.ResponseWriter, r *http.Request) {
		port := r.Host[strings.LastIndex(r.Host, ":")+1:]
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = w.Write([]byte(`fetch("http://localhost:` + port + `/worker-hit").catch(() => {});
fetch("/worker-hit").catch(() => {});`))
	})
	count := func(w http.ResponseWriter, r *http.Request) {
		host := r.Host[:strings.LastIndex(r.Host, ":")]
		mu.Lock()
		hits[r.URL.Path+"@"+host]++
		mu.Unlock()
		http.Error(w, "no", http.StatusBadRequest)
	}
	mux.HandleFunc("/sock", count)
	mux.HandleFunc("/worker-hit", count)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	out, err := ib.reg.Execute(ctx, "browser_open", mustRawJSON(t, map[string]any{"url": srv.URL + "/"}))
	if err != nil || out.IsError {
		t.Fatalf("browser_open: err=%v out=%+v", err, out)
	}

	// The allowed host proves both paths really run; then give the blocked
	// ones the same time to show up.
	deadline := time.Now().Add(30 * time.Second)
	for {
		mu.Lock()
		ready := hits["/sock@127.0.0.1"] > 0 && hits["/worker-hit@127.0.0.1"] > 0
		mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("allowed WebSocket and worker requests never arrived: %v", hits)
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if hits["/sock@localhost"] != 0 || hits["/worker-hit@localhost"] != 0 {
		t.Fatalf("unapproved domain reached the server around the request interceptor: %v", hits)
	}
	con, err := ib.reg.Execute(ctx, "browser_console", mustRawJSON(t, map[string]any{}))
	if err != nil || !strings.Contains(con.Content, "[network blocked] localhost") {
		t.Fatalf("browser_console should report the blocked connection: err=%v\n%s", err, con.Content)
	}

	// Even with 127.0.0.1 allowed and pages opening sockets and workers,
	// there is no DevTools TCP endpoint a page or local process could reach.
	assertChromeHasNoDevToolsListener(t, ib.mgr.PID(), ib.mgr.ProfileDir())
}

// assertChromeHasNoDevToolsListener proves no other local process can drive
// kode's Chrome: CDP runs over the inherited pipe, so Chrome writes no
// DevToolsActivePort and no process in its group listens on a TCP port.
func assertChromeHasNoDevToolsListener(t *testing.T, pgid int, profileDir string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(profileDir, "DevToolsActivePort")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Chrome wrote DevToolsActivePort (err=%v): a DevTools TCP endpoint is open", err)
	}
	lsof, err := exec.LookPath("lsof")
	if err != nil {
		t.Logf("lsof is not installed; skipping only the LISTEN socket check for Chrome group %d", pgid)
		return
	}
	res, err := procgroup.Run(t.Context(), procgroup.Spec{
		Path: lsof,
		Args: []string{"-nP", "-a", "-g", strconv.Itoa(pgid), "-iTCP", "-sTCP:LISTEN"},
	})
	if err != nil {
		t.Fatalf("lsof: %v", err)
	}
	if out := strings.TrimSpace(string(res.Stdout)); out != "" {
		t.Errorf("Chrome process group %d owns a TCP listener:\n%s", pgid, out)
	}
}

func waitProcessGroupGone(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		leaderErr := syscall.Kill(pgid, 0)
		groupErr := syscall.Kill(-pgid, 0)
		if errors.Is(leaderErr, syscall.ESRCH) && errors.Is(groupErr, syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("Chrome process or group %d still alive after close (leader=%v group=%v)",
		pgid, syscall.Kill(pgid, 0), syscall.Kill(-pgid, 0))
}

func TestIntegrationBrowserShowsRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<title>page</title><img src="/pic"><script>(async () => {
	await fetch("/api?token=hunter2", {method: "POST", headers: {Authorization: "Bearer hunter2", "Content-Type": "application/json"}, body: '{"password":"hunter2","city":"Hue"}'});
	await fetch("/big");
	await fetch("/big", {method: "POST", body: "z".repeat(70000)});
	await fetch("/moved");
	document.body.append("all done");
})()</script>`))
		case "/api":
			w.Header().Set("Set-Cookie", "sid=hunter2")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte(`{"refresh_token":"hunter2","reason":"short and stout"}`))
		case "/pic":
			w.Header().Set("Content-Type", "image/png")
			_ = png.Encode(w, image.NewGray(image.Rect(0, 0, 2, 2)))
		case "/big":
			// A server that answers before it has read the request may close the
			// connection while Chrome still receives.
			_, _ = io.Copy(io.Discard, r.Body)
			// More than Chrome keeps, and more than one message to kode may be.
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(bytes.Repeat([]byte("0123456789abcdef"), 20<<16))
		case "/moved":
			http.Redirect(w, r, "/there", http.StatusFound)
		default:
			_, _ = w.Write([]byte("made it"))
		}
	}))
	defer srv.Close()
	ib := startIntegrationBrowser(t, shortLimits)
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
	if out := ib.run(t, "browser_act", act("wait_for", "", "all done")); out.IsError {
		t.Fatal(out.Content)
	}
	list := ib.run(t, "browser_console", map[string]any{"request": "list"}).Content
	details := func(line string) string {
		t.Helper()
		m := regexp.MustCompile(`(?m)^(\d+) ` + line).FindStringSubmatch(list)
		if m == nil {
			t.Fatalf("no request like %q in\n%s", line, list)
		}
		return ib.run(t, "browser_console", map[string]any{"request": m[1]}).Content
	}
	for line, want := range map[string][]string{
		`POST 418 fetch application/json .* ms .* bytes .*/api\?token=\[redacted\]$`: {
			"\nAuthorization: [redacted]\n", `"city":"Hue"}`, `"reason":"short and stout"}`,
		},
		`GET 200 image image/png .*/pic$`:              {"response body: not shown, as image/png is no text"},
		`GET 200 fetch text/plain .*/big$`:             {"response body: Chrome does not have it"},
		`POST 200 fetch text/plain .*/big$`:            {"request body: not shown"},
		`GET 302 fetch .*/moved$`:                      {"\nLocation: /there\n"},
		`GET 200 fetch text/plain .*/there$`:           {"response body:\nmade it\n"},
		`GET 200 document text/html .* http://[^/]+/$`: {"<title>page</title>"},
	} {
		got := details(line)
		for _, part := range want {
			if !strings.Contains(got, part) {
				t.Errorf("%s lacks %q:\n%.1500s", line, part, got)
			}
		}
		if strings.Contains(got, "refresh_token\":\"hunter2") || strings.Contains(line, "418") && strings.Contains(got, "hunter2") {
			t.Errorf("%s shows a secret:\n%s", line, got)
		}
	}
}
