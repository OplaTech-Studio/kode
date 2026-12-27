package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// approvalGrants applies a grant ("don't ask again", "allow all edits")
// given in any agent's dialog to the session before the next queued dialog
// shows. That dialog's Recheck then finds the same request from a parallel
// sub-agent allowed and runs it without a second question.
type approvalGrants struct {
	app *app
}

func (a *app) approvalGrants() approvalGrants {
	return approvalGrants{app: a}
}

// authorizer is the asking agent's view of the policy, carried by the tool's ctx.
func (g approvalGrants) authorizer(ctx context.Context) *agent.Authorizer {
	return tools.AgentFromContext(ctx, g.app.Authorizer, nil).Authorizer
}

// saved tells the user when a grant that is in force could not be written down,
// so that the question will come again in the next session.
func (g approvalGrants) saved(err error) {
	if err == nil || errors.Is(err, agent.ErrSubagentCannotWidenPolicy) || g.app.activity == nil {
		return
	}
	g.app.activity.Info(oneLineMax("allowed for this session only, as it could not be saved: "+err.Error(), maxWarningRunes))
}

// grantShell and grantEdits record the answer the way the tools do; a
// read-only sub-agent cannot widen the policy, and its error changes nothing.
func (g approvalGrants) grantShell(ctx context.Context, req ui.ShellPrompt) {
	auth := g.authorizer(ctx)
	if auth == nil {
		return
	}
	if req.CanPersistPrefix && len(req.PersistPrefixes) > 0 {
		g.saved(auth.PersistShellPrefixes(req.PersistPrefixes))
	} else if req.AllowReadDir != "" {
		_ = auth.AllowReadDir(req.AllowReadDir)
	}
}

func (g approvalGrants) grantEdits(ctx context.Context, _ ui.EditPrompt) {
	if auth := g.authorizer(ctx); auth != nil {
		_ = auth.EnableAcceptEdits()
	}
}

func (g approvalGrants) grantWeb(ctx context.Context, req ui.WebPrompt) {
	if auth := g.authorizer(ctx); auth != nil {
		g.saved(auth.PersistWebDomain(req.Domain))
	}
}

func (g approvalGrants) grantMCP(ctx context.Context, req ui.MCPToolPrompt) {
	if auth := g.authorizer(ctx); auth != nil && auth.CanPersistMCPTool() {
		g.saved(auth.PersistMCPTool(req.Tool))
	}
}

// headlessApprover answers approval prompts in -p mode, where no person can:
// every answer is a denial plus one line on stderr naming what was denied and
// how to permit it next time. CanAnswer is true because that denial is a real,
// reported answer, so tools route each ask here instead of refusing silently.
type headlessApprover struct {
	mu sync.Mutex
	w  io.Writer
	// judge may say yes in auto mode; nil never does.
	judge func(ctx context.Context, req ui.Request) (ui.ApprovalResult, bool)
}

func (h *headlessApprover) judged(ctx context.Context, req ui.Request) (ui.ApprovalResult, bool) {
	if h.judge == nil {
		return ui.ApprovalResult{}, false
	}
	return h.judge(ctx, req)
}

const headlessFeedback = "denied automatically: no one can approve in -p mode; the user can rerun with --allow or --permission-mode"

func (h *headlessApprover) CanAnswer() bool { return true }

