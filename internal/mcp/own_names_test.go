package mcp_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// oddNames are tools with names that are others in kode. The last is left out, as kode has
// one of its name already.
var oddNames = toolList(plainTool("files.read"), plainTool("files.delete"), plainTool("admin__wipe"), plainTool("_own"), plainTool("twin_a"), plainTool("twin.a"))

// oddRegistry has the tools of oddNames, with the rules and the hooks of cfg.
func oddRegistry(t *testing.T, env *redTeamEnv, selection *tools.Selection, run tools.CommandRunner) *tools.Registry {
	t.Helper()
	s := newOfferServer(`{}`, map[string]string{"tools/list": oddNames})
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake"}}
	env.auth = allowAll(t, env, "default", env.cfg.Permissions.AllowMCPTools...)
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: s.start})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth, Approver: &hookConfirmApprover{}, Selection: selection, Runner: run,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(t.Context(), mgr.NewProvider()); err != nil {
		t.Fatal(err)
	}
	return reg
}

const oddPrefix = "mcp__srv__"

var oddTools = []string{"admin_wipe", "files_delete", "files_read", "own", "twin_a"}

// oddRuns returns the tools that run with these rules, and the words about the others.
func oddRuns(t *testing.T, allow, deny []string) (ran []string, why string) {
	t.Helper()
	env := newRedTeamEnv(t, "default")
	env.cfg.Permissions.AllowMCPTools, env.cfg.Permissions.DenyMCPTools = allow, deny
	reg := oddRegistry(t, env, nil, nil)
	for _, tool := range oddTools {
		out, err := reg.Execute(t.Context(), oddPrefix+tool, json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if !out.IsError {
			ran = append(ran, tool)
		} else {
			why += out.Content + "\n"
		}
	}
	return ran, why
}

// oddOffered returns the tools that a session with these flags has, and the idle entries.
func oddOffered(t *testing.T, allowed, disallowed []string) (names, unmatched []string) {
	t.Helper()
	reg := oddRegistry(t, newRedTeamEnv(t, "default"), tools.NewSelection(config.ToolsConfig{}, allowed, disallowed), nil)
	for _, tool := range oddTools {
		if _, ok := reg.Get(oddPrefix + tool); ok {
			names = append(names, tool)
		}
	}
	return names, reg.UnmatchedMCPEntries()
}

// A rule may give a tool the name that it has at its server. What is denied stays denied, in
// doubt together with another tool, and what is allowed is no other tool than the one written.
func TestRulesKnowAToolByItsOwnName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		rule           string
		denied, allows []string
	}{
		{"files_delete", []string{"files_delete"}, []string{"files_delete"}},
		{"files.delete", []string{"files_delete"}, []string{"files_delete"}},
		{"files.*", []string{"files_delete", "files_read"}, []string{"files_delete", "files_read"}},
		{"admin__wipe", []string{"admin_wipe"}, []string{"admin_wipe"}},
		{"admin__*", []string{"admin_wipe"}, []string{"admin_wipe"}},
		{"_*", []string{"own"}, []string{"own"}},
		{"twin.a", []string{"twin_a"}, nil},
		{"files__read", []string{"files_read"}, nil},
		{"admin", nil, nil}, // which is no server with a tool wipe
	} {
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			rule := oddPrefix + tc.rule
			others := slices.DeleteFunc(slices.Clone(oddTools), func(tool string) bool { return slices.Contains(tc.denied, tool) })
			if ran, _ := oddRuns(t, []string{oddPrefix + "*"}, []string{rule}); !slices.Equal(ran, others) {
				t.Errorf("denied: %q run, want %q", ran, others)
			}
			ran, why := oddRuns(t, []string{rule}, nil)
			if !slices.Equal(ran, tc.allows) {
				t.Errorf("allowed: %q run, want %q", ran, tc.allows)
			}
			if said := strings.Contains(why, `"`+rule+`" allows another tool`); said != (tc.allows == nil && tc.denied != nil) {
				t.Errorf("allowed, and the others are refused with %s", why)
			}

			if names, unmatched := oddOffered(t, nil, []string{rule}); !slices.Equal(names, others) || (len(unmatched) > 0) != (tc.denied == nil) {
				t.Errorf("--disallowed-tools leaves %q, want %q; unmatched %q", names, others, unmatched)
			}
			if names, unmatched := oddOffered(t, []string{rule}, nil); !slices.Equal(names, tc.allows) || (len(unmatched) > 0) != (tc.allows == nil) {
				t.Errorf("--allowed-tools offers %q, want %q; unmatched %q", names, tc.allows, unmatched)
			}
		})
	}
}

// Who brings a guard along has written the name that the server gives its tool.
func TestAHookKnowsAToolByItsOwnName(t *testing.T) {
	t.Parallel()
	for matcher, want := range map[string][]string{
		`^mcp__srv__files\.delete$`:  {"files_delete"},
		`^mcp__srv__files_delete$`:   {"files_delete"},
		`mcp__srv__admin__.*`:        {"admin_wipe"},
		`^mcp__srv___`:               {"own"},
		`^mcp__srv__files[._]+\w+`:   {"files_delete", "files_read"},
		`^mcp__other__files\.delete`: nil,
	} {
		env := newRedTeamEnv(t, "default")
		env.cfg.Permissions.AllowMCPTools = []string{oddPrefix + "*"}
		guard := []config.LifecycleHook{{Name: "guard", Matcher: matcher, Command: []string{"guard"}}}
		env.cfg.Hooks.PreToolUse, env.cfg.Hooks.PostToolUse = guard, guard
		var heard []string
		reg := oddRegistry(t, env, nil, func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			var in struct {
				Name string `json:"tool_name"`
			}
			err := json.Unmarshal(spec.Stdin, &in)
			heard = append(heard, strings.TrimPrefix(in.Name, oddPrefix))
			return procgroup.Result{}, err
		})
		for _, tool := range oddTools {
			if _, err := reg.Execute(t.Context(), oddPrefix+tool, json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
		}
		twice := slices.Sorted(slices.Values(slices.Repeat(want, 2))) // before and after the call
		if !slices.Equal(heard, twice) {
			t.Errorf("%s hears of %q, want %q", matcher, heard, twice)
		}
	}
}
