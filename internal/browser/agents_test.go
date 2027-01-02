package browser_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// Two sub-agents that look at pages at the same time shared one tab: the one pressed the button
// that it knew as e3, and it was a button in the page that the other had opened meanwhile.
func TestEachAgentKeepsItsOwnPage(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	as := func(agent, tool string, args map[string]any) tools.CallOutput {
		t.Helper()
		ctx := tools.WithAgentContext(t.Context(), tools.AgentContext{Name: agent, IsSubagent: agent != "main"})
		out, err := h.reg.Execute(ctx, tool, mustRawJSON(t, args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	open := func(page string) map[string]any { return map[string]any{"url": "https://approved.example/" + page} }
	as("task-1", "browser_open", open("one"))
	as("task-1", "browser_snapshot", map[string]any{})
	as("task-2", "browser_open", open("two"))
	as("task-2", "browser_snapshot", map[string]any{})
	for _, tc := range []struct{ agent, page, session string }{{"task-1", "/one", "sess-1"}, {"task-2", "/two", "sess-2"}, {"task-1", "/one", "sess-1"}} {
		out := as(tc.agent, "browser_click", map[string]any{"ref": "e3"})
		if out.IsError || !strings.Contains(out.Content, tc.page) {
			t.Errorf("%s is told %q, want its page %s", tc.agent, out.Content, tc.page)
		}
		h.cdp.mu.Lock()
		at := ""
		for _, call := range h.cdp.calls {
			if call.Method == "Input.dispatchMouseEvent" {
				at = call.SessionID
			}
		}
		h.cdp.mu.Unlock()
		if at != tc.session {
			t.Errorf("the click of %s went to %s, want %s", tc.agent, at, tc.session)
		}
	}
	// A second page of the same agent takes the place of its first, as it did.
	as("task-1", "browser_open", open("three"))
	if tabs := h.cdp.countCalls("Target.createTarget"); tabs != 2 {
		t.Errorf("%d tabs, want one for each agent", tabs)
	}
	// One that has opened nothing sees what was opened for it.
	if out := as("main", "browser_snapshot", map[string]any{}); out.IsError || !strings.Contains(out.Content, "/three") {
		t.Errorf("the main agent sees %q, want the latest page", out.Content)
	}
}

func runAsAgent(t *testing.T, h *browserHarness, agentName, tool string, args map[string]any) tools.CallOutput {
	t.Helper()
	return runWithAgent(t, h, tools.AgentContext{Name: agentName, IsSubagent: agentName != "main"}, tool, args)
}

func runWithAgent(t *testing.T, h *browserHarness, ac tools.AgentContext, tool string, args map[string]any) tools.CallOutput {
	t.Helper()
	ctx := tools.WithAgentContext(t.Context(), ac)
	out, err := h.reg.Execute(ctx, tool, mustRawJSON(t, args))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func lastMouseSession(h *browserHarness) string {
	h.cdp.mu.Lock()
	defer h.cdp.mu.Unlock()
	at := ""
	for _, call := range h.cdp.calls {
		if call.Method == "Input.dispatchMouseEvent" {
			at = call.SessionID
		}
	}
	return at
}

// A viewer that snapshotted a page before another agent opened a new tab must keep
// clicking on the page it snapshotted, and never reuse refs after that page changes.
func TestSnapshotPinsAgentAndRefsToThatPage(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	open := func(page string) map[string]any { return map[string]any{"url": "https://approved.example/" + page} }

	runAsAgent(t, h, "task-1", "browser_open", open("one"))
	// main has opened nothing yet: it looks at task-1's page.
	if out := runAsAgent(t, h, "main", "browser_snapshot", map[string]any{}); out.IsError || !strings.Contains(out.Content, "/one") {
		t.Fatalf("main snapshot = %+v", out)
	}
	// task-2 opens its own tab and snapshots it (also getting e3).
	runAsAgent(t, h, "task-2", "browser_open", open("two"))
	runAsAgent(t, h, "task-2", "browser_snapshot", map[string]any{})

	// main's e3 must click on /one (sess-1), never on task-2's /two (sess-2).
	if out := runAsAgent(t, h, "main", "browser_click", map[string]any{"ref": "e3"}); out.IsError || !strings.Contains(out.Content, "/one") {
		t.Errorf("main click = %+v, want /one", out)
	}
	if got := lastMouseSession(h); got != "sess-1" {
		t.Errorf("main click went to %s, want sess-1", got)
	}

	// Once task-1 navigates tab 1 and takes a fresh snapshot, main's old e3 must not click the new page.
	runAsAgent(t, h, "task-1", "browser_open", open("other"))
	runAsAgent(t, h, "task-1", "browser_snapshot", map[string]any{})
	if out := runAsAgent(t, h, "main", "browser_click", map[string]any{"ref": "e3"}); !out.IsError || !strings.Contains(out.Content, "unknown element ref") {
		t.Errorf("main stale ref after task-1 navigated = %+v, want unknown element ref", out)
	}

	// If main opens its own page now, it must get a new tab instead of overwriting task-1's tab 1.
	if out := runAsAgent(t, h, "main", "browser_open", open("mine")); out.IsError || !strings.Contains(out.Content, "/mine") {
		t.Fatalf("main open = %+v", out)
	}
	if out := runAsAgent(t, h, "task-1", "browser_snapshot", map[string]any{}); out.IsError || !strings.Contains(out.Content, "/other") {
		t.Errorf("task-1 lost its page: %+v", out)
	}

	// An agent that has not taken a snapshot itself cannot click using another agent's refs.
	if out := runAsAgent(t, h, "unseen", "browser_click", map[string]any{"ref": "e3"}); !out.IsError || !strings.Contains(out.Content, "unknown element ref") {
		t.Errorf("agent without snapshot clicked another's ref: %+v", out)
	}

	// After a page navigates to a new document, refs from the old page are no longer valid.
	h.cdp.clickTriggersNav[103] = fakeFetchStep{URL: "https://approved.example/next"}
	if out := runAsAgent(t, h, "task-1", "browser_click", map[string]any{"ref": "e3"}); out.IsError || !strings.Contains(out.Content, "/next") {
		t.Fatalf("navigating click = %+v", out)
	}
	if out := runAsAgent(t, h, "task-1", "browser_click", map[string]any{"ref": "e3"}); !out.IsError || !strings.Contains(out.Content, "unknown element ref") {
		t.Errorf("stale ref after navigation = %+v, want unknown element ref", out)
	}
}

// Closing its own tab or naming another agent's tab number must never let an agent
// read, switch into, wipe refs of, or close a tab owned by another agent.
func TestAgentCannotTakeCloseOrFallOntoAnothersTab(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	open := func(page string) map[string]any { return map[string]any{"url": "https://approved.example/" + page} }

	runAsAgent(t, h, "task-1", "browser_open", open("one"))
	runAsAgent(t, h, "task-1", "browser_snapshot", map[string]any{})
	runAsAgent(t, h, "task-2", "browser_open", open("two"))

	// task-2 cannot switch to or close task-1's tab 1, nor list it.
	if out := runAsAgent(t, h, "task-2", "browser_act", act("tab", "", "")); out.IsError || strings.Contains(out.Content, "/one") {
		t.Errorf("task-2 tab list leaked task-1: %+v", out)
	}
	for _, action := range []string{"tab", "close_tab"} {
		if out := runAsAgent(t, h, "task-2", "browser_act", act(action, "", "1")); !out.IsError {
			t.Errorf("task-2 %s 1 succeeded: %+v", action, out)
		}
	}
	// task-1's refs are still intact on tab 1.
	if out := runAsAgent(t, h, "task-1", "browser_click", map[string]any{"ref": "e3"}); out.IsError || !strings.Contains(out.Content, "/one") {
		t.Errorf("task-1 click after task-2 tab attempts = %+v", out)
	}

	// A viewer (sub sent by task-1) cannot close the owner's tab either.
	viewer := tools.AgentContext{Name: "sub", Parent: "task-1", IsSubagent: true}
	if out := runWithAgent(t, h, viewer, "browser_snapshot", map[string]any{}); out.IsError || !strings.Contains(out.Content, "/one") {
		t.Fatalf("viewer snapshot = %+v, want /one", out)
	}
	if out := runWithAgent(t, h, viewer, "browser_act", act("close_tab", "", "")); !out.IsError || !strings.Contains(out.Content, "belongs to another agent") {
		t.Errorf("viewer closed owner's tab: %+v", out)
	}

	// When task-2 closes its own tab 2, it must not fall onto task-1's tab 1.
	if out := runAsAgent(t, h, "task-2", "browser_act", act("close_tab", "", "")); out.IsError || strings.Contains(out.Content, "/one") {
		t.Fatalf("task-2 close_tab = %+v, must close cleanly without showing /one", out)
	}
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"browser_snapshot", map[string]any{}},
		{"browser_click", map[string]any{"ref": "e3"}},
		{"browser_act", act("tab", "", "")},
	} {
		if out := runAsAgent(t, h, "task-2", call.tool, call.args); !out.IsError || strings.Contains(out.Content, "/one") {
			t.Errorf("task-2 %s after closing its tab = %+v, want error without /one", call.tool, out)
		}
	}
	// task-2 can open a fresh tab of its own afterwards, while task-1 keeps tab 1.
	if out := runAsAgent(t, h, "task-2", "browser_open", open("again")); out.IsError || !strings.Contains(out.Content, "/again") {
		t.Fatalf("task-2 reopen = %+v", out)
	}
	if out := runAsAgent(t, h, "task-1", "browser_click", map[string]any{"ref": "e3"}); out.IsError || !strings.Contains(out.Content, "/one") {
		t.Errorf("task-1 click after task-2 closed and reopened = %+v", out)
	}
}

// One agent with several tabs skips other agents' tabs when closing one of its own.
func TestClosingOneOfSeveralTabsReturnsToOwnTab(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	open := func(page string) map[string]any { return map[string]any{"url": "https://approved.example/" + page} }

	runAsAgent(t, h, "main", "browser_open", open("m1"))
	runAsAgent(t, h, "task-1", "browser_open", open("t1"))
	runAsAgent(t, h, "task-1", "browser_snapshot", map[string]any{})
	runAsAgent(t, h, "main", "browser_open", openInNewTab("https://approved.example/m2"))

	if out := runAsAgent(t, h, "main", "browser_act", act("close_tab", "", "")); out.IsError || !strings.Contains(out.Content, "/m1") || strings.Contains(out.Content, "/t1") {
		t.Fatalf("main close_tab = %+v, want return to /m1 without /t1", out)
	}
	if out := runAsAgent(t, h, "task-1", "browser_click", map[string]any{"ref": "e3"}); out.IsError || !strings.Contains(out.Content, "/t1") {
		t.Errorf("task-1 click = %+v", out)
	}
}

// A blank tab left behind after a blocked navigation still belongs to its agent.
func TestBlankTabAfterBlockedNavStaysWithItsAgent(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	runAsAgent(t, h, "task-1", "browser_open", map[string]any{"url": "https://approved.example/one"})
	// Simulate a committed page URL that policy refuses, resetting task-1's tab to about:blank.
	h.cdp.mu.Lock()
	h.cdp.urls["sess-1"] = "https://unapproved.example/escaped"
	h.cdp.mu.Unlock()
	if out := runAsAgent(t, h, "task-1", "browser_snapshot", map[string]any{}); !out.IsError {
		t.Fatalf("expected blocked committed URL, got %+v", out)
	}
	// task-2 must open a new tab rather than hijacking task-1's blank tab 1.
	if out := runAsAgent(t, h, "task-2", "browser_open", map[string]any{"url": "https://approved.example/two"}); out.IsError || !strings.Contains(out.Content, "/two") {
		t.Fatalf("task-2 open = %+v", out)
	}
	if tabs := h.cdp.countCalls("Target.createTarget"); tabs != 2 {
		t.Errorf("%d tabs created, want 2 (task-2 must not take task-1's blank tab)", tabs)
	}
	if out := runAsAgent(t, h, "task-1", "browser_open", map[string]any{"url": "https://approved.example/back"}); out.IsError || !strings.Contains(out.Content, "/back") {
		t.Fatalf("task-1 reopen = %+v", out)
	}
	if out := runAsAgent(t, h, "task-2", "browser_snapshot", map[string]any{}); out.IsError || !strings.Contains(out.Content, "/two") {
		t.Errorf("task-2 lost its page: %+v", out)
	}
}

// Replacing a hung tab keeps ownership even when the next load fails.
func TestHungTabReplacedBeforeFailedLoadStaysWithItsAgent(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	runAsAgent(t, h, "task-1", "browser_open", map[string]any{"url": "https://approved.example/one"})
	runAsAgent(t, h, "task-2", "browser_open", map[string]any{"url": "https://approved.example/two"})
	runAsAgent(t, h, "task-2", "browser_snapshot", map[string]any{})

	h.cdp.answer = func(method string, params map[string]any) map[string]any {
		if params["session"] == "sess-1" && params["expression"] == "1" {
			<-t.Context().Done()
		}
		if method == "Page.navigate" && params["session"] == "sess-3" {
			return map[string]any{"frameId": "frame-1", "errorText": "net::ERR_CONNECTION_REFUSED"}
		}
		return nil
	}
	if out := runAsAgent(t, h, "task-1", "browser_open", map[string]any{"url": "https://approved.example/fail"}); !out.IsError {
		t.Fatalf("expected failed load on replacement tab, got %+v", out)
	}
	// task-2 acts next, making tab 2 the front tab; task-1 must stay on its replacement tab (sess-3), never falling onto task-2's /two.
	if out := runAsAgent(t, h, "task-2", "browser_snapshot", map[string]any{}); out.IsError || !strings.Contains(out.Content, "/two") {
		t.Fatalf("task-2 snapshot = %+v", out)
	}
	if out := runAsAgent(t, h, "task-1", "browser_click", map[string]any{"ref": "e3"}); !out.IsError || !strings.Contains(out.Content, "unknown element ref") {
		t.Errorf("task-1 clicked using task-2's ref: %+v", out)
	}
	if out := runAsAgent(t, h, "task-1", "browser_snapshot", map[string]any{}); strings.Contains(out.Content, "/two") || !strings.Contains(out.Content, "about:blank") {
		t.Errorf("task-1 fell onto task-2's tab: %+v", out)
	}
}

// When an agent's first browser_open fails, it has no tab and its next calls
// must not fall onto or pin to another agent's tab.
func TestFailedFirstOpenLeavesAgentWithoutATab(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(h *browserHarness) map[string]any
	}{
		{
			name: "navigate error",
			setup: func(h *browserHarness) map[string]any {
				h.cdp.answer = func(method string, params map[string]any) map[string]any {
					if method == "Page.navigate" && params["session"] == "sess-2" {
						return map[string]any{"frameId": "frame-1", "errorText": "net::ERR_CONNECTION_REFUSED"}
					}
					return nil
				}
				return map[string]any{"url": "https://approved.example/fail"}
			},
		},
		{
			name: "chrome error page",
			setup: func(h *browserHarness) map[string]any {
				h.cdp.answer = func(method string, params map[string]any) map[string]any {
					if method == "Page.getFrameTree" && params["session"] == "sess-2" {
						return map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "frame-1", "url": "chrome-error://chromewebdata/"}}}
					}
					return nil
				}
				return map[string]any{"url": "https://approved.example/broken"}
			},
		},
		{
			name: "blocked domain",
			setup: func(*browserHarness) map[string]any {
				return map[string]any{"url": "https://unapproved.example/"}
			},
		},
		{
			name: "denied scheme",
			setup: func(*browserHarness) map[string]any {
				return map[string]any{"url": "file:///etc/passwd"}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkFailedFirstOpen(t, tc.setup)
		})
	}
}

