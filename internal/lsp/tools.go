package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// Provider exposes lsp_query as a tools.Provider.
type Provider struct {
	manager    *Manager
	authorizer *agent.Authorizer
}

// NewProvider wraps mgr as a tools.Provider for Registry.RegisterProvider.
// lsp_query refuses the files auth's read rules deny, or the calling agent's.
func NewProvider(mgr *Manager, auth *agent.Authorizer) *Provider {
	return &Provider{manager: mgr, authorizer: auth}
}

// Tools returns the lsp_query tool.
func (p *Provider) Tools(_ context.Context) ([]tools.Tool, error) {
	return []tools.Tool{
		&lspQueryTool{mgr: p.manager, authorizer: p.authorizer},
	}, nil
}

type lspQueryArgs struct {
	Action string `json:"action"`
	Path   string `json:"path"`
	Line   int    `json:"line,omitempty"`
	Column int    `json:"column,omitempty"`
	Query  string `json:"query,omitempty"`
}

type lspQueryTool struct {
	mgr        *Manager
	authorizer *agent.Authorizer
}

func (t *lspQueryTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "lsp_query",
		Description: "Ask the language server of a workspace file. definition, references, implementation, hover and call_hierarchy are about the symbol at line and column; workspace_symbol finds query in the project, with path any file of the language.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["` + strings.Join(queryActionNames(), `", "`) + `"]},
    "path": {"type": "string"},
    "line": {"type": "integer", "description": "1-based."},
    "column": {"type": "integer", "description": "1-based, in characters."},
    "query": {"type": "string"}
  },
  "required": ["action", "path"]
}`),
	}
}

func (t *lspQueryTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a lspQueryArgs
	_ = json.Unmarshal(raw, &a)
	action := strings.TrimSpace(a.Action)
	target := strings.TrimSpace(a.Path)
	if a.Line > 0 && a.Column > 0 {
		target = fmt.Sprintf("%s:%d:%d", target, a.Line, a.Column)
	}
	return tools.RiskReadOnly, fmt.Sprintf("lsp_query %s %s", action, target)
}

func (t *lspQueryTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, badOut := decodeLSPArgs(raw)
	if badOut != nil {
		return *badOut, nil
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	out, err := t.mgr.Query(ctx, QueryRequest{
		Action:     QueryAction(action),
		Path:       args.Path,
		Line:       args.Line,
		Column:     args.Column,
		Name:       args.Query,
		Authorizer: tools.AgentFromContext(ctx, t.authorizer, nil).Authorizer,
	})
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return formatLSPError(err), nil
	}
	return tools.CallOutput{
		Content: out,
		Summary: action,
	}, nil
}

func decodeLSPArgs(raw json.RawMessage) (lspQueryArgs, *tools.CallOutput) {
	var out lspQueryArgs
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, &tools.CallOutput{
			Content: fmt.Sprintf("invalid lsp_query arguments: %v", err),
			IsError: true,
		}
	}
	return out, nil
}

func formatLSPError(err error) tools.CallOutput {
	return tools.CallOutput{
		Content: "lsp_query failed: " + err.Error(),
		IsError: true,
	}
}
