package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// maxSearchSchemas and maxSearchBytes bound the schemas of one tool_search
	// result, below where a result is truncated and a schema would be cut.
	maxSearchSchemas = 5
	maxSearchBytes   = 24 << 10
	// maxSearchNames bounds the names listed after the schemas.
	maxSearchNames = 60
	// maxDeferredGroups bounds the groups named in tool_search's description,
	// which every request carries.
	maxDeferredGroups = 12
	// maxDirectMCP is how much the descriptions and schemas of the tools of all MCP
	// servers may take in every request, about 10,000 tokens. Beyond it the model
	// looks for them, unless the configuration says what is deferred.
	maxDirectMCP = 40 << 10
	// maxDirectTools keeps many small tools out of the requests too: OpenAI refuses one with
	// more than 128, and kode has some of its own.
	maxDirectTools = 90
)

// split returns the registered tools in name order: those offered directly,
// and those the model reaches through tool_search and use_tool. The two are
// only offered while something is deferred.
func (r *Registry) split() (direct, deferred []Tool) {
	r.mu.RLock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	slices.Sort(names)
	large := r.selection.defersLargeMCP() && r.mcpSizeLocked() > maxDirectMCP
	for _, name := range names {
		if r.selection.Defers(name) || large && PackOf(name) == config.PackMCP {
			deferred = append(deferred, r.tools[name])
		} else {
			direct = append(direct, r.tools[name])
		}
	}
	r.mu.RUnlock()
	if len(deferred) == 0 {
		direct = slices.DeleteFunc(direct, isFinder)
	}
	return direct, deferred
}

func (r *Registry) mcpSizeLocked() (size int) {
	for name, t := range r.tools {
		if PackOf(name) == config.PackMCP {
			spec := t.Spec()
			size += max(len(spec.Description)+len(spec.Parameters), maxDirectMCP/maxDirectTools)
		}
	}
	return size
}

// isFinder reports whether t is one of the two tools that reach deferred ones.
func isFinder(t Tool) bool {
	switch t.(type) {
	case *toolSearchTool, *useToolTool:
		return true
	}
	return false
}

func toolSpecs(list []Tool) []llm.ToolSpec {
	out := make([]llm.ToolSpec, 0, len(list))
	for _, t := range list {
		out = append(out, t.Spec())
	}
	return out
}

// Specs returns the tools offered directly, sorted strictly by Name.
func (r *Registry) Specs() []llm.ToolSpec {
	direct, _ := r.split()
	return toolSpecs(direct)
}

// DeferredSpecs returns the tools the model has to look up with tool_search.
func (r *Registry) DeferredSpecs() []llm.ToolSpec {
	_, deferred := r.split()
	return toolSpecs(deferred)
}

// deferredGroup names what a deferred tool belongs to: its MCP server or pack, or for a
// tool of the core that few sessions need what it is for.
func deferredGroup(name string) string {
	if server, _, err := config.ParseMCPToolName(name); err == nil {
		return mcpToolPrefix + server
	}
	return cmp.Or(seldom[name], PackOf(name))
}

type toolSearchTool struct{ reg *Registry }

// Spec names the groups a search can find something in. The session's prefix
// captures it once, like every other spec.
func (t *toolSearchTool) Spec() llm.ToolSpec {
	counts := map[string]int{}
	var groups []string
	for _, s := range t.reg.DeferredSpecs() {
		g := deferredGroup(s.Name)
		if counts[g] == 0 {
			groups = append(groups, g)
		}
		counts[g]++
	}
	shown := groups[:min(len(groups), maxDeferredGroups)]
	labels := make([]string, 0, len(shown)+1)
	for _, g := range shown {
		labels = append(labels, fmt.Sprintf("%s (%d)", g, counts[g]))
	}
	if more := len(groups) - len(shown); more > 0 {
		labels = append(labels, fmt.Sprintf("%d more groups", more))
	}
	return llm.ToolSpec{
		Name: agent.ToolSearchName,
		Description: "Find tools that are not listed here and get their parameter schemas, to call them with use_tool. Groups and their number of tools: " +
			strings.Join(labels, ", ") + ".",
		Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Words from the tool's name, group or purpose, or exact tool names."}},"required":["query"]}`),
	}
}

