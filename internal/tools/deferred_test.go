package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// namedTool is a tool that only has a name, a description and a schema.
type namedTool struct{ name, desc, schema string }

func (n namedTool) Spec() llm.ToolSpec {
	schema := n.schema
	if schema == "" {
		schema = `{"type":"object"}`
	}
	return llm.ToolSpec{Name: n.name, Description: n.desc, Parameters: json.RawMessage(schema)}
}

func (n namedTool) Risk(args json.RawMessage) (tools.RiskLevel, string) {
	return tools.RiskExecShell, n.name + string(args)
}

func (n namedTool) Execute(context.Context, json.RawMessage) (tools.CallOutput, error) {
	return tools.CallOutput{Content: "ran " + n.name}, nil
}

// deferringRegistry has the core tools plus list, with the packs deferred.
func deferringRegistry(t *testing.T, list []tools.Tool, deferred ...string) *tools.Registry {
	t.Helper()
	reg := newCoreTestRegistry(t, setupTestSuiteEnv(t, "auto"), func(o *tools.CoreOptions) {
		o.Selection = tools.NewSelection(config.ToolsConfig{Deferred: deferred}, nil, nil)
	})
	for _, tl := range list {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func specNames(specs []llm.ToolSpec) []string {
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.Name
	}
	return names
}

func TestDeferredToolsLeaveTheRequest(t *testing.T) {
	t.Parallel()

	mcpTool, browserTool := namedTool{name: "mcp__git__log"}, namedTool{name: "browser_open"}
	for _, tc := range []struct {
		name          string
		list          []tools.Tool
		deferred      []string
		offered, left []string
		finder        bool
	}{
		{"nothing is deferred by default", []tools.Tool{mcpTool}, nil, []string{"mcp__git__log"}, nil, false},
		{"mcp", []tools.Tool{mcpTool}, []string{"mcp"}, nil, []string{"mcp__git__log", "notebook_edit"}, true},
		{"a deferred pack is on without being listed", []tools.Tool{browserTool}, []string{"browser"}, nil, []string{"browser_open", "notebook_edit"}, true},
		{"what few sessions need goes with the others", nil, []string{"mcp", "browser"}, nil, []string{"notebook_edit"}, true},
		{"and is offered where nothing is looked up", nil, []string{}, []string{"notebook_edit"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := deferringRegistry(t, tc.list, tc.deferred...)
			offered, left := specNames(reg.Specs()), specNames(reg.DeferredSpecs())
			for _, name := range tc.offered {
				if !slices.Contains(offered, name) {
					t.Errorf("%s is not offered: %v", name, offered)
				}
			}
			if !slices.Equal(left, tc.left) && len(left)+len(tc.left) > 0 {
				t.Errorf("deferred %v, want %v", left, tc.left)
			}
			for _, name := range []string{"tool_search", "use_tool"} {
				if slices.Contains(offered, name) != tc.finder {
					t.Errorf("%s offered = %v, want %v", name, !tc.finder, tc.finder)
				}
			}
			if !slices.IsSorted(offered) {
				t.Errorf("tools are not sorted: %v", offered)
			}
		})
	}
}

// Servers with many tools do not fill every request, and small ones cost no search.
func TestLargeServersAreDeferred(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		each     int
		deferred []string // nil when the configuration does not say
		want     int
	}{
		"small":                     {5 << 10, nil, 0},
		"large":                     {15 << 10, nil, 3},
		"large, but never deferred": {15 << 10, []string{}, 0},
		"large, another is chosen":  {15 << 10, []string{"browser"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var list []tools.Tool
			for _, tool := range []string{"mcp__a__one", "mcp__a__two", "mcp__b__three"} {
				list = append(list, namedTool{name: tool, desc: strings.Repeat("x", tc.each)})
			}
			reg := deferringRegistry(t, list, tc.deferred...)
			left := specNames(reg.DeferredSpecs())
			if servers := slices.DeleteFunc(slices.Clone(left), func(name string) bool { return !strings.HasPrefix(name, "mcp__") }); len(servers) != tc.want {
				t.Errorf("deferred %v", left)
			}
			if offered := specNames(reg.Specs()); slices.Contains(offered, "mcp__a__one") != (tc.want == 0) || slices.Contains(offered, "tool_search") != (len(left) > 0) || !slices.Contains(offered, "read_file") {
				t.Errorf("offered %v", offered)
			}
		})
	}
}

// OpenAI refuses a request with more than 128 tools, however small they are.
func TestManySmallToolsAreDeferred(t *testing.T) {
	t.Parallel()
	for count, direct := range map[int]bool{80: true, 120: false} {
		var list []tools.Tool
		for i := range count {
			list = append(list, namedTool{name: fmt.Sprintf("mcp__a__t%d", i), desc: "x"})
		}
		reg := deferringRegistry(t, list)
		if offered := specNames(reg.Specs()); slices.Contains(offered, "mcp__a__t1") != direct || len(offered) > 128 {
			t.Errorf("of %d tools %d are in each request", count, len(offered))
		}
	}
}

func search(t *testing.T, reg *tools.Registry, query string) string {
	t.Helper()
	args, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		t.Fatal(err)
	}
	out, err := reg.Execute(context.Background(), "tool_search", args)
	if err != nil || out.IsError {
		t.Fatalf("tool_search %q: %+v, %v", query, out, err)
	}
	return out.Content
}

