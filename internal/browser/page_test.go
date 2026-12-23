package browser_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func (h *browserHarness) run(t *testing.T, name string, args map[string]any) tools.CallOutput {
	t.Helper()
	return runIn(t, h.reg, name, args)
}

func runIn(t *testing.T, reg *tools.Registry, name string, args map[string]any) tools.CallOutput {
	t.Helper()
	out, err := reg.Execute(context.Background(), name, mustRawJSON(t, args))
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
// and sends no load event, so waiting for one runs into the load limit. The
// result says the page was not reloaded, or the model reads old content as new.
func TestBrowserOpeningAnotherFragmentDoesNotWaitForALoad(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	for n, fragment := range []string{"#a", "#b", "#b"} {
		url := "https://approved.example/docs" + fragment
		out := h.run(t, "browser_open", map[string]any{"url": url})
		if out.IsError || strings.Contains(out.Content, "still loading") || !strings.Contains(out.Content, `url="`+url+`"`) {
			t.Fatalf("browser_open %s = %+v", url, out)
		}
		if strings.Contains(out.Content, "not reloaded") != (n > 0) {
			t.Fatalf("browser_open %s, call %d: %s", url, n+1, out.Content)
		}
	}
}

// The time a person takes to answer a prompt is theirs, not the page's: what
// they approve still happens.
func TestBrowserApprovalTimeIsNotChargedToTheTimeLimits(t *testing.T) {
	t.Parallel()
	const limit, thinking = 2 * time.Second, 2500 * time.Millisecond
	const other = "https://unapproved.example/next"
	for _, tc := range []struct {
		name   string
		set    func(*fakeCDPServer)
		notify bool // the time goes to a Notification hook, not the person
		hook   bool // a PreToolUse hook asks about browser_click
		click  bool
		want   string
	}{
		{name: "notification hook before a redirect prompt", notify: true, want: `url="` + other + `"`,
			set: func(s *fakeCDPServer) { s.openFetchChain = []fakeFetchStep{{URL: other}} }},
		{name: "notification hook before a click's prompt", notify: true, click: true, want: "Clicked [e3]",
			set: func(s *fakeCDPServer) { s.boxHrefByNode[103] = other }},
		{name: "request that holds the loaded page", want: `url="https://approved.example/"`,
			set: func(s *fakeCDPServer) {
				var once sync.Once
				s.before = func(method string, _ map[string]any, request func(fakeFetchStep)) {
					if method == "Page.getFrameTree" {
						once.Do(func() { request(fakeFetchStep{URL: other, ResourceType: "XHR"}) })
					}
				}
			}},
		{name: "redirect during open", want: `url="` + other + `"`,
			set: func(s *fakeCDPServer) { s.openFetchChain = []fakeFetchStep{{URL: other}} }},
		{name: "link target of a click", click: true, want: "Clicked [e3]",
			set: func(s *fakeCDPServer) { s.boxHrefByNode[103] = other }},
		{name: "navigation after a click", click: true, want: `url="` + other + `"`,
			set: func(s *fakeCDPServer) { s.clickTriggersNav[103] = fakeFetchStep{URL: other} }},
		{name: "hook confirmation of a click", click: true, hook: true, want: "Clicked [e3]",
			set: func(*fakeCDPServer) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wait, hookTime := thinking, time.Duration(0)
			if tc.notify {
				wait, hookTime = 0, thinking
			}
			approver := &testWebApprover{
				canAnswer: true,
				confirm:   func(string) bool { time.Sleep(wait); return true },
				decide: func(ui.WebPrompt) ui.ApprovalResult {
					time.Sleep(wait)
					return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}
				},
			}
			h := newBrowserHarness(t, []string{"approved.example"}, nil, false, approver)
			browser.SetTimeouts(h.mgr, limit, limit)
			browser.SetNotifyApproval(h.mgr, func(context.Context, string) { time.Sleep(hookTime) })
			tc.set(h.cdp)
			reg := h.reg
			if tc.hook {
				reg, _ = newHookAskRegistry(t, h, approver, "browser_click")
			}
			out := runIn(t, reg, "browser_open", map[string]any{"url": "https://approved.example/"})
			if tc.click {
				h.run(t, "browser_snapshot", map[string]any{})
				out = runIn(t, reg, "browser_click", map[string]any{"ref": "e3"})
			}
			approver.mu.Lock()
			defer approver.mu.Unlock()
			if asked := len(approver.prompts) + len(approver.questions); asked != 1 || out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("after %d approved prompt(s): %+v, want %q", asked, out, tc.want)
			}
		})
	}
}

