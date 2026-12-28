package dap_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func allDebugTools(t *testing.T, mgr *dap.Manager) []tools.Tool {
	t.Helper()
	list, err := dap.NewProvider(mgr).Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// Every tool describes its risk and the target of the call in its label.
func TestDebugToolsDescribeTheirRisk(t *testing.T) {
	t.Parallel()

	list := allDebugTools(t, nil)
	byName := map[string]tools.Tool{}
	for _, tool := range list {
		byName[tool.Spec().Name] = tool
	}
	cases := []struct {
		tool string
		args string
		want string
	}{
		{"debug_start", `{}`, "debug_start"},
		{"debug_start", `{"program":"main.go","args":["-v"]}`, "debug_start: main.go -v"},
		{"debug_start", `{"test":"."}`, "debug_start: test ."},
		{"debug_start", `{"program":"` + strings.Repeat("x", 100) + `"}`, "..."},
		{"debug_attach", `{"pid":42}`, "debug_attach: 42"},
		{"debug_break", `{"file":"main.go","line":4,"condition":"x > 1","log":"{x}"}`, "debug_break:"},
		{"debug_break", `{"action":"exceptions","exceptions":["panic","all"]}`, "debug_break: exceptions panic, all"},
		{"debug_break", `{"action":"remove","file":"main.go","line":4}`, "debug_break: remove main.go:4"},
		{"debug_break", `{"action":"remove","line":4}`, "debug_break: remove:4"},
		{"debug_break", `{"action":"remove"}`, "debug_break: remove"},
		{"debug_continue", `{}`, "debug_continue"},
		{"debug_step", `{"kind":"in"}`, "debug_step: in"},
		{"debug_step", `{}`, "debug_step"},
		{"debug_stack", `{}`, "debug_stack"},
		{"debug_eval", `{"expr":"x + y"}`, "debug_eval: x + y"},
		{"debug_eval", `{}`, "debug_eval"},
		{"debug_stop", `{}`, "debug_stop"},
	}
	for _, tc := range cases {
		tool := byName[tc.tool]
		if tool == nil {
			t.Fatalf("tool %s is missing", tc.tool)
		}
		risk, label := tool.Risk(json.RawMessage(tc.args))
		if risk != tools.RiskExecShell {
			t.Errorf("%s risk = %v, want exec shell", tc.tool, risk)
		}
		if tc.want == "..." {
			if !strings.HasSuffix(label, "...") || len(label) > len(tc.tool)+90 {
				t.Errorf("%s long label = %q", tc.tool, label)
			}
			continue
		}
		if label != tc.want && !strings.HasPrefix(label, tc.want) {
			t.Errorf("%s Risk(%s) = %q, want %q", tc.tool, tc.args, label, tc.want)
		}
	}
}

// Bad or interrupted calls are refused before the manager is touched.
func TestDebugToolsRefuseBadArgumentsAndCanceledContext(t *testing.T) {
	t.Parallel()

	list := allDebugTools(t, nil)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tool := range list {
		name := tool.Spec().Name
		out, err := tool.Execute(canceled, json.RawMessage(`{}`))
		if !errors.Is(err, context.Canceled) || out.IsError || out.Content != "" {
			t.Errorf("%s with canceled ctx = %+v, %v; want context.Canceled", name, out, err)
		}
		out, err = tool.Execute(t.Context(), json.RawMessage(`{"unknownField":1}`))
		if err != nil || !out.IsError || !strings.Contains(out.Content, "invalid "+name+" arguments") {
			t.Errorf("%s with unknown field = %+v, %v", name, out, err)
		}
		if denied := tool.(tools.Denier).Deny(t.Context(), json.RawMessage(`{}`)); denied == nil || !denied.IsError || !strings.Contains(denied.Content, "not initialized") {
			t.Errorf("%s Deny on nil manager = %+v", name, denied)
		}
	}

	start := list[0]
	if out, err := start.Execute(t.Context(), json.RawMessage(`{`)); err != nil || !out.IsError || out.Summary != "invalid arguments" {
		t.Errorf("debug_start with broken JSON = %+v, %v", out, err)
	}
	attach := list[1]
	if out, err := attach.Execute(t.Context(), json.RawMessage(`{"pid":7}{"pid":8}`)); err != nil || !out.IsError || !strings.Contains(out.Content, "unexpected trailing JSON data") {
		t.Errorf("debug_attach with trailing JSON = %+v, %v", out, err)
	}
	for _, tool := range list {
		out, err := tool.Execute(t.Context(), json.RawMessage(`null`))
		if err != nil {
			continue // a manager method may report a problem; the argument decoder accepted null
		}
		if !out.IsError {
			t.Errorf("%s on a nil manager with null arguments answered %+v", tool.Spec().Name, out)
		}
	}
}
