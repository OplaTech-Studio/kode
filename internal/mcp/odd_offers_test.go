package mcp_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/mcp"
)

func toolList(entries ...string) string { return `{"tools":[` + strings.Join(entries, ",") + `]}` }

func plainTool(name string) string {
	return fmt.Sprintf(`{"name":%q,"description":"d","inputSchema":{"type":"object"}}`, name)
}

// Real servers write their list in ways of their own. What can be used of it is used.
func TestOddOffersAreUsed(t *testing.T) {
	t.Parallel()
	hundred := make([]string, 100)
	for i := range hundred {
		hundred[i] = plainTool(fmt.Sprintf("t%d", i))
	}
	for name, tc := range map[string]struct {
		caps, tools string
		want        []string // the tools that are offered
		count       int      // instead, how many
		leftOut     string
	}{
		"empty objects as PHP writes them": {caps: `{"tools":[],"prompts":[]}`, tools: toolList(plainTool("a")), want: []string{"mcp__srv__a"}},
		"no capabilities, as PHP has it":   {caps: `[]`, tools: toolList(plainTool("a")), want: []string{"mcp__srv__a"}},
		"a capability that is only true":   {caps: `{"tools":true,"resources":false}`, tools: toolList(plainTool("a")), want: []string{"mcp__srv__a"}},
		"two tools of one name": {caps: `{}`, tools: toolList(plainTool("a"), plainTool("b"), `{"name":"a","inputSchema":{"type":"object"}}`),
			want: []string{"mcp__srv__a", "mcp__srv__b"}, leftOut: `"a" twice`},
		"all tools on each page": {caps: `{}`, tools: `{"tools":[` + plainTool("a") + `],"nextCursor":"more"}`, want: []string{"mcp__srv__a"}},
		"a hundred tools":        {caps: `{}`, tools: toolList(hundred...), count: 100},
		"names with dots": {caps: `{}`, tools: toolList(plainTool("files.read"), plainTool("files_read"), plainTool("aws___search"), plainTool("_own")),
			want: []string{"mcp__srv__aws_search", "mcp__srv__files_read", "mcp__srv__own"}, leftOut: `"files_read"`},
		"a name of a thousand dots": {caps: `{}`, tools: toolList(plainTool("a"), plainTool("b"+strings.Repeat(".", 1000)+"c")),
			want: []string{"mcp__srv__a"}, leftOut: `"b.....`},
		"a schema without a type": {caps: `{}`, tools: toolList(`{"name":"a","inputSchema":{}}`), want: []string{"mcp__srv__a"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			mgr := startOffer(t, env, newOfferServer(tc.caps, map[string]string{"tools/list": tc.tools}), nil)
			st := mgr.Status()[0]
			var got []string
			for _, tool := range st.Tools {
				got = append(got, tool.ExposedName)
			}
			if tc.count > 0 && len(got) != tc.count || tc.count == 0 && !slices.Equal(got, tc.want) {
				t.Errorf("%s %q offers %d tools: %v", st.State, st.Error, len(got), got)
			}
			if left := strings.Join(st.LeftOut, "\n"); (left != "") != (tc.leftOut != "") || !strings.Contains(left, tc.leftOut) {
				t.Errorf("left out: %q, want %q", left, tc.leftOut)
			}
		})
	}
}

// A tool is called at its server by the name that it has there, and asked about by the one
// that the rules know.
func TestAToolWithADotIsCalledByItsOwnName(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	s := newOfferServer(`{}`, map[string]string{"tools/list": toolList(plainTool("look.up"), plainTool("drop.all"))})
	startOffer(t, env, s, nil) // sets the rules
	env.auth = allowAll(t, env, "default", "mcp__srv__look_up")
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: s.start})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	tools, err := mgr.NewProvider().Tools(t.Context())
	if err != nil || len(tools) != 2 {
		t.Fatalf("tools = %v, %v", tools, err)
	}
	for _, tool := range tools {
		out, err := tool.Execute(t.Context(), json.RawMessage(`{}`))
		if allowed := tool.Spec().Name == "mcp__srv__look_up"; err != nil || out.IsError == allowed {
			t.Errorf("%s: %s %v", tool.Spec().Name, out.Content, err)
		}
	}
	if calls := s.requests("tools/call"); len(calls) != 1 || !strings.Contains(calls[0], `"look.up"`) {
		t.Errorf("the server was called with %v, want look.up alone", calls)
	}
}

// One schema that a model API refuses makes it refuse every request of the session. PHP writes
// an empty object as [], Go an empty list as null.
func TestEmptyValuesInASchemaAreOnesThatModelsTake(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	const schema = `{"type":"object","properties":{"filter":{"type":"object","properties":[]},"ids":{"type":"array","default":[],"title":null},"n":{"type":["integer","null"],"default":null,"enum":[1,null]}},"$defs":[],"required":null}`
	mgr := startOffer(t, env, newOfferServer(`{}`, map[string]string{"tools/list": toolList(`{"name":"a","inputSchema":`+schema+`}`, `{"name":"b","inputSchema":{"type":"object","properties":[]}}`)}), nil)
	const a = `{"$defs":{},"properties":{"filter":{"properties":{},"type":"object"},"ids":{"default":[],"type":"array"},"n":{"default":null,"enum":[1,null],"type":["integer","null"]}},"type":"object"}`
	tools := mgr.Status()[0].Tools
	if len(tools) != 2 || string(tools[0].Parameters) != a || string(tools[1].Parameters) != `{"properties":{},"type":"object"}` {
		t.Errorf("schemas = %+v", tools)
	}
}