// Without a prompt the limits hold, and a cancelled turn ends the call at once.
func TestBrowserUnansweredCallTimesOutOrIsCancelled(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
	h.run(t, "browser_snapshot", map[string]any{})

	h.cdp.hang("Input.dispatchMouseEvent")
	browser.SetTimeouts(h.mgr, time.Second, 500*time.Millisecond)
	out := h.run(t, "browser_click", map[string]any{"ref": "e3"})
	if !out.IsError || !strings.Contains(out.Content, "context deadline exceeded") {
		t.Fatalf("click that Chrome never answers = %+v", out)
	}

	browser.SetTimeouts(h.mgr, time.Minute, time.Minute)
	for method, tool := range map[string]string{
		"Input.dispatchMouseEvent": "browser_click",
		"Page.getFrameTree":        "browser_snapshot",
	} {
		h.cdp.hang(method)
		ctx, cancel := context.WithCancel(context.Background())
		stop := time.AfterFunc(200*time.Millisecond, cancel)
		args := map[string]any{}
		if tool == "browser_click" {
			args["ref"] = "e3"
		}
		_, err := h.reg.Execute(ctx, tool, mustRawJSON(t, args))
		stop.Stop()
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled %s returned err = %v, want context.Canceled", tool, err)
		}
	}
}

// Nothing may wait for a person in the headless browser: alert, confirm and
// prompt are dismissed, so no page gets a yes nobody gave, and beforeunload is
// accepted, so the page can be left.
func TestBrowserAnswersJavaScriptDialogs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind, message string
		accept        bool
		line          string
	}{
		{"alert", strings.Repeat("long ", 200), false, "… (dismissed by kode)"},
		{"confirm", "delete everything?", false, "[dialog.confirm] delete everything? (dismissed by kode)"},
		{"prompt", "your name?", false, "[dialog.prompt] your name? (dismissed by kode)"},
		{"beforeunload", "leave?", true, "[dialog.beforeunload] leave? (accepted by kode)"},
		{"somethingnew", "?", false, "[dialog.somethingnew] ? (dismissed by kode)"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			t.Parallel()
			h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
			h.cdp.dialog = map[string]any{"type": tc.kind, "message": tc.message}
			out := h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
			if !strings.Contains(out.Content, "opened a JavaScript dialog") {
				t.Errorf("browser_open does not mention the dialog:\n%s", out.Content)
			}
			answers := h.cdp.sent("Page.handleJavaScriptDialog")
			for deadline := time.Now().Add(5 * time.Second); len(answers) == 0 && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
				answers = h.cdp.sent("Page.handleJavaScriptDialog")
			}
			if len(answers) != 1 || answers[0]["accept"] != tc.accept {
				t.Errorf("answers = %v, want one with accept=%v", answers, tc.accept)
			}
			if con := h.run(t, "browser_console", map[string]any{}); !strings.Contains(con.Content, tc.line) {
				t.Errorf("console lacks %q:\n%s", tc.line, con.Content)
			}
		})
	}
}

// A click Chrome was given is never reported as failed or blocked because the
// page is too busy to answer afterwards: the model would click again.
func TestBrowserClickOnAPageThatStopsAnsweringIsReportedAsSent(t *testing.T) {
	t.Parallel()
	for name, stuck := range map[string]func(method string, params map[string]any) bool{
		"address cannot be read": func(method string, _ map[string]any) bool { return method == "Page.getFrameTree" },
		"title cannot be read":   func(method string, _ map[string]any) bool { return method == "Runtime.evaluate" },
		"release never acknowledged": func(method string, params map[string]any) bool {
			return method == "Input.dispatchMouseEvent" && params["type"] == "mouseReleased"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
			var pressed atomic.Bool
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			h.cdp.before = func(method string, params map[string]any, _ func(fakeFetchStep)) {
				if params["type"] == "mousePressed" {
					pressed.Store(true)
				}
				if pressed.Load() && stuck(method, params) {
					<-release
				}
			}
			h.run(t, "browser_open", map[string]any{"url": "https://approved.example/pay"})
			h.run(t, "browser_snapshot", map[string]any{})
			browser.SetTimeouts(h.mgr, time.Second, time.Second)

			out := h.run(t, "browser_click", map[string]any{"ref": "e3"})
			// A page that only holds the acknowledgement still tells its address.
			answers := name == "release never acknowledged"
			if out.IsError || !strings.Contains(out.Content, "Clicked [e3]") || strings.Contains(out.Content, "approved.example") != answers {
				t.Fatalf("click on a page that stops answering = %+v", out)
			}
			for _, call := range h.cdp.sent("Runtime.callFunctionOn") {
				if decl, _ := call["functionDeclaration"].(string); strings.Contains(decl, "this.click()") {
					t.Fatal("the click was sent a second time through click()")
				}
			}
		})
	}
}

