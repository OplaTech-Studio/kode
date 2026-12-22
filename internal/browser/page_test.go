package browser_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

func (h *browserHarness) run(t *testing.T, name string, args map[string]any) tools.CallOutput {
	t.Helper()
	out, err := h.reg.Execute(context.Background(), name, mustRawJSON(t, args))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

// An address that cannot be read cannot be checked against the policy: every
// tool that looks at the page reports that instead of going on.
func TestBrowserUnreadablePageAddressFailsEveryPageTool(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	open := map[string]any{"url": "https://approved.example/start"}
	h.run(t, "browser_open", open)
	h.run(t, "browser_snapshot", map[string]any{})
	h.cdp.fail("Page.getFrameTree")

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"browser_click", map[string]any{"ref": "e3"}},
		{"browser_type", map[string]any{"ref": "e2", "text": "x", "submit": true}},
		{"browser_snapshot", map[string]any{}},
		{"browser_screenshot", map[string]any{}},
		{"browser_open", open}, // last: it drops the refs
	} {
		out := h.run(t, tc.tool, tc.args)
		if !out.IsError || !strings.Contains(out.Content, "address could not be checked") {
			t.Errorf("%s with an unreadable page address = %+v, want that error", tc.tool, out)
		}
		if strings.Contains(out.Content, "approved.example/start") {
			t.Errorf("%s reported an address it could not read: %s", tc.tool, out.Content)
		}
	}
	for _, method := range []string{"Input.dispatchMouseEvent", "Input.insertText", "Input.dispatchKeyEvent"} {
		if n := h.cdp.countCalls(method); n != 0 {
			t.Errorf("%s was sent %d times to an unchecked page", method, n)
		}
	}
}

// Another #fragment of the open document is not a load: Chrome names no loader
// and sends no load event, so waiting for one runs into the load limit.
func TestBrowserOpeningAnotherFragmentDoesNotWaitForALoad(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	for _, fragment := range []string{"#a", "#b", "#b"} {
		url := "https://approved.example/docs" + fragment
		out := h.run(t, "browser_open", map[string]any{"url": url})
		if out.IsError || strings.Contains(out.Content, "still loading") || !strings.Contains(out.Content, `url="`+url+`"`) {
			t.Fatalf("browser_open %s = %+v", url, out)
		}
	}
}
