package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// ToolSearchName and UseToolName are the two tools a session offers in place
// of deferred ones: the first finds a tool and its schema, the second calls it.
const (
	ToolSearchName = "tool_search"
	UseToolName    = "use_tool"
)

// ParseUseTool reads the target and its arguments from a use_tool call.
// Arguments written as a string holding a JSON object count as that object,
// and none as an empty one; models produce both.
func ParseUseTool(args json.RawMessage) (name string, toolArgs json.RawMessage, err error) {
	var in struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", nil, err
	}
	if in.Name == "" {
		return "", nil, errors.New("name is required")
	}
	toolArgs = in.Arguments
	var quoted string
	if json.Unmarshal(toolArgs, &quoted) == nil {
		toolArgs = json.RawMessage(strings.TrimSpace(quoted))
	}
	if len(toolArgs) == 0 || bytes.Equal(toolArgs, []byte("null")) {
		toolArgs = json.RawMessage(`{}`)
	}
	if !llm.ValidToolArguments(string(toolArgs)) {
		return "", nil, errors.New("arguments must be a JSON object")
	}
	return in.Name, toolArgs, nil
}

// directCalls returns calls with every use_tool call replaced by the call it
// wraps, so permissions, hooks, sub-agent limits and progress lines all judge
// the tool that runs. IDs stay, and history keeps the calls as the model sent
// them. A call of a tool that is offered directly stays wrapped, and use_tool
// refuses it: reading history by tool name must keep finding those.
func directCalls(offered []llm.ToolSpec, calls []llm.ToolCall) []llm.ToolCall {
	if !hasTool(offered, UseToolName) {
		return calls
	}
	out := slices.Clone(calls)
	for i, tc := range out {
		if tc.Name != UseToolName {
			continue
		}
		if name, args, err := ParseUseTool(json.RawMessage(tc.Arguments)); err == nil && !hasTool(offered, name) {
			out[i].Name, out[i].Arguments = name, string(args)
		}
	}
	return out
}

func hasTool(offered []llm.ToolSpec, name string) bool {
	return slices.ContainsFunc(offered, func(t llm.ToolSpec) bool { return t.Name == name })
}

// deferredSpecs returns the tools exec can run but leaves out of Specs.
func deferredSpecs(exec ToolExecutor) []llm.ToolSpec {
	if d, ok := exec.(interface{ DeferredSpecs() []llm.ToolSpec }); ok {
		return d.DeferredSpecs()
	}
	return nil
}