func (h *headlessApprover) ApproveEdit(_ context.Context, req ui.EditPrompt) (ui.ApprovalResult, error) {
	op := req.Operation
	if op == "" {
		op = "edit_file"
	}
	hint := "rerun with --permission-mode acceptEdits"
	if req.NoAutoEdit {
		// A MEMORY.md pin asks in every mode but auto; only an interactive
		// session or auto mode can pin.
		hint = "pin it from an interactive session or rerun with --permission-mode auto"
	}
	h.notice("denied %s %s (no one can approve in -p mode; %s)", op, oneLine(req.Path), hint)
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveShell(ctx context.Context, req ui.ShellPrompt) (ui.ApprovalResult, error) {
	if res, ok := h.judged(ctx, req.Request()); ok {
		return res, nil
	}
	hint := "rerun with --allow <command prefix>"
	if len(req.PersistPrefixes) > 0 {
		hint = fmt.Sprintf("rerun with --allow %q", req.PersistPrefixes[0])
	}
	h.notice("denied bash: %s (no one can approve in -p mode; %s)", oneLine(req.Command), oneLine(hint))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveExternalRead(ctx context.Context, req ui.ExternalReadPrompt) (ui.ReadScope, error) {
	if res, ok := h.judged(ctx, req.Request()); ok && res.Approved {
		return ui.ReadFileOnly, nil
	} else if ok {
		return ui.ReadDenied, ui.ReadRefusal(res.Feedback)
	}
	h.notice("denied reading %s outside the workspace (no one can approve in -p mode)", oneLine(req.TargetPath))
	// Reads outside ask in every permission mode, so it names no flag to rerun with.
	return ui.ReadDenied, ui.ReadRefusal("denied automatically: no one can approve in -p mode")
}

func (h *headlessApprover) ApproveProjectHooks(_ context.Context, req ui.ProjectHooksPrompt) (bool, error) {
	h.notice("skipped untrusted project hooks in %s (no one can approve in -p mode)", oneLine(req.WorktreeRoot))
	return false, nil
}

func (h *headlessApprover) ApproveRemoteRepo(_ context.Context, req ui.RemoteRepoPrompt) (bool, bool, error) {
	h.notice("skipped remote memory sync for %s (%s not confirmed; confirm once in interactive mode)", oneLine(req.WorktreeRoot), oneLine(req.RemoteRepoKey))
	return false, false, nil
}

func (h *headlessApprover) AskUser(_ context.Context, _ ui.AskPrompt) (ui.AskResult, error) {
	h.notice("skipped interactive ask_user prompt (no one can answer in -p mode)")
	return ui.AskResult{Cancelled: true, Headless: true}, nil
}

func (h *headlessApprover) ApproveWeb(ctx context.Context, req ui.WebPrompt) (ui.ApprovalResult, error) {
	if res, ok := h.judged(ctx, req.Request()); ok {
		return res, nil
	}
	tool := req.Tool
	if tool == "" {
		tool = "web_fetch"
	}
	h.notice("denied %s to %s (no one can approve in -p mode; allow %q in /permissions or permissions.allow_domains)", tool, oneLine(req.Domain), oneLine(req.Domain))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

// attachTools finds the debugger approver by type assertion, so a missing
// method would silently leave debug_start untrusted everywhere.
var (
	_ dap.Approver = (*ui.Prompter)(nil)
	_ dap.Approver = (*headlessApprover)(nil)
)

func (h *headlessApprover) ApproveDebug(_ context.Context, req ui.DebugTrustPrompt) (bool, error) {
	h.notice("skipped untrusted debugger %s (%s) in %s (no one can approve in -p mode; trust once in an interactive session)",
		oneLine(req.Adapter), oneLine(req.Binary), oneLine(req.WorktreeRoot))
	return false, nil
}

func (h *headlessApprover) ApproveDebugStart(_ context.Context, req ui.DebugStartPrompt) (ui.ApprovalResult, error) {
	h.notice("denied debug_start %s %s (no one can approve in -p mode; rerun with --permission-mode auto after trusting the project)",
		oneLine(req.Mode), oneLine(req.Target))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveDebugEval(_ context.Context, req ui.DebugEvalPrompt) (ui.ApprovalResult, error) {
	tool := req.Tool
	if tool == "" {
		tool = "debug_eval"
	}
	h.notice("denied %s %q (no one can approve side-effecting debugger expressions in -p mode)", tool, oneLine(req.Expression))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveMCPTool(ctx context.Context, req ui.MCPToolPrompt) (ui.ApprovalResult, error) {
	if res, ok := h.judged(ctx, req.Request()); ok {
		return res, nil
	}
	h.notice("denied MCP tool %s (no one can approve in -p mode; add it to permissions.allow_mcp_tools or allow it once from an interactive session)", oneLine(req.Tool))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) notice(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, _ = fmt.Fprintf(h.w, "kode: "+format+"\n", args...)
}
