package browser_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func openInNewTab(url string) map[string]any { return map[string]any{"url": url, "new_tab": true} }

func TestBrowserTabs(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	h.cdp.before = func(method string, _ map[string]any, _ func(fakeFetchStep)) {
		if method == "Page.enable" {
			time.Sleep(50 * time.Millisecond) // time to take the new tab for a popup
		}
	}
	// Nothing is open yet, so there is nothing to keep.
	first := h.run(t, "browser_open", openInNewTab("https://approved.example/one"))
	if first.IsError || strings.Contains(first.Content, "tab 1") || h.cdp.countCalls("Target.createTarget") != 1 {
		t.Fatalf("first page = %+v", first)
	}
	h.run(t, "browser_snapshot", map[string]any{})
	second := h.run(t, "browser_open", openInNewTab("https://approved.example/two"))
	if second.IsError || !strings.Contains(second.Content, "tab 1: https://approved.example/one\ntab 2: https://approved.example/two (current)") {
		t.Fatalf("second page = %+v", second)
	}
	// Without this a page could write files into the user's downloads.
	denied := h.cdp.sent("Browser.setDownloadBehavior")
	if len(denied) != 2 || denied[0]["behavior"] != "deny" || denied[1]["behavior"] != "deny" || denied[1]["browserContextId"] != "profile-1" {
		t.Errorf("downloads: %v", denied)
	}
	for _, created := range h.cdp.sent("Target.createTarget") {
		if created["browserContextId"] != "profile-1" {
			t.Errorf("a tab in another profile has other cookies: %v", created)
		}
	}
	// Elements of the first page are not those of the second, nor after a return.
	for _, back := range []string{"", "1"} {
		if back != "" {
			if out := h.run(t, "browser_act", act("tab", "", back)); out.IsError || !strings.Contains(out.Content, "tab 1: https://approved.example/one (current)") {
				t.Fatalf("tab 1 = %+v", out)
			}
		}
		if out := h.run(t, "browser_click", map[string]any{"ref": "e3"}); !out.IsError || !strings.Contains(out.Content, "unknown element ref") {
			t.Fatalf("an element of another page: %+v", out)
		}
	}
	for _, wrong := range []string{"3", "0", "x", "-1"} {
		for _, action := range []string{"tab", "close_tab"} {
			if out := h.run(t, "browser_act", act(action, "", wrong)); !out.IsError || !strings.Contains(out.Content, "no tab has that number") {
				t.Errorf("%s %q = %+v", action, wrong, out)
			}
		}
	}
	if closed := h.cdp.closedTargets(); len(closed) != 0 {
		t.Fatalf("closed %v without being asked", closed)
	}
}

func TestBrowserClosesTabs(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	for _, page := range []string{"one", "two", "three"} {
		h.run(t, "browser_open", openInNewTab("https://approved.example/"+page))
	}
	if out := h.run(t, "browser_act", act("close_tab", "", "")); out.IsError || !strings.Contains(out.Content, "tab 1: https://approved.example/one\ntab 2: https://approved.example/two (current)") {
		t.Fatalf("close_tab = %+v", out)
	}
	// A number stays with its tab when others close, and is not used again.
	h.run(t, "browser_open", openInNewTab("https://approved.example/four"))
	if out := h.run(t, "browser_act", act("close_tab", "", "2")); out.IsError || !strings.Contains(out.Content, "tab 1: https://approved.example/one\ntab 4: https://approved.example/four (current)") {
		t.Fatalf("close_tab 2 = %+v", out)
	}
	if out := h.run(t, "browser_act", act("close_tab", "", "")); out.IsError || strings.Contains(out.Content, "tab 1") {
		t.Fatalf("close_tab = %+v", out)
	}
	if out := h.run(t, "browser_act", act("close_tab", "", "")); !out.IsError || !strings.Contains(out.Content, "only tab") {
		t.Fatalf("closing the last tab = %+v", out)
	}
	if closed := h.cdp.closedTargets(); !slices.Equal(closed, []string{"page-3", "page-2", "page-4"}) {
		t.Fatalf("closed %v", closed)
	}
	if first := h.cdp.sent("Target.closeTarget")[0]["targetId"]; first != "startup" {
		t.Errorf("the page Chrome started with stays open; %v was closed first", first)
	}
}

func TestBrowserTabsAreLimited(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	for i := range 8 {
		if out := h.run(t, "browser_open", openInNewTab(fmt.Sprintf("https://approved.example/%d", i))); out.IsError {
			t.Fatalf("tab %d = %+v", i+1, out)
		}
	}
	out := h.run(t, "browser_open", openInNewTab("https://approved.example/more"))
	if !out.IsError || !strings.Contains(out.Content, "close one") || h.cdp.countCalls("Target.createTarget") != 8 {
		t.Fatalf("one tab too many = %+v", out)
	}
}

