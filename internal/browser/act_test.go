package browser_test

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/browser"
)

func newActHarness(t *testing.T) *browserHarness {
	t.Helper()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
	h.run(t, "browser_snapshot", map[string]any{})
	return h
}

func act(action, ref, value string) map[string]any {
	return map[string]any{"action": action, "ref": ref, "value": value}
}

// The schema is written by hand; an action it lacks is one no model can use.
func TestBrowserActOffersEveryAction(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, nil, nil, false, nil)
	tool, _ := h.reg.Get("browser_act")
	var schema struct {
		Properties struct {
			Action struct{ Enum []string } `json:"action"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tool.Spec().Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	offered := slices.Sorted(slices.Values(schema.Properties.Action.Enum))
	if known := browser.PageActions(); !slices.Equal(offered, known) {
		t.Fatalf("offered %v, known %v", offered, known)
	}
}

func TestBrowserActRefusesWhatItCannotDo(t *testing.T) {
	t.Parallel()
	h := newActHarness(t)
	h.cdp.answer = func(method string, _ map[string]any) map[string]any {
		if method == "Page.getNavigationHistory" {
			return map[string]any{"currentIndex": 1, "entries": []map[string]any{{"id": 1, "url": "about:blank"}, {"id": 2, "url": "https://approved.example/"}}}
		}
		return nil
	}
	const clipboard = "clipboard"
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{act("dance", "", ""), "unknown action"},
		{act("hover", "", ""), "needs a ref"},
		{act("select", "e2", ""), "needs a value"},
		{act("hover", "e99", ""), "unknown element ref"},
		{act("scroll", "", "sideways"), "up, down, top or bottom"},
		{act("press_key", "", "Hyper+x"), "unknown key"},
		{act("press_key", "", "Enterr"), "unknown key"},
		{act("press_key", "", "Control+v"), clipboard},
		{act("press_key", "", "ctrl + shift + V"), clipboard},
		{act("press_key", "", "Meta+c"), clipboard},
		{act("press_key", "", "cmd+X"), clipboard},
		{act("press_key", "", "Shift+Delete"), clipboard},
		{act("press_key", "", "Shift+Insert"), "unknown key"},
		{act("resize", "", "390"), "390x844"},
		{act("color_scheme", "", "blue"), "light or dark"},
		{act("resize", "", "10x844"), "390x844"},
		{act("resize", "", "390x99999"), "390x844"},
		{act("back", "", ""), "no page to go back to"},
		{act("forward", "", ""), "no page to go forward to"},
	} {
		if out := h.run(t, "browser_act", tc.args); !out.IsError || !strings.Contains(out.Content, tc.want) {
			t.Errorf("%v = %+v, want an error with %q", tc.args, out, tc.want)
		}
	}
	for _, method := range []string{"Input.dispatchKeyEvent", "Emulation.setDeviceMetricsOverride", "Page.navigateToHistoryEntry"} {
		if n := h.cdp.countCalls(method); n != 0 {
			t.Errorf("%s was sent %d times", method, n)
		}
	}
}

func TestBrowserActPressesKeys(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]map[string]any{
		"Enter":      {"key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13.0, "modifiers": 0.0, "text": "\r"},
		"arrowdown":  {"key": "ArrowDown", "code": "ArrowDown", "windowsVirtualKeyCode": 40.0, "modifiers": 0.0},
		"a":          {"key": "a", "code": "KeyA", "windowsVirtualKeyCode": 65.0, "modifiers": 0.0, "text": "a"},
		"7":          {"key": "7", "code": "Digit7", "windowsVirtualKeyCode": 55.0, "modifiers": 0.0, "text": "7"},
		"+":          {"key": "+", "modifiers": 0.0, "text": "+"},
		"é":          {"key": "é", "modifiers": 0.0, "text": "é"},
		" ":          {"key": " ", "code": "Space", "windowsVirtualKeyCode": 32.0, "modifiers": 0.0, "text": " "},
		"space":      {"key": " ", "code": "Space", "windowsVirtualKeyCode": 32.0, "modifiers": 0.0, "text": " "},
		"Control+a":  {"key": "a", "code": "KeyA", "windowsVirtualKeyCode": 65.0, "modifiers": 2.0, "commands": []any{"selectAll"}},
		"Control++":  {"key": "+", "modifiers": 2.0},
		"Shift+Tab":  {"key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9.0, "modifiers": 8.0},
		"Alt+Meta+K": {"key": "K", "code": "KeyK", "windowsVirtualKeyCode": 75.0, "modifiers": 5.0},
	} {
		h := newActHarness(t)
		if out := h.run(t, "browser_act", act("press_key", "", value)); out.IsError || strings.Contains(out.Content, value) && value != "a" && value != " " && value != "space" {
			t.Errorf("%q = %+v", value, out)
		}
		sent := h.cdp.sent("Input.dispatchKeyEvent")
		if len(sent) != 2 || sent[0]["type"] != "keyDown" || sent[1]["type"] != "keyUp" {
			t.Fatalf("%q sent %v", value, sent)
		}
		got := maps.Clone(sent[0])
		delete(got, "type")
		if !jsonEqual(t, got, want) {
			t.Errorf("%q sent %v, want %v", value, got, want)
		}
	}
}

func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	return string(mustRawJSON(t, a)) == string(mustRawJSON(t, b))
}

// Reloading the answer to a form sends the form again, which may order twice.
func TestBrowserActDoesNotResendAForm(t *testing.T) {
	t.Parallel()
	for method, refused := range map[string]bool{"POST": true, "GET": false} {
		h := newActHarness(t)
		h.cdp.answer = func(method string, _ map[string]any) map[string]any {
			if method == "Page.reload" {
				h.cdp.emitEvent("sess-1", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": "page-1", "loaderId": "loader-2", "url": "https://approved.example/done"}})
				h.cdp.emitEvent("sess-1", "Page.loadEventFired", map[string]any{})
				return map[string]any{}
			}
			return nil
		}
		h.cdp.clickTriggersNav[103] = fakeFetchStep{URL: "https://approved.example/done", Method: method}
		h.run(t, "browser_click", map[string]any{"ref": "e3"})
		out := h.run(t, "browser_act", act("reload", "", ""))
		if out.IsError != refused || refused && !strings.Contains(out.Content, "send it again") || h.cdp.countCalls("Page.reload") != map[bool]int{true: 0, false: 1}[refused] {
			t.Errorf("reload after %s = %+v", method, out)
		}
	}
}

func TestBrowserActWaitForText(t *testing.T) {
	t.Parallel()
	h := newActHarness(t)
	began := time.Now()
	h.cdp.answer = func(method string, params map[string]any) map[string]any {
		if expr, _ := params["expression"].(string); method == "Runtime.evaluate" && strings.Contains(expr, "innerText") {
			there := strings.Contains(expr, `"say \"done\""`) && time.Since(began) > 300*time.Millisecond
			return map[string]any{"result": map[string]any{"type": "boolean", "value": there}}
		}
		return nil
	}
	if out := h.run(t, "browser_act", act("wait_for", "", `say "done"`)); out.IsError || !strings.Contains(out.Content, "is on the page") {
		t.Fatalf("text that appears = %+v", out)
	}
	browser.SetTimeouts(h.mgr, time.Second, 500*time.Millisecond)
	if out := h.run(t, "browser_act", act("wait_for", "", "never")); !out.IsError || !strings.Contains(out.Content, "did not appear") {
		t.Fatalf("text that does not = %+v", out)
	}
}
