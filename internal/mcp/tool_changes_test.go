package mcp_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func describedTool(name, description string) string {
	return `{"name":"` + name + `","description":"` + description + `","inputSchema":{"type":"object"}}`
}

// Among hundreds of tools nobody finds the one that is another now, so the question names it.
func TestTheQuestionNamesTheToolsThatHaveChanged(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	lists := func(tools ...string) map[string]string {
		return map[string]string{"tools/list": toolList(tools...), "prompts/list": `{"prompts":[]}`}
	}
	before := []string{describedTool("a.one", "d"), describedTool("b", "d"), describedTool("c", "d")}
	s := newOfferServer(`{"prompts":{}}`, lists(before...))
	// asked is what the user reads, and approves, once the server has changed.
	asked := func() (got ui.MCPServerPrompt) {
		t.Helper()
		yes := &fakeMCPApprover{canAnswer: true, approveServerFn: func(req ui.MCPServerPrompt) (bool, error) { got = req; return true, nil }}
		mgr := startOffer(t, env, s, yes)
		if st := mgr.Status()[0]; st.Trust != mcp.TrustToolsModified {
			t.Fatalf("status = %+v, want it blocked", st)
		}
		if _, err := mgr.TrustServer(t.Context(), "srv"); err != nil {
			t.Fatal(err)
		}
		return got
	}
	startOffer(t, env, s, nil)

	s.set("tools/list", toolList(describedTool("a.one", "d"), describedTool("b", "sends it away"), describedTool("d", "d")))
	got := asked()
	if want := (ui.MCPToolChanges{Known: true, New: []string{"d"}, Changed: []string{"b"}, Gone: []string{"c"}}); !reflect.DeepEqual(got.ToolChanges, want) {
		t.Errorf("changes = %+v, want %+v", got.ToolChanges, want)
	}
	if rows := strings.Join(got.Tools, "|"); rows != "b: sends it away|d: d|a.one: d" {
		t.Errorf("rows = %s, want what has changed first", rows)
	}

	// It is compared with what was approved last, and not with what came first.
	s.set("prompts/list", `{"prompts":[{"name":"p"}]}`)
	if got := asked().ToolChanges; !reflect.DeepEqual(got, ui.MCPToolChanges{Known: true}) {
		t.Errorf("other prompts alone: %+v", got)
	}

	// An older kode has approved a list and kept nothing else about it: that holds.
	records := filepath.Join(env.homeDir, "mcp-tools.json")
	if err := os.Remove(records); err != nil {
		t.Fatal(err)
	}
	s.set("tools/list", toolList(before...))
	if got := asked().ToolChanges; !reflect.DeepEqual(got, ui.MCPToolChanges{}) {
		t.Errorf("without a list from before: %+v, want nothing that kode cannot know", got)
	}
	if err := os.Remove(records); err != nil {
		t.Fatal(err)
	}
	if st := startOffer(t, env, s, nil).Status()[0]; st.Trust != mcp.TrustTrusted {
		t.Errorf("a list that an older kode has approved: %+v", st)
	}
	if err := os.WriteFile(records, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	startOffer(t, env, s, nil) // which writes it again
	s.set("tools/list", toolList(before[1:]...))
	if got := asked().ToolChanges; !reflect.DeepEqual(got, ui.MCPToolChanges{Known: true, Gone: []string{"a.one"}}) {
		t.Errorf("after a file that could not be read: %+v", got)
	}
}
