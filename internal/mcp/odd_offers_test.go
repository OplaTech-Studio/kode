package mcp_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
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
		"a hundred tools":                  {caps: `{}`, tools: toolList(hundred...), count: 100},
		"a schema without a type":          {caps: `{}`, tools: toolList(`{"name":"a","inputSchema":{}}`), want: []string{"mcp__srv__a"}},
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