// A page that could not be opened leaves no empty tab, and the one that was
// open stays the current one.
func TestBrowserTabThatFailsToOpenGoesAway(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/one"})
	h.cdp.openFetchChain = []fakeFetchStep{{URL: "https://unapproved.example/", ResourceType: "Document"}}
	if out := h.run(t, "browser_open", openInNewTab("https://approved.example/two")); !out.IsError {
		t.Fatalf("redirect to an unknown domain = %+v", out)
	}
	if closed := h.cdp.closedTargets(); !slices.Equal(closed, []string{"page-2"}) {
		t.Fatalf("closed %v", closed)
	}
	if out := h.run(t, "browser_act", act("tab", "", "")); strings.Contains(out.Content, "tab 2") {
		t.Fatalf("tabs = %+v", out)
	}
}

// Only the page a call is about may ask the user: another tab would ask under
// the name of a call it has nothing to do with.
func TestBrowserBackgroundTabMayNotAsk(t *testing.T) {
	t.Parallel()
	approver := &testWebApprover{canAnswer: true, decide: func(ui.WebPrompt) ui.ApprovalResult {
		return ui.ApprovalResult{Approved: true}
	}}
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, approver)
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/one"})
	h.run(t, "browser_open", openInNewTab("https://approved.example/two"))
	h.run(t, "browser_snapshot", map[string]any{})
	h.cdp.before = func(method string, _ map[string]any, _ func(fakeFetchStep)) {
		if method != "Input.dispatchKeyEvent" {
			return
		}
		h.cdp.emitEvent("sess-1", "Fetch.requestPaused", map[string]any{
			"requestId": "background", "resourceType": "Image", "request": map[string]any{"url": "https://unapproved.example/", "method": "GET"},
		})
		h.cdp.emitEvent("sess-1", "Runtime.consoleAPICalled", map[string]any{"type": "log", "args": []map[string]any{{"value": "from the first page"}}})
		h.cdp.emitEvent("sess-of-a-popup", "Runtime.consoleAPICalled", map[string]any{"type": "log", "args": []map[string]any{{"value": "from the popup"}}})
		h.cdp.emitEvent("sess-1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": "page-1", "loaderId": "l", "url": "https://approved.example/moved"}})
	}
	out := h.run(t, "browser_act", act("press_key", "", "Escape"))
	refused := h.cdp.sent("Fetch.failRequest")
	for deadline := time.Now().Add(10 * time.Second); len(refused) == 0 && time.Now().Before(deadline); refused = h.cdp.sent("Fetch.failRequest") {
		time.Sleep(10 * time.Millisecond)
	}
	if out.IsError || len(approver.prompts) != 0 || len(refused) != 2 || refused[0]["requestId"] != "background" {
		t.Fatalf("%+v; prompts %v; refused %v", out, approver.prompts, refused)
	}
	if out := h.run(t, "browser_console", map[string]any{}); strings.Contains(out.Content, "from the ") {
		t.Errorf("the console of another page: %s", out.Content)
	}
	if out := h.run(t, "browser_act", act("tab", "", "")); !strings.Contains(out.Content, "tab 1: https://approved.example/moved\n") {
		t.Errorf("tabs = %+v", out)
	}
	h.run(t, "browser_act", act("tab", "", "1"))
	if out := h.run(t, "browser_console", map[string]any{}); !strings.Contains(out.Content, "from the first page") {
		t.Errorf("the console of the first page: %s", out.Content)
	}
}

// The pages may open no windows. What a click wanted one for opens in a tab,
// under the same checks as any address.
func TestBrowserClickOpensAWindowAsATab(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		url     string
		gesture bool
		posts   bool
		want    string
		tabs    int
	}{
		"allowed":        {"https://approved.example/next", true, false, "opened a new tab", 2},
		"unknown domain": {"https://unapproved.example/", true, false, "requires interactive approval", 1},
		"scheme":         {"file:///etc/passwd", true, false, "blocked", 1},
		"posted form":    {"https://approved.example/next", true, true, "nothing was sent", 1},
		"no click of it": {"https://approved.example/next", false, false, "Clicked [e3]; the page is now", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newActHarness(t)
			h.cdp.answer = func(method string, params map[string]any) map[string]any {
				if fn, _ := params["functionDeclaration"].(string); method == "Runtime.callFunctionOn" && strings.Contains(fn, "form.method") {
					return map[string]any{"result": map[string]any{"type": "boolean", "value": tc.posts}}
				}
				if method == "Input.dispatchMouseEvent" && params["type"] == "mouseReleased" {
					h.cdp.emitEvent("sess-1", "Page.windowOpen", map[string]any{"url": tc.url, "userGesture": tc.gesture})
				}
				return nil
			}
			out := h.run(t, "browser_click", map[string]any{"ref": "e3"})
			if !strings.Contains(out.Content, tc.want) || out.IsError != (tc.tabs == 1 && tc.gesture) {
				t.Errorf("click = %+v", out)
			}
			if n := h.cdp.countCalls("Target.createTarget"); n != tc.tabs {
				t.Errorf("%d tabs, want %d", n, tc.tabs)
			}
		})
	}
}