func checkFailedFirstOpen(t *testing.T, setup func(*browserHarness) map[string]any) {
	t.Helper()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	runAsAgent(t, h, "task-1", "browser_open", map[string]any{"url": "https://approved.example/one"})
	h.cdp.emitEvent("sess-1", "Runtime.consoleAPICalled", map[string]any{
		"type": "log", "args": []map[string]any{{"value": "secret-of-task-1"}},
	})
	h.cdp.emitEvent("sess-1", "Network.requestWillBeSent", map[string]any{
		"requestId": "req-t1", "timestamp": 1.0, "type": "XHR",
		"request": map[string]any{"method": "GET", "url": "https://approved.example/private-api"},
	})
	runAsAgent(t, h, "task-1", "browser_snapshot", map[string]any{})

	if out := runAsAgent(t, h, "task-2", "browser_open", setup(h)); !out.IsError {
		t.Fatalf("expected failed first browser_open, got %+v", out)
	}
	// Console and request listing must neither leak task-1 nor pin task-2 to tab 1.
	if out := runAsAgent(t, h, "task-2", "browser_console", map[string]any{}); strings.Contains(out.Content, "secret-of-task-1") {
		t.Errorf("task-2 console leaked task-1: %+v", out)
	}
	if out := runAsAgent(t, h, "task-2", "browser_console", map[string]any{"request": "list"}); strings.Contains(out.Content, "private-api") {
		t.Errorf("task-2 request list leaked task-1: %+v", out)
	}
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"browser_snapshot", map[string]any{}},
		{"browser_click", map[string]any{"ref": "e3"}},
		{"browser_act", act("tab", "", "")},
	} {
		if out := runAsAgent(t, h, "task-2", call.tool, call.args); !out.IsError || strings.Contains(out.Content, "/one") {
			t.Errorf("task-2 %s after failed first open = %+v, want error without /one", call.tool, out)
		}
	}
	// A subsequent valid browser_open still gives task-2 its own tab without disturbing task-1.
	h.cdp.answer = nil
	if out := runAsAgent(t, h, "task-2", "browser_open", map[string]any{"url": "https://approved.example/two"}); out.IsError || !strings.Contains(out.Content, "/two") {
		t.Fatalf("task-2 second open = %+v", out)
	}
	if out := runAsAgent(t, h, "task-1", "browser_click", map[string]any{"ref": "e3"}); out.IsError || !strings.Contains(out.Content, "/one") {
		t.Errorf("task-1 lost its tab or refs: %+v", out)
	}
}

