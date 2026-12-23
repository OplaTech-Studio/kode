package tools_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestSelectionOffersThePacksThatAreOn(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		packs        []string
		offered, not []string
		summary      string
	}{
		{
			packs:   nil,
			offered: []string{"read_file", "bash", "task", "mcp__github__create_issue"},
			not:     []string{"web_fetch", "browser_open", "debug_start", "artifact_read"},
			summary: "core; off: web, browser, debug, artifacts (tools.packs in ~/.kode/config.yaml)",
		},
		{
			packs:   []string{"debug", "web"},
			offered: []string{"web_search", "debug_eval", "grep"},
			not:     []string{"browser_close", "plan_submit"},
			summary: "core, web, debug; off: browser, artifacts (tools.packs in ~/.kode/config.yaml)",
		},
		{
			packs:   []string{"core", "web", "browser", "debug", "artifacts"},
			offered: []string{"browser_type", "debug_stop", "artifact_write", "web_fetch"},
			summary: "core, web, browser, debug, artifacts",
		},
	} {
		s := tools.NewSelection(config.ToolsConfig{Packs: tc.packs})
		for _, name := range tc.offered {
			if !s.Offers(name) {
				t.Errorf("packs %v: %s is not offered", tc.packs, name)
			}
		}
		for _, name := range tc.not {
			if s.Offers(name) {
				t.Errorf("packs %v: %s is offered", tc.packs, name)
			}
		}
		if got := s.Summary(); got != tc.summary {
			t.Errorf("packs %v: summary %q, want %q", tc.packs, got, tc.summary)
		}
	}
}

// Calling a tool of a pack that is off is an unknown tool, also for a model
// that remembers the name from an earlier session.
func TestToolsOfAnOffPackCannotRun(t *testing.T) {
	t.Parallel()

	env := setupTestSuiteEnv(t, "auto")
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Selection = tools.NewSelection(config.ToolsConfig{})
	})
	for _, spec := range reg.Specs() {
		if spec.Name == "web_fetch" {
			t.Error("web_fetch is offered with the web pack off")
		}
	}
	out, err := reg.Execute(context.Background(), "web_fetch", json.RawMessage(`{"url":"https://example.com"}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, `unknown tool "web_fetch"`) {
		t.Errorf("web_fetch ran with the web pack off: %+v, %v", out, err)
	}
}
