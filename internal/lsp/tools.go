package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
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
}

type lspQueryTool struct {
	mgr        *Manager
	authorizer *agent.Authorizer
}

func (t *lspQueryTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "lsp_query",
		Description: "Query an attached language server (gopls, vtsls/typescript-language-server, pyright-langserver, rust-analyzer) for symbol definition, references, or current diagnostics on a workspace file.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": ["definition", "references", "diagnostics"],
      "description": "LSP query operation to run."
    },
    "path": {
      "type": "string",
      "description": "Relative file path inside the workspace."
    },
    "line": {
      "type": "integer",
      "description": "1-based line number (required for definition and references)."
    },
    "column": {
      "type": "integer",
      "description": "1-based character column on line (required for definition and references)."
    }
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
	auth := tools.AgentFromContext(ctx, t.authorizer, nil).Authorizer
	if reason := t.mgr.readDeny(auth, args.Path); reason != "" {
		return tools.CallOutput{Content: "lsp_query: " + reason, IsError: true}, nil
	}

	out, err := t.mgr.Query(ctx, QueryRequest{
		Action: QueryAction(strings.ToLower(strings.TrimSpace(args.Action))),
		Path:   args.Path,
		Line:   args.Line,
		Column: args.Column,
	})
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return formatLSPError(err), nil
	}
	return tools.CallOutput{
		Content: out,
		Summary: strings.ToLower(strings.TrimSpace(args.Action)),
	}, nil
}

// readDeny applies auth's read rules to rawPath, as typed and where its links
// lead: diagnostics quote the file. It returns the deny reason or "".
func (m *Manager) readDeny(auth *agent.Authorizer, rawPath string) string {
	_, slashRel, err := m.resolveConfinedPath(rawPath)
	if err != nil {
		return "" // Query refuses the path with its own reason
	}
	paths := []string{slashRel}
	if target, err := filepath.EvalSymlinks(filepath.Join(m.canonWorktree, slashRel)); err == nil {
		if rel, ok := pathguard.LexicalRel(m.canonWorktree, target); ok {
			paths = append(paths, filepath.ToSlash(rel))
		}
	}
	for _, p := range paths {
		if dec, reason := auth.CheckRead(p); dec == agent.DecisionDeny {
			return reason
		}
	}
	return ""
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
