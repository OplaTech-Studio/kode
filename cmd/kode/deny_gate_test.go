package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// refusedCall is a call its tool refuses whatever the user would answer. as is
// who makes it: the main agent, the main agent in plan mode, or a sub-agent
// that only reads.
type refusedCall struct{ as, args string }

// refusedCalls holds, for every tool with rules of its own, calls they refuse.
var refusedCalls = map[string][]refusedCall{
	"ask_user": {{"explore", `{"questions":[]}`}},
	"artifact_write": {
		{"main", `{"name":"z.png","kind":"media","path":"secrets/hidden_zebra.go"}`},
		{"main", `{"name":"z.png","kind":"media","path":"link.go"}`},
	},
	"bash":               {{"main", `{"command":"forbidden now"}`}, {"plan", `{"command":"ls","run_in_background":true}`}},
	"bash_kill":          {{"explore", `{"id":"bg_1"}`}},
	"bash_output":        {{"explore", `{"id":"bg_1"}`}},
	"browser_act":        {{"plan", `{"action":"reload"}`}},
	"browser_click":      {{"plan", `{"ref":"e1"}`}},
	"browser_close":      {{"plan", `{}`}},
	"browser_console":    {{"plan", `{}`}},
	"browser_open":       {{"main", `{"url":"https://denied.example/"}`}, {"main", `{"url":"file:///etc/passwd"}`}, {"plan", `{"url":"https://a.example/"}`}},
	"browser_screenshot": {{"plan", `{}`}},
	"browser_snapshot":   {{"plan", `{}`}},
	"browser_type":       {{"plan", `{"ref":"e1","text":"x"}`}},
	"debug_attach":       {{"plan", `{"pid":1}`}},
	"debug_break":        {{"main", `{"file":"secrets/hidden_zebra.go","line":1}`}, {"main", `{"file":"link.go","line":1}`}, {"plan", `{"file":"main.go","line":1}`}},
	"debug_continue":     {{"plan", `{}`}},
	"debug_eval":         {{"plan", `{"expr":"x"}`}},
	"debug_stack":        {{"plan", `{}`}},
	"debug_start":        {{"main", `{"program":"secrets"}`}, {"main", `{"program":"./cmd/prod"}`}, {"plan", `{"program":"."}`}},
	"debug_step":         {{"plan", `{"kind":"over"}`}},
	"debug_stop":         {{"plan", `{}`}},
	"delete_file":        {{"main", `{"path":"secrets/hidden_zebra.go"}`}, {"plan", `{"path":"main.go"}`}},
	"edit_file":          {{"main", `{"path":"../x.go","old_text":"a","new_text":"b"}`}, {"plan", `{"path":"main.go","old_text":"a","new_text":"b"}`}},
	"glob":               {{"main", `{"pattern":"*","path":"secrets"}`}, {"main", `{"pattern":"*","path":".."}`}, {"main", `{"pattern":"*","path":"alias"}`}},
	"grep":               {{"main", `{"pattern":"zebra","path":"secrets"}`}, {"main", `{"pattern":"zebra","path":"link.go"}`}, {"main", `{"pattern":"package","path":"alias"}`}},
	"lsp_edit": {
		{"main", `{"action":"rename","path":"secrets/hidden_zebra.go","line":1,"column":1,"new_name":"x"}`},
		{"plan", `{"action":"rename","path":"main.go","line":1,"column":1,"new_name":"x"}`},
	},
	"lsp_query":       {{"main", `{"action":"diagnostics","path":"secrets/hidden_zebra.go"}`}, {"main", `{"action":"diagnostics","path":"link.go"}`}},
	"memory_upsert":   {{"plan", `{"subject":"a","predicate":"b","object":"c"}`}},
	"move_file":       {{"main", `{"path":"secrets/hidden_zebra.go","new_path":"a.go"}`}, {"plan", `{"path":"main.go","new_path":"b.go"}`}},
	"notebook_edit":   {{"main", `{"path":"../x.ipynb","action":"delete","cell":"1"}`}, {"plan", `{"path":"main.ipynb","action":"delete","cell":"1"}`}},
	"plan_submit":     {{"explore", `{"name":"p"}`}},
	"read_file":       {{"main", `{"path":"secrets/hidden_zebra.go"}`}, {"main", `{"path":"link.go"}`}},
	"read_outline":    {{"main", `{"path":"secrets"}`}, {"main", `{"path":"link.go"}`}},
	"semantic_search": {{"main", `{"query":"zebra","path":"secrets"}`}},
	"terminal_start":  {{"main", `{"command":"forbidden now"}`}, {"plan", `{"command":"vi"}`}},
	"terminal_type":   {{"explore", `{"id":"bg_1"}`}, {"main", `{"id":"bg_1","text":"x"}`}},
	"web_fetch":       {{"main", `{"url":"https://denied.example/x"}`}, {"main", `{"url":"https://me:pw@a.example/"}`}},
	"web_search":      {{"main", `{"query":"a denied provider"}`}},
	"write_file":      {{"main", `{"path":"../x.go","content":"x"}`}, {"plan", `{"path":"main.go","content":"x"}`}},
}

