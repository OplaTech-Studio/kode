package browser_test

import "testing"

// The page is guarded before it loads anything, so a guard Chrome does not take
// means no browsing.
func TestBrowserDoesNotBrowseUnguarded(t *testing.T) {
	t.Parallel()
	for _, method := range []string{
		"Network.setBypassServiceWorker",
		"Page.addScriptToEvaluateOnNewDocument",
		"Fetch.enable",
	} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
			h.cdp.fail(method)
			out := h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
			if !out.IsError || h.cdp.countCalls("Page.navigate") != 0 {
				t.Fatalf("browsed without %s: %d navigations, %+v", method, h.cdp.countCalls("Page.navigate"), out)
			}
		})
	}
}
