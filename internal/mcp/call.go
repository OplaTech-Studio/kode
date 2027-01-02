package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// CallTool authorizes and executes rawToolName on serverName, returning a
// bounded, TermSafe'd, untrusted-tagged CallOutput.
func (m *Manager) CallTool(ctx context.Context, serverName, rawToolName string, args json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if m == nil {
		return tools.CallOutput{Content: "MCP manager is not initialized", Summary: "unavailable", IsError: true}, nil
	}

	fullToolName, err := config.FormatMCPToolName(serverName, rawToolName)
	if err != nil {
		return tools.CallOutput{
			Content: "invalid MCP tool name: " + ui.ClipOneLine(err.Error(), 160),
			Summary: "invalid tool",
			IsError: true,
		}, nil
	}

	if _, refused := m.usableServer(serverName); refused != nil {
		return *refused, nil
	}
	if refused, err := m.askForCall(ctx, fullToolName, serverName, rawToolName, args); refused != nil || err != nil {
		if refused == nil {
			refused = &tools.CallOutput{}
		}
		return *refused, err
	}
	srv, refused := m.usableServer(serverName)
	if refused != nil {
		return *refused, nil
	}

	client, connErr := m.ensureConnected(ctx, srv)
	if errors.Is(connErr, errSessionGone) { // while it listed the tools again
		client, connErr = m.ensureConnected(ctx, srv)
	}
	if connErr != nil {
		return m.unavailable(srv, rawToolName, connErr), nil
	}

	srv.mu.Lock()
	at := slices.IndexFunc(srv.offer.tools, func(ti ToolInfo) bool { return ti.RawName == rawToolName })
	run := callTool
	if at >= 0 && srv.offer.tools[at].resources {
		scrub := func(s string) string { return m.scrubFrom(srv, s) }
		run = func(ctx context.Context, c rpcConn, _ string, args json.RawMessage) (wireCallToolResult, error) {
			return useResources(ctx, c, args, scrub)
		}
	}
	srv.mu.Unlock()
	if at < 0 {
		return tools.CallOutput{
			Content: fmt.Sprintf("MCP server %q does not expose tool %q", srv.name, rawToolName),
			Summary: "unknown tool",
			IsError: true,
		}, nil
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout(srv.cfg))
	defer cancel()

	wireRes, callErr := run(callCtx, client, rawToolName, args)
	if errors.Is(callErr, errSessionGone) {
		if client, connErr = m.ensureConnected(ctx, srv); connErr != nil {
			return m.unavailable(srv, rawToolName, connErr), nil
		}
		wireRes, callErr = run(callCtx, client, rawToolName, args)
	}
	if callErr != nil {
		if ctx.Err() != nil && (errors.Is(callErr, context.Canceled) || errors.Is(callErr, ui.ErrInputInterrupted)) {
			return tools.CallOutput{}, ctx.Err()
		}
		return m.callFailed(ctx, srv, client, fullToolName, rawToolName, callErr), nil
	}

	return formatMCPResultOutput(
		serverName,
		rawToolName,
		fullToolName,
		wireRes,
		m.innerTruncator,
		m.opts.Artifacts,
		func(s string) string { return m.scrubFrom(srv, s) },
	), nil
}

// defaultCallTimeout is how long a tool may work. Many take minutes, while a server that
// takes as long to start is broken.
const defaultCallTimeout = 5 * time.Minute

func callTimeout(cfg config.MCPServerConfig) time.Duration {
	if cfg.Timeout > 0 {
		return cfg.Timeout.Std()
	}
	return defaultCallTimeout
}

// unavailable is the result of a call for which there is no connection.
func (m *Manager) unavailable(srv *managedServer, rawToolName string, err error) tools.CallOutput {
	sentence := fmt.Sprintf("MCP server %q is unavailable or blocked:", srv.name)
	return failedMCPCall(sentence, srv.name, rawToolName, m.scrubFromAndSafe(srv, err.Error(), 220), "unavailable")
}

// callFailed says why a call brought no result, to the model and to the user.
func (m *Manager) callFailed(ctx context.Context, srv *managedServer, client rpcConn, fullToolName, rawToolName string, err error) tools.CallOutput {
	if timeout := callTimeout(srv.cfg); m.dropHungServer(ctx, srv, client, timeout, err) {
		why := fmt.Sprintf("timed out after %s; a longer timeout for %s can be set in %s", timeout, srv.name, srv.source.file())
		return tools.CallOutput{Content: "MCP tool " + fullToolName + " " + why, Summary: why, IsError: true}
	}
	why := m.whyFailed(srv, client, err)
	return tools.CallOutput{Content: wrapUntrustedMCPResult(srv.name, rawToolName, "error: "+why), Summary: why, IsError: true}
}

// whyFailed words err, which a request to srv over client ended with.
func (m *Manager) whyFailed(srv *managedServer, client rpcConn, err error) string {
	why := err.Error()
	local, isLocal := client.(*stdioClient)
	switch {
	case isLocal && programEnded(err):
		_ = client.Close() // which tells how it ended
		why = local.whyEnded()
		m.dropClient(srv, client, why)
	case !errors.As(err, new(*rpcError)): // those are the words of the server
		why = ui.FormatError(why)
	}
	return m.scrubFromAndSafe(srv, why, 240)
}