// A load event names no document, so only one that follows the commit of the
// opened page says it has loaded: the page being left may still finish.
func TestBrowserOpenWaitsForTheLoadOfItsOwnDocument(t *testing.T) {
	t.Parallel()
	load := fakeDocEvent{}
	for _, tc := range []struct {
		name    string
		events  []fakeDocEvent // after the reply, which names loader-1
		loading bool
	}{
		{"the page being left finishes first", []fakeDocEvent{load, {"loader-1"}}, true},
		{"the page being left commits and loads first", []fakeDocEvent{{"loader-0"}, load, {"loader-1"}}, true},
		{"a redirect by script replaces the page before it loads", []fakeDocEvent{{"loader-1"}, {"loader-2"}, load}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
			browser.SetTimeouts(h.mgr, time.Second, time.Second)
			h.cdp.events = tc.events
			out := h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
			if out.IsError || strings.Contains(out.Content, "still loading") != tc.loading {
				t.Fatalf("browser_open = %+v, want still loading: %v", out, tc.loading)
			}
		})
	}
}

// A popup whose server has not answered does not answer the call that lets it
// run either; it is closed all the same, or it stays in front of kode's page.
func TestBrowserPopupThatDoesNotAnswerIsStillClosed(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
	h.cdp.hang("Runtime.runIfWaitingForDebugger")
	h.cdp.emitEvent("", "Target.attachedToTarget", map[string]any{
		"sessionId":  "sess-popup",
		"targetInfo": map[string]any{"targetId": "popup-1", "type": "page"},
	})
	closed := h.cdp.sent("Target.closeTarget")
	for deadline := time.Now().Add(10 * time.Second); len(closed) == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		closed = h.cdp.sent("Target.closeTarget")
	}
	if len(closed) != 1 || closed[0]["targetId"] != "popup-1" {
		t.Fatalf("Target.closeTarget calls = %v, want one for popup-1", closed)
	}
}

// A frame the policy refuses leaves the page the call asked for in place, so
// the call is not reported as failed or rejected: the model would submit
// again. What the person typed when refusing still reaches the model.
func TestBrowserRefusedFrameDoesNotFailTheCallThatLoadedIt(t *testing.T) {
	t.Parallel()
	ad := fakeFetchStep{URL: "https://unapproved.example/ad", FrameID: "frame-ad"}
	for _, tc := range []struct {
		name, tool, method, event string
		args                      map[string]any
	}{
		{name: "open", tool: "browser_open", args: map[string]any{"url": "https://approved.example/pay"}},
		{name: "click", tool: "browser_click", method: "Input.dispatchMouseEvent", event: "mouseReleased",
			args: map[string]any{"ref": "e3"}},
		{name: "submit", tool: "browser_type", method: "Input.dispatchKeyEvent", event: "keyDown",
			args: map[string]any{"ref": "e2", "text": "x", "submit": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			approver := &testWebApprover{canAnswer: true, decide: func(ui.WebPrompt) ui.ApprovalResult {
				return ui.ApprovalResult{Feedback: "no adverts"}
			}}
			h := newBrowserHarness(t, []string{"approved.example"}, nil, false, approver)
			if tc.method == "" {
				h.cdp.openFetchChain = []fakeFetchStep{ad}
			} else {
				h.cdp.before = func(method string, params map[string]any, request func(fakeFetchStep)) {
					if method == tc.method && params["type"] == tc.event {
						request(ad)
					}
				}
				h.run(t, "browser_open", map[string]any{"url": "https://approved.example/pay"})
				h.run(t, "browser_snapshot", map[string]any{})
			}
			out := h.run(t, tc.tool, tc.args)
			if out.IsError || out.UserRejected || !strings.Contains(out.Content, "a frame was not loaded") || !strings.Contains(out.Content, "no adverts") {
				t.Fatalf("%s with a refused frame = %+v", tc.tool, out)
			}
		})
	}
}

// A navigation the policy refuses after a click is an error, but the click was
// sent and may have submitted a form.
func TestBrowserBlockedNavigationAfterAClickSaysTheClickWasSent(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	h.cdp.clickTriggersNav[103] = fakeFetchStep{URL: "https://unapproved.example/next"}
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/pay"})
	h.run(t, "browser_snapshot", map[string]any{})
	out := h.run(t, "browser_click", map[string]any{"ref": "e3"})
	if !out.IsError || !strings.Contains(out.Content, "Clicked [e3]") || !strings.Contains(out.Content, "unapproved.example") {
		t.Fatalf("click that leads to a refused page = %+v", out)
	}
}

