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

// ChangeFiles writes the files a language server changed: a Registry's method of
// that name.
type ChangeFiles func(ctx context.Context, op, named string, changes []tools.FileChange) (tools.CallOutput, error)

// Provider exposes lsp_query and lsp_edit as a tools.Provider.
type Provider struct {
	manager    *Manager
	authorizer *agent.Authorizer
	change     ChangeFiles
}

// NewProvider wraps mgr as a tools.Provider for Registry.RegisterProvider.
// The tools refuse the files auth's read rules deny, or the calling agent's.
func NewProvider(mgr *Manager, auth *agent.Authorizer, change ChangeFiles) *Provider {
	return &Provider{manager: mgr, authorizer: auth, change: change}
}

// Tools returns lsp_query and lsp_edit.
func (p *Provider) Tools(_ context.Context) ([]tools.Tool, error) {
	return []tools.Tool{
		&lspQueryTool{mgr: p.manager, authorizer: p.authorizer},
		&lspEditTool{mgr: p.manager, authorizer: p.authorizer, change: p.change},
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
		Description: "Ask the language server of a workspace file. definition, references, implementation, hover and call_hierarchy are about the symbol at line and column; workspace_symbol finds query in the project, with path any file of the language; code_action lists the fixes and refactorings lsp_edit can apply at line.",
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

// Deny implements tools.Denier.
func (t *lspQueryTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	args, denied := decodeLSPArgs(raw)
	if denied != nil || t.mgr == nil {
		return denied
	}
	if _, _, err := t.mgr.readable(args.Path, tools.AgentFromContext(ctx, t.authorizer, nil).Authorizer); err != nil {
		out := formatLSPError(err)
		return &out
	}
	return nil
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

type lspEditArgs struct {
	lspQueryArgs
	NewName string `json:"new_name"`
	Title   string `json:"title"`
}

type lspEditTool struct {
	mgr        *Manager
	authorizer *agent.Authorizer
	change     ChangeFiles
}

const lspEditName = "lsp_edit"

func (t *lspEditTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        lspEditName,
		Description: "Change code with the language server, in every file concerned. rename: the symbol at line and column becomes new_name. code_action: apply title, as lsp_query code_action lists it. Read the file first.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["rename", "code_action"]},
    "path": {"type": "string"},
    "line": {"type": "integer"},
    "column": {"type": "integer"},
    "new_name": {"type": "string"},
    "title": {"type": "string"}
  },
  "required": ["action", "path", "line"]
}`),
	}
}

func (t *lspEditTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a lspEditArgs
	_ = json.Unmarshal(raw, &a)
	return tools.RiskEditFile, strings.TrimSpace(fmt.Sprintf("%s %s %s:%d %s%s", lspEditName, a.Action, a.Path, a.Line, a.NewName, a.Title))
}

func (t *lspEditTool) check(ctx context.Context, raw json.RawMessage) (args lspEditArgs, auth *agent.Authorizer, denied *tools.CallOutput) {
	auth = tools.AgentFromContext(ctx, t.authorizer, nil).Authorizer
	if err := json.Unmarshal(raw, &args); err != nil {
		return args, auth, &tools.CallOutput{Content: fmt.Sprintf("invalid %s arguments: %v", lspEditName, err), IsError: true}
	}
	if auth != nil && auth.CheckEdit(args.Path) == agent.DecisionDeny {
		return args, auth, &tools.CallOutput{Content: "file changes are blocked in plan/read-only mode" + tools.PlanModeEnds, IsError: true}
	}
	if t.mgr != nil {
		if _, _, err := t.mgr.readable(args.Path, auth); err != nil {
			return args, auth, &tools.CallOutput{Content: lspEditName + " failed: " + err.Error(), IsError: true}
		}
	}
	return args, auth, nil
}

// Deny implements tools.Denier.
func (t *lspEditTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *lspEditTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, auth, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	changes, err := t.mgr.Edits(ctx, EditRequest{
		QueryRequest: QueryRequest{
			Action: QueryAction(args.Action), Path: args.Path, Line: args.Line, Column: args.Column, Authorizer: auth,
		},
		NewName: args.NewName, Title: args.Title,
	})
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return tools.CallOutput{Content: lspEditName + " failed: " + err.Error(), IsError: true}, nil
	}
	return t.change(ctx, lspEditName, args.Path, changes)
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
