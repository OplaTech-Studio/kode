package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

type fakeDebugBaseExecutor struct {
	called bool
}

func (f *fakeDebugBaseExecutor) Specs() []llm.ToolSpec {
	names := []string{
		"read_file",
		"debug_start",
		"debug_attach",
		"debug_break",
		"debug_continue",
		"debug_step",
		"debug_stack",
		"debug_eval",
		"debug_stop",
	}
	out := make([]llm.ToolSpec, len(names))
	for i, n := range names {
		out[i] = llm.ToolSpec{Name: n, Parameters: json.RawMessage(`{"type":"object"}`)}
	}
	return out
}

func (f *fakeDebugBaseExecutor) Risk(name string, _ json.RawMessage) (ToolRisk, string) {
	// Even if a tool were misclassified as ToolRiskReadOnly, readOnlyExcludedTool
	// and isKnownNonReadOnlyTool must still exclude every debug_* tool.
	return ToolRiskReadOnly, name
}

func (f *fakeDebugBaseExecutor) Execute(_ context.Context, name string, _ json.RawMessage) (ToolResult, error) {
	f.called = true
	return ToolResult{Content: "executed " + name}, nil
}

func TestReadOnlySubagentsExcludeAllDebugTools(t *testing.T) {
	t.Parallel()

	base := &fakeDebugBaseExecutor{}
	ro := &readOnlyExecutor{base: base}

	specs := ro.Specs()
	if len(specs) != 1 || specs[0].Name != "read_file" {
		t.Fatalf("readOnlyExecutor.Specs() = %+v, want only read_file", specs)
	}

	debugTools := []string{
		"debug_start", "debug_attach", "debug_break", "debug_continue", "debug_step", "debug_stack", "debug_eval", "debug_stop",
	}
	for _, name := range debugTools {
		res, err := ro.Execute(context.Background(), name, json.RawMessage(`{}`))
		if err != nil || !res.IsError {
			t.Errorf("readOnlyExecutor.Execute(%q) = (%+v, %v), want forbidden error", name, res, err)
		}
	}

	custom := newCustomAgentExecutor(base, CustomAgent{
		Name:     "auditor",
		ReadOnly: true,
		HasTools: true,
		Tools:    append([]string{"read_file"}, debugTools...),
	}, true, nil)
	cSpecs := custom.Specs()
	if len(cSpecs) != 1 || cSpecs[0].Name != "read_file" {
		t.Fatalf("read-only customAgentExecutor.Specs() = %+v, want only read_file", cSpecs)
	}
	for _, name := range debugTools {
		res, err := custom.Execute(context.Background(), name, json.RawMessage(`{}`))
		if err != nil || !res.IsError {
			t.Errorf("read-only customAgentExecutor.Execute(%q) = (%+v, %v), want forbidden error", name, res, err)
		}
	}
	if base.called {
		t.Fatal("base executor was invoked by a read-only sub-agent for a debug tool")
	}
}
