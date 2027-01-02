package browser_test

import (
	"strings"
	"testing"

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
