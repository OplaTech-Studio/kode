package browser_test

import (
	"strings"
	"testing"
	"time"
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

// Nothing that is sent to a page whose process has ended is ever answered: each call waited for
// its whole time and then said that the page is slow.
func TestACrashedPageIsSaidToHaveCrashed(t *testing.T) {
	t.Parallel()
	h := newActHarness(t)
	crash := true
	h.cdp.answer = func(method string, _ map[string]any) map[string]any {
		if method == "Accessibility.getFullAXTree" && crash {
			h.cdp.emitEvent("sess-1", "Inspector.targetCrashed", map[string]any{})
			<-t.Context().Done()
		}
		return nil
	}
	began := time.Now()
	for _, tool := range []string{"browser_snapshot", "browser_screenshot"} {
		if out := h.run(t, tool, map[string]any{}); !out.IsError || !strings.Contains(out.Content, "has crashed") || !strings.Contains(out.Content, "browser_open opens it again") {
			t.Errorf("%s = %+v", tool, out)
		}
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("that took %s", took)
	}
	crash = false
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
	if out := h.run(t, "browser_snapshot", map[string]any{}); out.IsError {
		t.Errorf("the page opened again: %+v", out)
	}
}

// A page in an endless loop holds its tab, and the next page would never appear in it.
func TestAPageThatHangsIsLeftForANewTab(t *testing.T) {
	t.Parallel()
	h := newActHarness(t)
	h.cdp.answer = func(_ string, params map[string]any) map[string]any {
		if params["session"] == "sess-1" && params["expression"] == "1" {
			<-t.Context().Done()
		}
		return nil
	}
	if out := h.run(t, "browser_open", map[string]any{"url": "https://approved.example/next"}); out.IsError || !strings.Contains(out.Content, "/next") || strings.Contains(out.Content, "tab 1") {
		t.Errorf("the next page = %+v, want it alone in a tab", out)
	}
	if closed := h.cdp.closedTargets(); len(closed) != 1 || closed[0] != "page-1" {
		t.Errorf("closed %v, want the page that hangs", closed)
	}
}

// Two hundred times the same error pushed out the one that had caused it, and after a reload the
// errors of before looked as if the repair had not helped.
func TestTheConsoleKeepsWhatMatters(t *testing.T) {
	t.Parallel()
	h := newActHarness(t)
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/broken"})
	logged := func(text string) {
		h.cdp.emitEvent("sess-1", "Runtime.consoleAPICalled", map[string]any{"type": "error", "args": []any{map[string]any{"value": text}}})
	}
	logged("the cause")
	for range 500 {
		logged("again")
	}
	logged("the end")
	for _, text := range []string{"Failed to load resource: the server responded with a status of 404 (Not Found)", "An iframe which has both allow-scripts and allow-same-origin for its sandbox attribute can escape its sandboxing."} {
		h.cdp.emitEvent("sess-1", "Log.entryAdded", map[string]any{"entry": map[string]any{"level": "warning", "text": text}})
	}
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/mended"})
	logs := h.run(t, "browser_console", map[string]any{}).Content
	if want := "[console.error] the cause\n[console.error] again (500 times)\n[console.error] the end\n[page] https://approved.example/mended\n"; !strings.Contains(logs, want) {
		t.Errorf("no %q in\n%s", want, logs)
	}
	if first := "[page] https://approved.example/\n"; strings.Contains(logs, first) {
		t.Errorf("a page that was left long ago is still there:\n%s", logs)
	}
}
