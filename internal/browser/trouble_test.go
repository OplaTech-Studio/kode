package browser_test

import (
	"strings"
	"testing"
)

// What a person sees of a page that is in trouble, the model is told in the result of the call:
// it took the page of an error for the one it wanted, and the button of an export for broken.
func TestTheResultTellsWhatWentWrongWithThePage(t *testing.T) {
	t.Parallel()
	open := map[string]any{"url": "https://approved.example/a"}
	answered := func(h *browserHarness, status int) {
		h.cdp.emitEvent("sess-1", "Network.responseReceived", map[string]any{
			"requestId": "loader-1", "type": "Document", "frameId": "page-1", "response": map[string]any{"url": "https://approved.example/a", "status": status},
		})
	}
	for _, tc := range []struct {
		name, on   string // the call of kode at which it happens
		happens    func(h *browserHarness)
		reply      map[string]any
		tool       string
		args       map[string]any
		want, logs string
	}{
		{
			name: "an error page", on: "Page.navigate", happens: func(h *browserHarness) { answered(h, 404) },
			tool: "browser_open", args: open, want: "Opened the page (the server answered HTTP 404);",
		},
		{
			name: "an error without a page", on: "Page.navigate", happens: func(h *browserHarness) { answered(h, 500) },
			reply: map[string]any{"frameId": "page-1", "loaderId": "l", "errorText": "net::ERR_HTTP_RESPONSE_CODE_FAILURE"},
			tool:  "browser_open", args: open, want: "the server answered HTTP 500 without a page",
		},
		{
			name: "an address that is a download", on: "Page.navigate",
			happens: func(h *browserHarness) {
				h.cdp.emitEvent("sess-1", "Page.downloadWillBegin", map[string]any{"url": "https://approved.example/a?token=abc", "suggestedFilename": "a.zip"})
			},
			reply: map[string]any{"frameId": "page-1", "loaderId": "l", "errorText": "net::ERR_ABORTED"},
			tool:  "browser_open", args: open, want: "a file to download, not a page", logs: `[download] "a.zip" not saved: https://approved.example/a?token=[redacted]`,
		},
		{
			name: "a click that downloads", on: "Input.dispatchMouseEvent",
			happens: func(h *browserHarness) {
				h.cdp.emitEvent("sess-1", "Page.downloadWillBegin", map[string]any{"url": "https://approved.example/x", "suggestedFilename": "x.csv"})
			},
			tool: "browser_click", args: map[string]any{"ref": "e3"}, want: "offered a file to download", logs: `"x.csv"`,
		},
		{
			name: "a click that asks for a file", on: "Input.dispatchMouseEvent",
			happens: func(h *browserHarness) {
				h.cdp.emitEvent("sess-1", "Page.fileChooserOpened", map[string]any{"mode": "selectSingle"})
			},
			tool: "browser_click", args: map[string]any{"ref": "e3"}, want: "asked for a file of this computer",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newActHarness(t)
			h.cdp.answer = func(method string, _ map[string]any) map[string]any {
				if method != tc.on {
					return nil
				}
				tc.happens(h)
				return tc.reply
			}
			if out := h.run(t, tc.tool, tc.args); !strings.Contains(out.Content, tc.want) || out.IsError != (tc.reply != nil) {
				t.Errorf("%+v, want %q", out, tc.want)
			}
			if logs := h.run(t, "browser_console", map[string]any{}).Content; !strings.Contains(logs, tc.logs) {
				t.Errorf("no %q in\n%s", tc.logs, logs)
			}
		})
	}
}
