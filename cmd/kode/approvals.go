package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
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

// saved says what kode does not ask any more and where to take that back, or that it
// could not be written down, so that the question will come again in the next session.
func (g approvalGrants) saved(what string, err error) (notice string) {
	switch {
	case errors.Is(err, agent.ErrSubagentCannotWidenPolicy):
		return ""
	case err != nil:
		return oneLineMax("allowed for this session only, as it could not be saved: "+err.Error(), maxWarningRunes)
	}
	return oneLineMax("kode does not ask again in this project for "+what+" · /permissions takes it back", maxWarningRunes)
}

// grantShell and grantEdits record the answer the way the tools do; a
// read-only sub-agent cannot widen the policy, and its error changes nothing.
func (g approvalGrants) grantShell(ctx context.Context, req ui.ShellPrompt) (notice string) {
	auth := g.authorizer(ctx)
	if auth == nil {
		return ""
	}
	if req.Outside {
		if auth.AllowOutside(req.PersistPrefixes) != nil {
			return ""
		}
		return oneLineMax("kode does not ask again for "+req.GrantScope+" · /permissions takes it back", maxWarningRunes)
	}
	if req.CanPersistPrefix && len(req.PersistPrefixes) > 0 {
		what := "`" + strings.Join(req.PersistPrefixes, "`, `") + "` commands, alone or inside a longer one"
		return g.saved(what, auth.PersistShellPrefixes(req.PersistPrefixes))
	}
	if req.AllowReadDir != "" {
		_ = auth.AllowReadDir(req.AllowReadDir)
	}
	return ""
}

func (g approvalGrants) grantEdits(ctx context.Context, _ ui.EditPrompt) {
	if auth := g.authorizer(ctx); auth != nil {
		_ = auth.EnableAcceptEdits()
	}
}

func (g approvalGrants) grantWeb(ctx context.Context, req ui.WebPrompt) (notice string) {
	if auth := g.authorizer(ctx); auth != nil {
		return g.saved(req.Domain, auth.PersistWebDomain(req.Domain))
	}
	return ""
}

func (g approvalGrants) grantMCP(ctx context.Context, req ui.MCPToolPrompt) (notice string) {
	if auth := g.authorizer(ctx); auth != nil && auth.CanPersistMCPTool() {
		return g.saved(req.Tool, auth.PersistMCPTool(req.Tool))
	}
	return ""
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

// withoutPrint is the way on for what only a person can allow.
const withoutPrint = "run kode without -p"

const headlessFeedback = "denied automatically: no one can approve in -p mode; the user can rerun with --allow or --permission-mode"

func (h *headlessApprover) CanAnswer() bool { return true }

func (h *headlessApprover) ApproveEdit(ctx context.Context, req ui.EditPrompt) (ui.ApprovalResult, error) {
	if req.Secret != "" {
		if res, ok := h.judged(ctx, req.Request()); ok {
			return res, nil
		}
	}
	op := req.Operation
	if op == "" {
		op = "edit_file"
	}
	hint := "rerun with --permission-mode acceptEdits"
	switch {
	case req.NoAutoEdit:
		// A MEMORY.md pin asks in every mode but auto; only an interactive
		// session or auto mode can pin.
		hint = "pin it from an interactive session or rerun with --permission-mode auto"
	case req.EveryMode:
		hint = withoutPrint
	case req.Secret != "":
		hint = "your home has credentials or private data there; " + withoutPrint
	}
	h.notice("denied %s %s (no one can approve in -p mode; %s)", op, oneLine(req.Path), hint)
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveShell(ctx context.Context, req ui.ShellPrompt) (ui.ApprovalResult, error) {
	res, ok := h.judged(ctx, req.Request())
	if ok {
		return res, nil
	}
	hint := "rerun with --permission-mode auto, or " + withoutPrint // a command without a prefix is none that a rule can allow
	switch {
	case len(req.PersistPrefixes) > 0:
		hint = "rerun with"
		for _, prefix := range req.PersistPrefixes {
			hint += fmt.Sprintf(" --allow %q", prefix)
		}
	case res.Feedback != "" || forPerson(req.Request()): // auto mode leaves it to a person too
		hint = withoutPrint
	}
	if req.Outside {
		h.notice("denied bash: %s (it needs your yes to run outside the sandbox, and -p asks nobody; "+withoutPrint+")", oneLine(req.Command))
		return ui.ApprovalResult{Choice: ui.ChoiceNo, Feedback: "only a person can let a command out of the sandbox, and in -p mode nobody is asked. Go on without it, and name the command in your answer"}, nil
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
	// Reads outside ask in every permission mode; only a directory of the workspace is open to them,
	// and not even that when the home keeps its secrets there.
	where, hint := "outside the workspace", "--add-dir "+shellQuoted(req.Directory)+" lets kode work there"
	if req.Secret {
		where, hint = "with credentials or private data of yours", withoutPrint
	}
	h.notice("denied reading %s %s (no one can approve in -p mode; %s)", oneLine(req.TargetPath), where, oneLine(hint))
	return ui.ReadDenied, ui.ReadRefusal("denied automatically: no one can approve in -p mode")
}

func (h *headlessApprover) ApproveProjectHooks(_ context.Context, req ui.ProjectHooksPrompt) (bool, error) {
	h.notice("skipped untrusted project hooks in %s (no one can approve in -p mode; trust them once in an interactive session)", oneLine(req.WorktreeRoot))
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
	h.notice("denied %s to %s (no one can approve in -p mode; %s)", tool, oneLine(req.Domain), allowForGood("allow_domains"))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

// attachTools finds the debugger approver by type assertion, so a missing
// method would silently leave debug_start untrusted everywhere.
var (
	_ dap.Approver = (*ui.Prompter)(nil)
	_ dap.Approver = (*headlessApprover)(nil)
)

func (h *headlessApprover) ApproveDebug(_ context.Context, req ui.DebugTrustPrompt) (ui.ApprovalResult, error) {
	h.notice("skipped untrusted debugger %s (%s) in %s (no one can approve in -p mode; trust once in an interactive session)",
		oneLine(req.Adapter), oneLine(req.Binary), oneLine(req.WorktreeRoot))
	return ui.ApprovalResult{Choice: ui.ChoiceNo, Feedback: "denied automatically: no one can trust a debugger in -p mode; go on without it"}, nil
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
	h.notice("denied MCP tool %s (no one can approve in -p mode; %s)", oneLine(req.Tool), allowForGood("allow_mcp_tools"))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

// allowForGood says how the user lets every later run do what this one could not.
func allowForGood(list string) string {
	return "add it to permissions." + list + " in ~/.kode/config.yaml, or answer \"don't ask again\" in an interactive session"
}

func (h *headlessApprover) notice(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, _ = fmt.Fprintf(h.w, "kode: "+format+"\n", args...)
}
