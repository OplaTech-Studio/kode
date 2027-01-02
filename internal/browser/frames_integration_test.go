//go:build integration

package browser_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// The page is on 127.0.0.1. A frame on localhost is another site, which Chrome
// runs in a process of its own, and one of 127.0.0.1 inside that is yet another.
func TestIntegrationBrowserWorksInsideFrames(t *testing.T) {
	var near, far string
	content := func(name, more string) string {
		return fmt.Sprintf(`<title>%s</title><h1>heading of %s</h1><div style="height:900px"></div>
<label>Name of %[1]s<input oninput="out.textContent = '%[1]s got ' + value + (event.isTrusted ? '' : ' by script')"></label>
<button onclick="out.textContent = 'clicked in %[1]s' + (event.isTrusted ? '' : ' by script'); console.log('logged by %[1]s')">Press %[1]s</button><p id="out"></p>
<select aria-label="List of %[1]s" onchange="out.textContent = '%[1]s chose ' + value"><option>one<option>two</select>%[3]s`, name, name, more)
	}
	frame := func(src string) string {
		return `<div style="height:700px"></div><iframe style="margin:30px 0 0 40px;border:5px solid;padding:7px;width:500px;height:400px" src="` + src + `"></iframe>`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		pages := map[string]string{
			"/":       content("page", frame(near+"/same")+frame(far+"/other")),
			"/same":   content("same", ""),
			"/other":  content("other", frame(near+"/nested")),
			"/nested": content("nested", frame(near+"/deep")),
			"/deep":   content("deep", ""),
		}
		_, _ = w.Write([]byte(pages[r.URL.Path]))
	}))
	defer srv.Close()
	near = srv.URL
	far = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)

	ib := startIntegrationBrowser(t, twoSites)
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
	if out := ib.run(t, "browser_act", act("wait_for", "", "heading of deep")); out.IsError {
		t.Fatalf("wait for a text in a frame = %+v", out)
	}
	for _, name := range []string{"page", "same", "other", "nested", "deep"} {
		t.Run(name, func(t *testing.T) {
			look := func() string {
				t.Helper()
				return ib.run(t, "browser_snapshot", map[string]any{}).Content
			}
			shows := func(what string) {
				t.Helper()
				if snap := look(); !strings.Contains(snap, what) {
					t.Errorf("no %q in\n%s", what, snap)
				}
			}
			ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, look(), "button", "Press "+name)})
			shows(`"clicked in ` + name + `"`)
			ib.run(t, "browser_type", map[string]any{"ref": findRefForLabel(t, look(), "textbox", "Name of "+name), "text": "axolotl"})
			shows(`"` + name + ` got axolotl"`)
			ib.run(t, "browser_act", act("press_key", findRefForLabel(t, look(), "textbox", "Name of "+name), "Backspace"))
			shows(`"` + name + ` got`)
			ib.run(t, "browser_act", act("select", findRefForLabel(t, look(), "combobox", "List of "+name), "two"))
			shows(`"` + name + ` chose two"`)
			for start := time.Now(); !strings.Contains(ib.run(t, "browser_console", map[string]any{}).Content, "logged by "+name); time.Sleep(20 * time.Millisecond) {
				if time.Since(start) > 5*time.Second {
					t.Fatal("the console lacks the line of the frame")
				}
			}
		})
	}
}

// A frame can leave the process it is in and come back, and what it wants to
// open in a window opens in a tab too.
func TestIntegrationBrowserFollowsAFrameThatNavigates(t *testing.T) {
	var near, far string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		pages := map[string]string{
			"/":     `<title>page</title><iframe src="/near"></iframe>`,
			"/near": `<a href="` + far + `/far">To far</a>`,
			"/far":  `<a href="` + near + `/near">To near</a> <a href="/tab" target="_blank">To tab</a>`,
			"/tab":  `<title>In a tab</title>`,
		}
		_, _ = w.Write([]byte(pages[r.URL.Path]))
	}))
	defer srv.Close()
	near = srv.URL
	far = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	ib := startIntegrationBrowser(t, twoSites)
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
	follow := func(link, shows string) {
		t.Helper()
		snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
		if out := ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, "link", link)}); out.IsError {
			t.Fatalf("click on %q = %+v", link, out)
		}
		if out := ib.run(t, "browser_act", act("wait_for", "", shows)); out.IsError {
			t.Fatalf("after %q: %+v", link, out)
		}
	}
	for range 2 {
		follow("To far", "To near")
		follow("To near", "To far")
	}
	follow("To far", "To near")
	snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
	out := ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, "link", "To tab")})
	if out.IsError || !strings.Contains(out.Content, "opened a new tab") || !strings.Contains(out.Content, `title="In a tab"`) {
		t.Fatalf("a link of a frame to a new window = %+v", out)
	}
}

// twoSites is shortLimits with a second address of the local server, which
// Chrome takes for another site.
func twoSites(cfg *config.Config, opts *browser.ManagerOptions) {
	shortLimits(cfg, opts)
	cfg.Permissions.AllowDomains = []string{"127.0.0.1", "localhost"}
}