// evaluateCall is what the permission rules say about a tool. A tool they deny
// comes with its refusal.
func (m *Manager) evaluateCall(ctx context.Context, fullToolName, own string) (dec agent.Decision, reason string, denied *tools.CallOutput) {
	ac := tools.AgentFromContext(ctx, m.opts.Authorizer, nil)
	if ac.Authorizer == nil {
		return agent.DecisionDeny, "", &tools.CallOutput{Content: fullToolName + ": permission authorizer is not configured", Summary: "no authorizer", IsError: true}
	}
	if dec, reason = ac.Authorizer.EvaluateMCPTool(fullToolName, own); dec == agent.DecisionDeny {
		denied = &tools.CallOutput{Content: "MCP tool denied by policy: " + m.scrubAndSafe(reason, 200), Summary: "denied", IsError: true}
	}
	return dec, reason, denied
}

// askForCall has the permission rules, and the user where they say so, decide on
// a call. It returns nil when the call may go on.
func (m *Manager) askForCall(ctx context.Context, fullToolName, serverName, rawToolName string, args json.RawMessage) (*tools.CallOutput, error) {
	ac, own := tools.AgentFromContext(ctx, m.opts.Authorizer, nil), ownName(serverName, rawToolName)
	dec, reason, denied := m.evaluateCall(ctx, fullToolName, own)
	if denied != nil {
		return denied, nil
	}

	// A PreToolUse "ask" shares the policy's dialog: one answer covers both,
	// a Recheck never approves it, and only the policy part can be persisted.
	hookAsk := tools.HookForceAskFromContext(ctx)
	policyAsks := dec == agent.DecisionAsk
	if dec == agent.DecisionAllow && hookAsk != "" {
		dec, reason = agent.DecisionAsk, ""
	}
	switch dec {
	case agent.DecisionAsk:
		toolApp, ok := m.opts.Approver.(ToolApprover)
		if !ok || !ui.CanAsk(ctx, toolApp) {
			return &tools.CallOutput{
				Content: fmt.Sprintf("MCP tool %s requires interactive approval (%s)", fullToolName, m.scrubAndSafe(tools.HookAskReason(hookAsk, reason), 200)),
				Summary: "approval required",
				IsError: true,
			}, nil
		}
		askWhy := reason
		if policyAsks && ac.Authorizer.Mode() == agent.ModeAuto {
			askWhy = "critical in auto mode: " + reason
		}
		askWhy = tools.HookAskReason(hookAsk, askWhy)
		var recheck func() bool
		if hookAsk == "" {
			recheck = func() bool {
				d, _ := ac.Authorizer.EvaluateMCPTool(fullToolName, own)
				return d == agent.DecisionAllow
			}
		}
		if m.opts.OnApprovalNeeded != nil {
			m.opts.OnApprovalNeeded(ctx, fullToolName+" requires approval")
		}
		res, promptErr := toolApp.ApproveMCPTool(ctx, ui.MCPToolPrompt{
			AgentName:      ac.Name,
			IsSubagent:     ac.IsSubagent,
			Server:         serverName,
			Tool:           fullToolName,
			RawTool:        rawToolName,
			Arguments:      formatMCPArgsPreview(args, m.scrubSecrets),
			Reason:         askWhy,
			CanPersistTool: policyAsks && ac.Authorizer.CanPersistMCPTool(),
			Recheck:        recheck,
		})
		if promptErr != nil {
			return nil, fmt.Errorf("%s: approval: %w", fullToolName, promptErr)
		}
		if !res.Approved {
			msg := fmt.Sprintf("MCP tool %s was not approved", fullToolName)
			if strings.TrimSpace(res.Feedback) != "" {
				msg += "; feedback: " + ui.ClipOneLine(res.Feedback, 240)
			}
			return &tools.CallOutput{
				Content:      msg,
				Summary:      "rejected",
				IsError:      true,
				UserRejected: true,
				Feedback:     res.Feedback,
			}, nil
		}
		if res.Choice == ui.ChoicePersist && policyAsks && ac.Authorizer.CanPersistMCPTool() {
			_ = ac.Authorizer.PersistMCPTool(fullToolName)
		}
		_, _, denied = m.evaluateCall(ctx, fullToolName, own) // by a rule made while the question was open
		return denied, nil
	}
	return nil, nil
}

// usableServer returns the server with that name, or why it may not be used.
func (m *Manager) usableServer(serverName string) (*managedServer, *tools.CallOutput) {
	srv := m.serverByName(serverName)
	if srv == nil {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("unknown MCP server %q", ui.ClipOneLine(serverName, 64)),
			Summary: "unknown server",
			IsError: true,
		}
	}

	srv.mu.Lock()
	enabled := srv.enabled
	trust := srv.trust
	srv.mu.Unlock()

	if !enabled {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("MCP server %q is disabled (/mcp enable %s enables it)", srv.name, srv.name),
			Summary: "server disabled",
			IsError: true,
		}
	}
	if trust == TrustToolsModified {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("MCP server %q is blocked: tools or prompts modified since trust — run /mcp trust %s to review and re-approve", srv.name, srv.name),
			Summary: "blocked (modified)",
			IsError: true,
		}
	}
	if trust != TrustTrusted {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("MCP server %q is untrusted — run /mcp trust %s from an interactive session", srv.name, srv.name),
			Summary: "untrusted",
			IsError: true,
		}
	}
	if err := m.heedRevocation(srv); err != nil {
		return nil, &tools.CallOutput{
			Content: err.Error(),
			Summary: "untrusted",
			IsError: true,
		}
	}
	return srv, nil
}