// A sub-agent inspecting its sender's page must see the sender's tab rather
// than whichever sister acted last, and must not land on a sister's tab when
// its sender has none.
func TestSubagentSeesSendersTabNotSisters(t *testing.T) {
	t.Parallel()
	t.Run("sender has tab while sister acts in between", func(t *testing.T) {
		t.Parallel()
		h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
		runAsAgent(t, h, "main", "browser_open", map[string]any{"url": "https://approved.example/main"})
		runAsAgent(t, h, "sub-b", "browser_open", map[string]any{"url": "https://approved.example/sister"})
		runAsAgent(t, h, "sub-b", "browser_snapshot", map[string]any{})

		// sub-a was sent by main; sub-b acted last, but sub-a must get main's /main.
		out := runAsAgent(t, h, "sub-a", "browser_snapshot", map[string]any{})
		if out.IsError || !strings.Contains(out.Content, "/main") || strings.Contains(out.Content, "/sister") {
			t.Fatalf("sub-a snapshot = %+v, want main's /main", out)
		}
		if click := runAsAgent(t, h, "sub-a", "browser_click", map[string]any{"ref": "e3"}); click.IsError || !strings.Contains(click.Content, "/main") {
			t.Errorf("sub-a click = %+v, want /main", click)
		}
		if got := lastMouseSession(h); got != "sess-1" {
			t.Errorf("sub-a clicked %s, want sess-1", got)
		}
	})

	t.Run("sender has no tab while sister opened one", func(t *testing.T) {
		t.Parallel()
		h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
		runAsAgent(t, h, "sub-b", "browser_open", map[string]any{"url": "https://approved.example/sister"})
		if out := runAsAgent(t, h, "sub-a", "browser_snapshot", map[string]any{}); !out.IsError || strings.Contains(out.Content, "/sister") {
			t.Errorf("sub-a snapshot without sender tab = %+v, want error without /sister", out)
		}
	})

	t.Run("sub-agent follows non-main sender via BindSubagentScope", func(t *testing.T) {
		t.Parallel()
		h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
		runAsAgent(t, h, "main", "browser_open", map[string]any{"url": "https://approved.example/main"})
		runAsAgent(t, h, "task-1", "browser_open", map[string]any{"url": "https://approved.example/t1"})
		runAsAgent(t, h, "task-2", "browser_open", map[string]any{"url": "https://approved.example/t2"})

		parentCtx := tools.WithAgentContext(t.Context(), tools.AgentContext{Name: "task-1", IsSubagent: true})
		childCtx := tools.BindSubagentScope(parentCtx, agent.SubagentScope{Name: "child-1", IsSubagent: true})
		out, err := h.reg.Execute(childCtx, "browser_snapshot", mustRawJSON(t, map[string]any{}))
		if err != nil || out.IsError || !strings.Contains(out.Content, "/t1") {
			t.Fatalf("child-1 snapshot = (%+v, %v), want task-1's /t1", out, err)
		}
	})
}

