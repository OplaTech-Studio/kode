package tools_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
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
		s := tools.NewSelection(config.ToolsConfig{Packs: tc.packs}, nil, nil)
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
		o.Selection = tools.NewSelection(config.ToolsConfig{}, nil, nil)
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

func TestSummaryNamesDeferredPacks(t *testing.T) {
	t.Parallel()

	s := tools.NewSelection(config.ToolsConfig{Packs: []string{"web"}, Deferred: []string{"mcp", "browser"}}, nil, nil)
	want := "core, web, browser; off: debug, artifacts (tools.packs in ~/.kode/config.yaml); found with tool_search: mcp, browser"
	if got := s.Summary(); got != want {
		t.Errorf("summary %q, want %q", got, want)
	}
}

func TestToolFlagsNarrowTheSelection(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, allowed, disallowed string
		offered, not              []string
		summary                   string
	}{
		{
			name: "allowed names replace the packs", allowed: "read_file, grep browser",
			offered: []string{"read_file", "grep", "browser_open"},
			not:     []string{"bash", "web_fetch", "task", "mcp__git__log"},
			summary: "only read_file, grep, browser (command line)",
		},
		{
			name: "disallowed beats allowed", allowed: "core,mcp", disallowed: "bash*,mcp__git",
			offered: []string{"read_file", "mcp__github__log"},
			not:     []string{"bash", "bash_output", "bash_kill", "mcp__git__log", "artifact_read"},
			summary: "only core, mcp without bash*, mcp__git (command line)",
		},
		{
			name: "disallowed alone keeps the packs", disallowed: "web_fetch",
			offered: []string{"web_search", "bash", "mcp__git__log"},
			not:     []string{"web_fetch", "browser_open"},
			summary: "core, web; off: browser, debug, artifacts (tools.packs in ~/.kode/config.yaml); without web_fetch (command line)",
		},
		{
			name: "one MCP tool", allowed: "mcp__git__log",
			offered: []string{"mcp__git__log"},
			not:     []string{"mcp__git__log2", "mcp__git__push", "read_file"},
			summary: "only mcp__git__log (command line)",
		},
		{
			name: "everything taken away", disallowed: "*",
			not:     []string{"read_file", "task", "mcp__git__log"},
			summary: "core, web; off: browser, debug, artifacts (tools.packs in ~/.kode/config.yaml); without * (command line)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parse := func(list string) []string {
				if list == "" {
					return nil
				}
				names, err := tools.ParseToolNames(list)
				if err != nil {
					t.Fatal(err)
				}
				return names
			}
			s := tools.NewSelection(config.ToolsConfig{Packs: []string{"web"}}, parse(tc.allowed), parse(tc.disallowed))
			for _, name := range tc.offered {
				if !s.Offers(name) {
					t.Errorf("%s is not offered", name)
				}
			}
			for _, name := range tc.not {
				if s.Offers(name) {
					t.Errorf("%s is offered", name)
				}
			}
			if got := s.Summary(); got != tc.summary {
				t.Errorf("summary %q, want %q", got, tc.summary)
			}
		})
	}
}

func TestParseToolNamesRejectsMisspellings(t *testing.T) {
	t.Parallel()

	for list, want := range map[string]string{
		"bsah":         `unknown tool or pack "bsah"`,
		"bash,raed*":   `unknown tool or pack "raed*"`,
		"Bash":         `unknown tool or pack "Bash"`,
		"bash(git *)":  `unknown tool or pack "bash(git"`,
		" , ":          "needs a tool or pack name",
		"":             "needs a tool or pack name",
		"tool_unknown": `unknown tool or pack "tool_unknown"`,
	} {
		if _, err := tools.ParseToolNames(list); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseToolNames(%q) = %v, want %q", list, err, want)
		}
	}
}

// Taking bash away from the model leaves the user's own ! commands alone.
func TestUserCommandsRunWithoutTheBashTool(t *testing.T) {
	t.Parallel()

	reg := newCoreTestRegistry(t, setupTestSuiteEnv(t, "default"), func(o *tools.CoreOptions) {
		o.Selection = tools.NewSelection(config.ToolsConfig{}, nil, []string{"bash*"})
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stdout: []byte("mine\n")}, nil
		}
	})
	if _, ok := reg.Get("bash"); ok {
		t.Fatal("bash is still offered")
	}
	out, err := reg.RunUserCommand(context.Background(), "echo mine")
	if err != nil || out.Stdout != "mine" {
		t.Errorf("the user's command = %+v, %v", out, err)
	}
}
