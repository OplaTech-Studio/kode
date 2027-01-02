//go:build integration

package browser_test

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// A click is given where the element takes it, or not at all.
func TestIntegrationBrowserClicksWhatWasMeant(t *testing.T) {
	address := servePages(t, map[string]string{"/": `<title>start</title>
<style>body{font:16px/20px sans-serif;margin:0}body>*{position:absolute;left:8px}#banner{position:fixed;left:0;top:200px;width:100%;height:60px;background:#ccc}</style>
<button style="top:215px" onclick="done('under')">Under</button><div id="banner" onclick="done('banner')">Accept all cookies</div>
<div style="top:40px;width:170px" onclick="done('text')">word word word word word <a href="#x" onclick="done('link');event.stopPropagation()">a link that goes on</a> word word word</div>
<button style="left:-700px;top:0" onclick="done('away')">Away</button>
<button style="top:300px" disabled>Grey</button><button style="top:330px;pointer-events:none" onclick="done('dead')">Dead</button>
<label style="top:360px"><input type="checkbox" style="position:absolute;opacity:0;width:1px;height:1px" onchange="done('box '+this.checked)"><span style="display:block;width:40px;height:20px;background:green"></span>Switch</label>
<select aria-label="City" style="top:400px" onchange="done('city '+this.value)"><option>Hanoi</option><option>Hue</option></select>
<button style="top:3000px" onclick="done('far')">Far</button>
<script>function done(what) { document.title = what }</script>`})
	ib := newIntegrationBrowser(t)
	ib.run(t, "browser_open", map[string]any{"url": address + "/"})
	snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
	for _, tc := range []struct{ role, label, want string }{
		{"button", "Under", `div "Accept all cookies"`},
		{"link", "a link that goes on", `title="link"`},
		{"button", "Away", `title="away"`},
		{"button", "Grey", "is disabled"},
		{"button", "Dead", "takes no clicks"},
		{"checkbox", "Switch", `title="box true"`},
		{"option", "Hue", "browser_act select"},
		{"button", "Far", `title="far"`},
	} {
		if out := ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, tc.role, tc.label)}); !strings.Contains(out.Content, tc.want) {
			t.Errorf("%s: want %q in\n%s", tc.label, tc.want, out.Content)
		}
	}
	if out := ib.run(t, "browser_snapshot", map[string]any{}); strings.Contains(out.Content, `title="banner"`) {
		t.Error("the banner took a click that was meant for what lies under it")
	}
}

// What is typed arrives in the field that was named, or the result says why not.
func TestIntegrationBrowserTypesWhereItWasMeant(t *testing.T) {
	address := servePages(t, map[string]string{"/": `<title>Form</title>
<label>Name <input maxlength="5"></label><label>Count <input type="number"></label><label>Old <input value="kept" disabled></label>
<label>Fixed <input value="kept" readonly></label><div contenteditable role="textbox" aria-label="Letter"><p>Dear old text</p></div><h1>Heading</h1><button>Send</button>`})
	ib := newIntegrationBrowser(t)
	ib.run(t, "browser_open", map[string]any{"url": address + "/"})
	snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
	for _, tc := range []struct{ role, label, text, want string }{
		{"textbox", "Name", "Alexander", "the field holds something else now"},
		{"textbox", "Letter", "new text", "Typed 8 characters"},
		{"spinbutton", "Count", "many", "the field is empty all the same"},
		{"textbox", "Old", "lost", "is disabled"},
		{"textbox", "Fixed", "lost", "is read-only"},
		{"heading", "Heading", "lost", "takes no text"},
		{"button", "Send", "lost", "takes no text"},
		{"StaticText", "Name", "Ann", "Typed 3 characters"}, // of the label
	} {
		out := ib.run(t, "browser_type", map[string]any{"ref": findRefForLabel(t, snap, tc.role, tc.label), "text": tc.text})
		if !strings.Contains(out.Content, tc.want) {
			t.Errorf("%s %s: %+v, want %q", tc.role, tc.label, out, tc.want)
		}
	}
	after := ib.run(t, "browser_snapshot", map[string]any{}).Content
	for _, want := range []string{`textbox "Name" value="Ann"`, `textbox "Letter" value="new text"`, `textbox "Old" value="kept"`, `textbox "Fixed" value="kept"`} {
		if !strings.Contains(after, want) {
			t.Errorf("no %q in\n%s", want, after)
		}
	}
	if strings.Contains(after, "lost") {
		t.Errorf("text went to another field:\n%s", after)
	}
}