// browser_close by a sub-agent closes only its own tabs while other agents
// still hold tabs, and shuts down the browser once nobody has a tab left.
func TestBrowserCloseScopesToSubagentTabs(t *testing.T) {
	t.Parallel()
	h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
	open := func(page string) map[string]any { return map[string]any{"url": "https://approved.example/" + page} }

	runAsAgent(t, h, "task-1", "browser_open", open("one"))
	runAsAgent(t, h, "task-1", "browser_snapshot", map[string]any{})
	runAsAgent(t, h, "task-2", "browser_open", open("two"))
	runAsAgent(t, h, "task-2", "browser_open", openInNewTab("https://approved.example/two-b"))

	// A viewer with no tabs of its own detaches without closing task-1's tab or Chrome.
	viewer := tools.AgentContext{Name: "viewer", Parent: "task-1", IsSubagent: true}
	if out := runWithAgent(t, h, viewer, "browser_snapshot", map[string]any{}); out.IsError || !strings.Contains(out.Content, "/one") {
		t.Fatalf("viewer snapshot = %+v", out)
	}
	if out := runWithAgent(t, h, viewer, "browser_close", map[string]any{}); out.IsError {
		t.Fatalf("viewer browser_close = %+v", out)
	}
	if !h.mgr.Running() || len(h.cdp.closedTargets()) != 0 {
		t.Fatalf("viewer browser_close killed browser or tabs: running=%v closed=%v", h.mgr.Running(), h.cdp.closedTargets())
	}
	if out := runWithAgent(t, h, viewer, "browser_snapshot", map[string]any{}); !out.IsError {
		t.Errorf("viewer still on tab after browser_close: %+v", out)
	}

	// task-2 closes only its own two tabs; Chrome and task-1's tab stay alive.
	if out := runAsAgent(t, h, "task-2", "browser_close", map[string]any{}); out.IsError || !strings.Contains(out.Content, "Closed 2 tabs") {
		t.Fatalf("task-2 browser_close = %+v", out)
	}
	if !h.mgr.Running() {
		t.Fatal("task-2 browser_close shut down Chrome while task-1 still holds a tab")
	}
	if got := h.cdp.closedTargets(); !slices.Equal(got, []string{"page-2", "page-3"}) {
		t.Errorf("closed targets = %v, want [page-2 page-3]", got)
	}
	if out := runAsAgent(t, h, "task-2", "browser_snapshot", map[string]any{}); !out.IsError {
		t.Errorf("task-2 still has a tab after browser_close: %+v", out)
	}
	if out := runAsAgent(t, h, "task-1", "browser_click", map[string]any{"ref": "e3"}); out.IsError || !strings.Contains(out.Content, "/one") {
		t.Fatalf("task-1 lost its tab after task-2 browser_close: %+v", out)
	}

	// Once the last owner closes, the browser shuts down completely.
	if out := runAsAgent(t, h, "task-1", "browser_close", map[string]any{}); out.IsError {
		t.Fatalf("task-1 browser_close = %+v", out)
	}
	if h.mgr.Running() {
		t.Fatal("browser stayed running after the last tab owner closed")
	}
}