// Chrome answers nothing about a page whose next navigation is waiting for its
// server. A page browser_open loaded and that redirects itself is not stuck.
func TestBrowserOpenOfAPageThatRedirectsToASlowServerSucceeds(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	browser.SetTimeouts(h.mgr, time.Second, time.Second)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	h.cdp.before = func(method string, _ map[string]any, request func(fakeFetchStep)) {
		if method == "Page.getFrameTree" {
			request(fakeFetchStep{URL: "https://approved.example/slow"})
			<-release
		}
	}
	out := h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
	if out.IsError || !strings.Contains(out.Content, "navigating on") || !strings.Contains(out.Content, `url="https://approved.example/"`) {
		t.Fatalf("browser_open of a page that redirects to a slow server = %+v", out)
	}
}

// The page a click leads to may take its server a while. The click waits for
// it, and for a navigation that ends without a page, such as a download.
func TestBrowserClickWaitsForThePageItLeadsTo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		arrive func(h *browserHarness, sessionID string) bool
		want   string
	}{
		"slow server": {func(*browserHarness, string) bool {
			time.Sleep(300 * time.Millisecond)
			return true
		}, `the page is now:
<untrusted_browser_page url="https://approved.example/next"`},
		"download": {func(h *browserHarness, sessionID string) bool {
			h.cdp.emitEvent(sessionID, "Page.frameStoppedLoading", map[string]any{"frameId": "page-1"})
			return false
		}, `the page is now:
<untrusted_browser_page url="https://approved.example/pay"`},
		"a frame that stops loading is not the page": {func(h *browserHarness, sessionID string) bool {
			h.cdp.emitEvent(sessionID, "Page.frameStoppedLoading", map[string]any{"frameId": "frame-7"})
			time.Sleep(200 * time.Millisecond)
			return true
		}, `the page is now:
<untrusted_browser_page url="https://approved.example/next"`},
		"server that never answers": {func(*browserHarness, string) bool { return false }, "going to another page, which its server has not sent yet"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
			h.cdp.clickTriggersNav[103] = fakeFetchStep{URL: "https://approved.example/next"}
			h.cdp.arrive = func(sessionID string) bool { return tc.arrive(h, sessionID) }
			h.run(t, "browser_open", map[string]any{"url": "https://approved.example/pay"})
			h.run(t, "browser_snapshot", map[string]any{})
			browser.SetTimeouts(h.mgr, 5*time.Second, time.Second)
			if out := h.run(t, "browser_click", map[string]any{"ref": "e3"}); out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("click = %+v, want %q", out, tc.want)
			}
		})
	}
}

// Chrome takes longer over each dialog than over the one before. A page that
// keeps opening them loses the right to, one that asks once per click does not.
func TestBrowserTurnsOffTheDialogsOfAPageThatKeepsOpeningThem(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	h.run(t, "browser_open", map[string]any{"url": "https://approved.example/"})
	h.run(t, "browser_snapshot", map[string]any{})
	answered := 0
	open := func(times int) {
		t.Helper()
		for range times {
			h.cdp.emitEvent("sess-1", "Page.javascriptDialogOpening", map[string]any{"type": "confirm", "message": "sure?"})
		}
		answered += times
		for range 200 {
			if len(h.cdp.sent("Page.handleJavaScriptDialog")) == answered {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%d of %d dialogs were answered", len(h.cdp.sent("Page.handleJavaScriptDialog")), answered)
	}
	turnedOff := func() bool {
		return strings.Contains(h.run(t, "browser_console", map[string]any{}).Content, "kode has turned them off")
	}
	for range 4 {
		open(4)
		h.run(t, "browser_click", map[string]any{"ref": "e3"})
	}
	if turnedOff() {
		t.Fatal("a page that asks now and then lost its dialogs")
	}
	open(6)
	if !turnedOff() {
		t.Fatal("a page that keeps opening dialogs was left to")
	}
	silenced := 0
	for range 200 {
		silenced = 0
		for _, call := range h.cdp.sent("Runtime.evaluate") {
			if expr, _ := call["expression"].(string); strings.Contains(expr, "w.confirm") {
				silenced++
			}
		}
		if silenced > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if silenced != 1 {
		t.Fatalf("the page's dialogs were turned off %d times", silenced)
	}
}
