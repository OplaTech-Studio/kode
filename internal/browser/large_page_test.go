package browser_test

import (
	"fmt"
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

// A person scrolls to what is at the end of a long page. Before, each snapshot showed the same
// beginning, however far the page was scrolled, and a form at its end could not be used.
func TestASnapshotOfALongPageBeginsWhereTheScreenDoes(t *testing.T) {
	t.Parallel()
	h := newActHarness(t)
	const count = 1000
	nodes := []map[string]any{axTestNode("root", "RootWebArea", "", 1)}
	var children []string
	for i := range count {
		id := fmt.Sprint("n", i)
		children = append(children, id)
		nodes = append(nodes, axTestNode(id, "button", fmt.Sprint("item ", i), 1000+i))
	}
	nodes[0]["childIds"] = children
	screen := 0 // the item at its top
	h.cdp.answer = func(method string, params map[string]any) map[string]any {
		expr, _ := params["expression"].(string)
		switch {
		case method == "Accessibility.getFullAXTree":
			return map[string]any{"nodes": nodes}
		case screen > 0 && strings.Contains(expr, "createTreeWalker"):
			return map[string]any{"result": map[string]any{"objectId": "at-the-top"}}
		case params["objectId"] == "at-the-top":
			return map[string]any{"node": map[string]any{"backendNodeId": 1000 + screen}}
		}
		return nil
	}
	for _, tc := range []struct {
		at          int
		first, last int
		want        []string
	}{
		{at: 0, first: 0, last: 279, want: []string{"[720 elements further down are not shown; browser_act hover over e280,"}},
		{at: 500, first: 499, last: 778, want: []string{"[499 elements further up are not shown; browser_act scroll top,", "[221 elements further down are not shown; browser_act hover over e779,"}},
		{at: 990, first: 720, last: 999, want: []string{"[720 elements further up"}},
	} {
		screen = tc.at
		out := h.run(t, "browser_snapshot", map[string]any{}).Content
		for _, want := range append(tc.want, fmt.Sprintf("[e%d] button \"item %d\"\n", tc.first+1, tc.first), fmt.Sprintf("[e%d] button \"item %d\"\n", tc.last+1, tc.last)) {
			if !strings.Contains(out, want) {
				t.Errorf("at item %d: no %q in %.600s", tc.at, want, out)
			}
		}
		if shown := strings.Count(out, "button"); shown != tc.last-tc.first+1 {
			t.Errorf("at item %d: %d items shown, want %d", tc.at, shown, tc.last-tc.first+1)
		}
	}
	if out := h.run(t, "browser_click", map[string]any{"ref": "e1000"}); out.IsError {
		t.Errorf("the last item cannot be clicked: %s", out.Content)
	}
}