// The main agent and session teardown may shut down the whole browser even
// when sub-agents left tabs open.
func TestMainAndSessionEndCloseWholeBrowser(t *testing.T) {
	t.Parallel()
	t.Run("main browser_close ends leftover subagent tabs", func(t *testing.T) {
		t.Parallel()
		h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
		runAsAgent(t, h, "task-1", "browser_open", map[string]any{"url": "https://approved.example/one"})
		runAsAgent(t, h, "task-2", "browser_open", map[string]any{"url": "https://approved.example/two"})
		if out := runAsAgent(t, h, "main", "browser_close", map[string]any{}); out.IsError {
			t.Fatalf("main browser_close = %+v", out)
		}
		if h.mgr.Running() {
			t.Fatal("browser still running after main browser_close")
		}
	})

	t.Run("Manager.Close ends browser at session end", func(t *testing.T) {
		t.Parallel()
		h := newBrowserHarness(t, []string{"approved.example"}, nil, false, nil)
		runAsAgent(t, h, "task-1", "browser_open", map[string]any{"url": "https://approved.example/one"})
		runAsAgent(t, h, "task-2", "browser_open", map[string]any{"url": "https://approved.example/two"})
		if err := h.mgr.Close(); err != nil {
			t.Fatalf("Manager.Close: %v", err)
		}
		if h.mgr.Running() {
			t.Fatal("browser still running after Manager.Close")
		}
	})
}