// What is at the end of a long page can be read and used once it was scrolled to, where the page
// scrolls and where a part of it does.
func TestIntegrationBrowserGetsToTheEndOfALongPage(t *testing.T) {
	var text strings.Builder
	for i := range 900 {
		fmt.Fprintf(&text, "<p>Entry %d</p>", i)
	}
	menu := `<nav style="position:sticky;top:0;background:#fff"><a href="/menu">Menu</a></nav>`
	end := `<button onclick="document.title='sent'">Send at the end</button>`
	address := servePages(t, map[string]string{
		"/page": "<title>Page</title>" + menu + text.String() + end,
		"/part": `<title>Part</title><style>body{margin:0}#part{height:300px;overflow:auto}</style><a href="/menu">Menu</a><div id="part">` + text.String() + end + "</div>",
	})
	ib := newIntegrationBrowser(t)
	for _, path := range []string{"/page", "/part"} {
		ib.run(t, "browser_open", map[string]any{"url": address + path})
		first := ib.run(t, "browser_snapshot", map[string]any{}).Content
		if !strings.Contains(first, `"Entry 0"`) || strings.Contains(first, "Send at the end") || !strings.Contains(first, "further down are not shown") {
			t.Fatalf("%s, from the top:\n%.400s", path, first)
		}
		ib.run(t, "browser_act", map[string]any{"action": "hover", "ref": findRefForLabel(t, first, "StaticText", "Entry 100")})
		if middle := ib.run(t, "browser_snapshot", map[string]any{}).Content; !strings.Contains(middle, `"Entry 100"`) || strings.Contains(middle, `"Entry 20"`) {
			t.Errorf("%s, in the middle:\n%.700s", path, middle)
		}
		ib.run(t, "browser_act", map[string]any{"action": "scroll", "value": "bottom", "ref": findRefForLabel(t, first, "StaticText", "Entry 100")})
		last := ib.run(t, "browser_snapshot", map[string]any{}).Content
		if out := ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, last, "button", "Send at the end")}); !strings.Contains(out.Content, `title="sent"`) {
			t.Errorf("%s: the button at the end: %s", path, out.Content)
		}
	}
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

// Another site that the project links to learns the name of the host its files come from.
func TestIntegrationBrowserKeepsTheScriptsOfTheProject(t *testing.T) {
	address := servePages(t, map[string]string{"/": `<title>waiting</title><p id="from"></p><script>
const script = document.createElement("script");
script.src = location.hash.slice(1);
script.onload = () => document.title = "read " + window.key;
script.onerror = () => document.title = "refused";
document.head.append(script);
document.getElementById("from").textContent = "from " + document.referrer;
</script>`})
	ib := newIntegrationBrowser(t)
	for name, text := range map[string]string{
		"config.js":  `window.key = "private"`,
		"index.html": `<title>Home</title><script src="config.js"></script><a href="#">Out</a><script>document.querySelector("a").href = "` + address + `/#" + location.origin + "/config.js"</script>`,
	} {
		if err := os.WriteFile(filepath.Join(ib.worktree, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ib.run(t, "browser_open", map[string]any{"url": "index.html"})
	snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
	ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, "link", "Out")})
	var seen string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !strings.Contains(seen, `title="refused"`); time.Sleep(50 * time.Millisecond) {
		seen = ib.run(t, "browser_snapshot", map[string]any{}).Content
	}
	if !strings.Contains(seen, `title="refused"`) || strings.Contains(seen, "from http://workspace") {
		t.Errorf("another site sees:\n%s", seen)
	}
}