func (*toolSearchTool) Risk(args json.RawMessage) (RiskLevel, string) {
	var in struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(args, &in)
	return RiskReadOnly, agent.ToolSearchName + ": " + ui.ClipOneLine(in.Query, 72)
}

func (t *toolSearchTool) Execute(_ context.Context, args json.RawMessage) (CallOutput, error) {
	var in struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return CallOutput{Content: fmt.Sprintf("invalid tool_search arguments: %v", err), IsError: true}, nil
	}
	specs := t.reg.DeferredSpecs()
	found := rankTools(specs, in.Query)
	if len(found) == 0 {
		return CallOutput{
			Content: fmt.Sprintf("No tool matches %q. Tools that can be found:\n%s", in.Query, nameList(specs)),
			Summary: "no match",
		}, nil
	}
	var b strings.Builder
	b.WriteString("Call one of these with use_tool:\n")
	shown := 0
	for _, s := range found[:min(len(found), maxSearchSchemas)] {
		line, err := json.Marshal(s)
		if err != nil {
			return CallOutput{}, err
		}
		if shown > 0 && b.Len()+len(line) > maxSearchBytes {
			break
		}
		b.Write(line)
		b.WriteByte('\n')
		shown++
	}
	if rest := found[shown:]; len(rest) > 0 {
		b.WriteString("\nAlso matching; search the exact names for their schemas:\n" + nameList(rest))
	}
	return CallOutput{Content: b.String(), Summary: fmt.Sprintf("%d found", len(found))}, nil
}

func nameList(specs []llm.ToolSpec) string {
	names := make([]string, 0, min(len(specs), maxSearchNames)+1)
	for _, s := range specs[:min(len(specs), maxSearchNames)] {
		names = append(names, s.Name)
	}
	if more := len(specs) - len(names); more > 0 {
		names = append(names, fmt.Sprintf("and %d more", more))
	}
	return strings.Join(names, ", ")
}

// rankTools returns the tools query is about, best first: exact names, then by
// how many of the query's words the name, and less so the description, holds.
//
// ponytail: substring matches without weighing how common a word is; rank by
// word rarity if servers with hundreds of similar tools need it.
func rankTools(specs []llm.ToolSpec, query string) []llm.ToolSpec {
	query = strings.ToLower(query)
	exact := strings.FieldsFunc(query, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	words := strings.FieldsFunc(query, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	score := map[string]int{}
	for _, s := range specs {
		name, desc := strings.ToLower(s.Name), strings.ToLower(s.Description)
		if slices.Contains(exact, name) {
			score[s.Name] = 1000
			continue
		}
		for _, w := range words {
			if len(w) > 3 {
				w = strings.TrimSuffix(w, "s") // issues finds create_issue
			}
			switch {
			case len(w) < 2 || w == "mcp":
			case strings.Contains(name, w):
				score[s.Name] += 3
			case strings.Contains(desc, w):
				score[s.Name]++
			}
		}
	}
	found := slices.DeleteFunc(slices.Clone(specs), func(s llm.ToolSpec) bool { return score[s.Name] == 0 })
	slices.SortStableFunc(found, func(a, b llm.ToolSpec) int { return cmp.Compare(score[b.Name], score[a.Name]) })
	return found
}

// useToolTool describes use_tool. The agent loop runs the wrapped call itself,
// so Execute only sees calls it could not unwrap.
type useToolTool struct{ reg *Registry }

func (*useToolTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        agent.UseToolName,
		Description: "Call a tool found with tool_search.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"arguments":{"type":"object","description":"Arguments matching the tool's parameter schema."}},"required":["name","arguments"]}`),
	}
}

// Risk is that of the wrapped call, which is also how a resumed transcript
// labels it.
func (t *useToolTool) Risk(args json.RawMessage) (RiskLevel, string) {
	name, toolArgs, err := agent.ParseUseTool(args)
	if err != nil || name == agent.UseToolName {
		return RiskExecShell, agent.UseToolName
	}
	return t.reg.Risk(name, toolArgs)
}

func (*useToolTool) Execute(_ context.Context, args json.RawMessage) (CallOutput, error) {
	name, _, err := agent.ParseUseTool(args)
	if err != nil {
		return CallOutput{Content: fmt.Sprintf("invalid use_tool arguments: %v", err), IsError: true}, nil
	}
	return CallOutput{Content: fmt.Sprintf("%q is offered directly; call it without use_tool", name), IsError: true}, nil
}
