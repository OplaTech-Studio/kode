package browser_test

import (
	"strings"
	"testing"
)

// A table with some thousand rows, or a page that logs a whole file, sends kode more than
// one message may hold. That once closed the pipe, and every later browser_open failed.
func TestAPageTooLargeToReadLeavesTheBrowserInUse(t *testing.T) {
	t.Parallel()
	h := newActHarness(t)
	large := true
	h.cdp.answer = func(method string, _ map[string]any) map[string]any {
		if method != "Accessibility.getFullAXTree" || !large {
			return nil
		}
		h.cdp.emitEvent("sess-1", "Runtime.consoleAPICalled", map[string]any{"args": []any{map[string]any{"value": strings.Repeat("y", 17<<20)}}})
		return map[string]any{"nodes": []map[string]any{axTestNode("1", "heading", strings.Repeat("x", 17<<20), 101)}}
	}
	out := h.run(t, "browser_snapshot", map[string]any{})
	if !out.IsError || !strings.Contains(out.Content, "browser_screenshot") {
		t.Errorf("the snapshot of it says %.300q, want what to do instead", out.Content)
	}
	large = false
	if out := h.run(t, "browser_snapshot", map[string]any{}); out.IsError || !strings.Contains(out.Content, `button "Continue"`) {
		t.Errorf("the next snapshot says %.300q", out.Content)
	}
	if tabs := h.cdp.countCalls("Target.createTarget"); tabs != 1 {
		t.Errorf("kode opened %d tabs, want the first one still in use", tabs)
	}
}
