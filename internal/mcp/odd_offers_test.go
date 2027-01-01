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
		"a hundred tools": {caps: `{}`, tools: toolList(hundred...), count: 100},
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