func TestToolSearchFindsTools(t *testing.T) {
	t.Parallel()

	list := []tools.Tool{
		namedTool{name: "mcp__github__create_issue", desc: "Open a new issue in a repository.", schema: `{"type":"object","properties":{"title":{"type":"string"}}}`},
		namedTool{name: "mcp__github__list_commits", desc: "List commits of a branch."},
		namedTool{name: "mcp__files__stat", desc: "Size and times of a file; not an issue."},
		namedTool{name: "browser_open", desc: "Open a page."},
	}
	for i := range 80 {
		list = append(list, namedTool{name: fmt.Sprintf("mcp__wide__thing_%02d", i), desc: "Does a thing."})
	}
	reg := deferringRegistry(t, list, "mcp", "browser")

	for _, tc := range []struct {
		name, query string
		first       string   // the first schema line is this tool's
		has, hasNot []string // anywhere in the answer
	}{
		{"by purpose, name before description", "create issues", "mcp__github__create_issue", []string{`"title"`, "mcp__files__stat"}, []string{"browser_open"}},
		{"by exact names, in any case", "MCP__files__stat, browser_open", "browser_open", []string{"mcp__files__stat"}, nil},
		{"by server, the rest by name only", "wide", "mcp__wide__thing_00", []string{"Also matching", "mcp__wide__thing_40", "and 15 more"}, []string{"mcp__wide__thing_70"}},
		{"nothing matches", "kubernetes", "", []string{`No tool matches "kubernetes"`, "browser_open"}, []string{`"parameters"`}},
		{"no words", " ,.", "", []string{"No tool matches"}, []string{`"parameters"`}},
		{"every MCP tool starts with mcp", "mcp", "", []string{"No tool matches"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := search(t, reg, tc.query)
			if tc.first != "" {
				lines := strings.Split(got, "\n")
				var spec llm.ToolSpec
				if err := json.Unmarshal([]byte(lines[1]), &spec); err != nil || spec.Name != tc.first {
					t.Errorf("first result %q (%v), want %s", lines[1], err, tc.first)
				}
			}
			for _, want := range tc.has {
				if !strings.Contains(got, want) {
					t.Errorf("no %q in:\n%s", want, got)
				}
			}
			for _, not := range tc.hasNot {
				if strings.Contains(got, not) {
					t.Errorf("%q is in:\n%s", not, got)
				}
			}
		})
	}
}

// A result over the output limit would be cut in the middle of a schema, so a
// search shows fewer schemas instead and names the others.
func TestToolSearchNeverCutsASchema(t *testing.T) {
	t.Parallel()

	var list []tools.Tool
	for i := range 5 {
		list = append(list, namedTool{
			name:   fmt.Sprintf("mcp__big__tool_%d", i),
			schema: `{"type":"object","description":"` + strings.Repeat("x", 15<<10) + `"}`,
		})
	}
	got := search(t, deferringRegistry(t, list, "mcp"), "big")
	schemas := 0
	for line := range strings.Lines(got) {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		schemas++
		if !json.Valid([]byte(line)) {
			t.Errorf("schema %d is not whole JSON", schemas)
		}
	}
	if schemas != 1 || !strings.Contains(got, "mcp__big__tool_4") || strings.Contains(got, "truncated") {
		t.Errorf("%d schemas shown, want 1 and the other names; the answer ends in %q", schemas, got[len(got)-200:])
	}
}

// What use_tool would run decides its risk and label, as in a resumed
// transcript; the call itself only reaches the tool when it cannot be run.
func TestUseToolIsJudgedByItsTarget(t *testing.T) {
	t.Parallel()

	reg := deferringRegistry(t, []tools.Tool{namedTool{name: "mcp__git__log"}}, "mcp")
	for args, want := range map[string]struct {
		risk  tools.RiskLevel
		label string
	}{
		`{"name":"mcp__git__log","arguments":{"n":1}}`:             {tools.RiskExecShell, `mcp__git__log{"n":1}`},
		`{"name":"read_file","arguments":{"path":"a.go"}}`:         {tools.RiskReadOnly, "a.go"},
		`{"name":"use_tool","arguments":{"name":"mcp__git__log"}}`: {tools.RiskExecShell, "use_tool"},
		`{"name":"no_such_tool"}`:                                  {tools.RiskExecShell, "no_such_tool"},
		`{`:                                                        {tools.RiskExecShell, "use_tool"},
	} {
		if risk, label := reg.Risk("use_tool", json.RawMessage(args)); risk != want.risk || !strings.Contains(label, want.label) {
			t.Errorf("Risk(%s) = %v, %q, want %v, %q", args, risk, label, want.risk, want.label)
		}
	}
	for args, want := range map[string]string{
		`{"name":"read_file","arguments":{}}`: `"read_file" is offered directly`,
		`{"arguments":{}}`:                    "name is required",
	} {
		out, err := reg.Execute(context.Background(), "use_tool", json.RawMessage(args))
		if err != nil || !out.IsError || !strings.Contains(out.Content, want) {
			t.Errorf("use_tool %s = %+v, %v, want %q", args, out, err, want)
		}
	}
}

// A resumed history can be full of use_tool calls that this session has no use
// for; telling the model to call the target directly would only fail again.
func TestFindersAreUnknownWhileNothingIsDeferred(t *testing.T) {
	t.Parallel()

	for who, reg := range map[string]*tools.Registry{
		"nothing is to be looked up": deferringRegistry(t, nil),
		"the servers have no tools": newCoreTestRegistry(t, setupTestSuiteEnv(t, "auto"), func(o *tools.CoreOptions) {
			o.Selection = tools.NewSelection(config.ToolsConfig{Deferred: []string{"mcp"}}, nil, []string{"core"})
		}),
	} {
		for name, args := range map[string]string{"use_tool": `{"name":"browser_open","arguments":{}}`, "tool_search": `{"query":"browser"}`} {
			out, err := reg.Execute(context.Background(), name, json.RawMessage(args))
			if err != nil || !out.IsError || out.Content != fmt.Sprintf("unknown tool %q", name) {
				t.Errorf("%s, %s: %+v, %v", who, name, out, err)
			}
		}
	}
}
