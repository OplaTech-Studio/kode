package mcp

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Provider adapts Manager's frozen session-start MCP tools to tools.Provider.
type Provider struct {
	mgr *Manager
}

// NewProvider returns a tools.Provider exposing the frozen session-start MCP tools.
func (m *Manager) NewProvider() *Provider {
	return &Provider{mgr: m}
}

// Tools returns the frozen session-start MCP tools sorted deterministically by Name.
func (p *Provider) Tools(_ context.Context) ([]tools.Tool, error) {
	if p == nil || p.mgr == nil {
		return nil, nil
	}
	p.mgr.mu.Lock()
	defer p.mgr.mu.Unlock()
	return slices.Clone(p.mgr.frozenTools), nil
}

type mcpTool struct {
	mgr    *Manager
	server string
	info   ToolInfo
}

func (t *mcpTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        t.info.ExposedName,
		Description: t.info.Description,
		Parameters:  t.info.Parameters,
	}
}

func (t *mcpTool) Risk(args json.RawMessage) (tools.RiskLevel, string) {
	preview := formatMCPArgsPreview(args, t.mgr.scrubSecrets)
	if preview == "" || preview == "{}" {
		return tools.RiskExecShell, t.info.ExposedName
	}
	return tools.RiskExecShell, t.info.ExposedName + ": " + ui.ClipOneLine(preview, 72)
}

// OwnName implements tools.OwnNamer.
func (t *mcpTool) OwnName() string { return ownName(t.server, t.info.RawName) }

// Deny implements tools.Denier.
func (t *mcpTool) Deny(ctx context.Context, _ json.RawMessage) *tools.CallOutput {
	if _, refused := t.mgr.usableServer(t.server); refused != nil {
		return refused
	}
	_, _, denied := t.mgr.evaluateCall(ctx, t.info.ExposedName, t.OwnName())
	return denied
}

func (t *mcpTool) Execute(ctx context.Context, args json.RawMessage) (tools.CallOutput, error) {
	return t.mgr.CallTool(ctx, t.server, t.info.RawName, args)
}