// nothingToRefuse says why a tool has no Deny.
var nothingToRefuse = map[string]string{
	"artifact_read":      "reads the artifacts kode keeps, which no rule covers",
	"memory_search":      "returns stored facts, which no rule covers",
	"skill":              "returns an installed skill, chosen by name",
	"todo_write":         "changes only the agent's own checklist",
	agent.ToolSearchName: "names tools",
	agent.UseToolName:    "the loop runs the call it wraps, which has rules of its own",
}

// No PreToolUse hook runs for a call that is refused anyway, whichever tool it
// is for. A new tool fails here until it has a refused call or a reason.
func TestNoHookRunsForARefusedCall(t *testing.T) {
	t.Parallel()
	var hookRuns atomic.Int32
	inst := deniedZebraAppWith(t, `
tools:
  packs: [web, browser, terminal, debug, artifacts]
web:
  search: {provider: searxng, url: "https://search.denied.example"}
permissions:
  default_mode: plan # without it a session nobody watches lacks the artifact tools
  deny_commands: ["forbidden", "dlv debug ./cmd/prod"]
  deny_paths: ["alias/"]
  deny_domains: ["denied.example", "search.denied.example"]
hooks:
  PreToolUse:
    - {matcher: ".*", command: ["spy"]}
`, func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
		hookRuns.Add(1)
		return procgroup.Result{}, nil
	})
	reg := inst.Tools
	// The rule names the link, and where it leads may be read.
	if err := os.Symlink("pkg", filepath.Join(inst.Workspace.WorktreeRoot, "alias")); err != nil {
		t.Fatal(err)
	}
	if out, err := reg.Execute(context.Background(), "todo_write", json.RawMessage(`{"items":[]}`)); err != nil || out.IsError || hookRuns.Swap(0) != 1 {
		t.Fatalf("the hook did not run for a permitted call: %+v, %v", out, err)
	}

	// The target may be what the hook builds.
	if _, err := reg.Execute(agentContextAs(t, inst, "main"), "debug_start", json.RawMessage(`{"program":"built-by-the-hook"}`)); err != nil || hookRuns.Swap(0) != 1 {
		t.Errorf("the hook did not run for a target that is not there yet: %v", err)
	}

	for _, spec := range reg.Specs() {
		tool, _ := reg.Get(spec.Name)
		_, denies := tool.(tools.Denier)
		if calls, reason := refusedCalls[spec.Name], nothingToRefuse[spec.Name]; denies != (len(calls) > 0) || denies == (reason != "") {
			t.Errorf("%s: Deny: %v, %d refused calls, reason for none %q; want a Deny with a call, or a reason", spec.Name, denies, len(calls), reason)
		}
	}
	for name, calls := range refusedCalls {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("%s is no tool of this session", name)
		}
		for _, call := range calls {
			out, err := reg.Execute(agentContextAs(t, inst, call.as), name, json.RawMessage(call.args))
			if ran := hookRuns.Swap(0); err != nil || !out.IsError || ran != 0 {
				t.Errorf("%s %s as %s: %d hooks ran, want a refusal and none: %+v, %v", name, call.args, call.as, ran, out, err)
			}
		}
	}
}

func agentContextAs(t *testing.T, inst *app, who string) context.Context {
	t.Helper()
	mode := agent.ModeDefault
	if who == "plan" {
		mode = agent.ModePlan
	}
	if err := inst.Authorizer.SetMode(mode); err != nil {
		t.Fatal(err)
	}
	ac := tools.AgentContext{Name: who, Authorizer: inst.Authorizer, ReadTracker: inst.ReadTracker}
	if who == "explore" {
		ac.IsSubagent, ac.Authorizer = true, inst.Authorizer.NarrowChild(true, nil)
	}
	return tools.WithAgentContext(context.Background(), ac)
}