// An overlay in a parent page or enclosing frame stops clicks into same-origin,
// cross-origin and nested frames without clicking the overlay itself.
func TestIntegrationBrowserRefusesCoveredFrameClick(t *testing.T) {
	var near, far string
	overlay := func(label string) string {
		return `<div style="position:fixed;inset:0;background:rgba(0,0,0,.5)" onclick="document.title='hit-overlay'"><button style="position:fixed;inset:0;width:100%;height:100%" onclick="document.title='hit-overlay'">` + label + `</button></div>`
	}
	box := func(src string) string {
		return `<iframe style="border:4px solid;padding:6px;width:400px;height:300px" src="` + src + `"></iframe>`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		pages := map[string]string{
			"/btn":                 `<title>leaf</title><button onclick="document.title='clicked'">Submit leaf</button>`,
			"/same":                `<title>same</title>` + box(near+"/btn") + overlay("Accept same"),
			"/cross":               `<title>cross</title>` + box(far+"/btn") + overlay("Accept cross"),
			"/mid-clean":           `<title>mid</title>` + box(near+"/inner"),
			"/mid-covered":         `<title>mid</title>` + box(near+"/inner") + overlay("Middle barrier"),
			"/inner":               `<title>inner</title>` + box(near+"/btn"),
			"/same-nested-mid":     `<title>same-nested</title><div style="margin:40px 0 0 50px">` + box(near+"/mid-covered") + `</div>`,
			"/nested-page-covered": `<title>nested-page</title>` + box(far+"/mid-clean") + overlay("Page barrier"),
			"/nested-mid-covered":  `<title>nested-mid</title>` + box(far+"/mid-covered"),
		}
		_, _ = w.Write([]byte(pages[r.URL.Path]))
	}))
	defer srv.Close()
	near = srv.URL
	far = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)

	ib := startIntegrationBrowser(t, twoSites)
	for _, tc := range []struct{ path, want string }{
		{"/same", "Accept same"},
		{"/cross", "Accept cross"},
		{"/same-nested-mid", "Middle barrier"},
		{"/nested-page-covered", "Page barrier"},
		{"/nested-mid-covered", "Middle barrier"},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			ib.run(t, "browser_open", map[string]any{"url": near + tc.path})
			if out := ib.run(t, "browser_act", act("wait_for", "", "Submit leaf")); out.IsError {
				t.Fatalf("wait_for = %+v", out)
			}
			snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
			out := ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, "button", "Submit leaf")})
			if !out.IsError || !strings.Contains(out.Content, tc.want) || strings.Contains(out.Content, "Clicked") {
				t.Errorf("%s: click = %+v, want error naming %q", tc.path, out, tc.want)
			}
			if after := ib.run(t, "browser_snapshot", map[string]any{}).Content; strings.Contains(after, "hit-overlay") {
				t.Errorf("%s: overlay took the click:\n%s", tc.path, after)
			}
		})
	}
}

// Honest clicks inside a cross-origin frame keep working after a scroll past a
// fixed header, through a pointer-events:none overlay, on label controls, on
// plain pointer-events:none elements, and in quirks-mode pages.
func TestIntegrationBrowserHonestFrameClicks(t *testing.T) {
	var far string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		pages := map[string]string{
			"/": `<title>quirks</title>
<header style="position:fixed;top:0;left:0;width:100%;height:60px;background:#ccc">Top bar</header>
<div style="position:fixed;inset:0;pointer-events:none">Ghost layer</div>
<div style="height:1000px"></div>
<iframe style="border:5px solid;padding:7px;width:500px;height:400px" src="` + far + `/child"></iframe>`,
			"/child": `<title>child</title><p id="out">none</p>
<button onclick="out.textContent='btn ok'">Old button</button>
<label><input type="checkbox" style="position:absolute;opacity:0;width:1px;height:1px" onchange="out.textContent='cb '+this.checked"><span style="display:block;width:60px;height:24px;background:green"></span>Toggle</label>
<div onclick="out.textContent='plain ok'"><span style="pointer-events:none">Plain span</span></div>`,
		}
		_, _ = w.Write([]byte(pages[r.URL.Path]))
	}))
	defer srv.Close()
	far = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)

	ib := startIntegrationBrowser(t, twoSites)
	ib.run(t, "browser_open", map[string]any{"url": srv.URL + "/"})
	if out := ib.run(t, "browser_act", act("wait_for", "", "Old button")); out.IsError {
		t.Fatalf("wait_for = %+v", out)
	}
	for _, tc := range []struct{ role, label, want string }{
		{"button", "Old button", `"btn ok"`},
		{"checkbox", "Toggle", `"cb true"`},
		{"StaticText", "Plain span", `"plain ok"`},
	} {
		snap := ib.run(t, "browser_snapshot", map[string]any{}).Content
		if out := ib.run(t, "browser_click", map[string]any{"ref": findRefForLabel(t, snap, tc.role, tc.label)}); out.IsError {
			t.Fatalf("%s: click failed: %+v", tc.label, out)
		}
		if after := ib.run(t, "browser_snapshot", map[string]any{}).Content; !strings.Contains(after, tc.want) {
			t.Errorf("%s: want %s in\n%s", tc.label, tc.want, after)
		}
	}
}
