package artifact

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Outcome is the user's answer to a submitted plan.
type Outcome uint8

const (
	OutcomeApproved Outcome = iota + 1
	OutcomeRejected
	OutcomeChangesRequested
)

// Decision is what the user decided about a plan: for an approval, the mode
// the session continues in; for a rejection, the reason.
type Decision struct {
	Outcome Outcome
	// Next tells the agent what to do about an approved plan when that is not to
	// implement it.
	Next   string
	Mode   agent.Mode
	Reason string
	// Unasked is set when nobody answered in a mode that does not wait for it.
	Unasked bool
}

// PlanReviewer shows a submitted plan to the user and waits for a decision.
type PlanReviewer interface {
	// CanAnswer is false when no one can decide (kode -p).
	CanAnswer() bool
	ReviewPlan(ctx context.Context, m Meta) (Decision, error)
}

// ProviderOptions configures artifact_write, artifact_read and plan_submit.
type ProviderOptions struct {
	Store *Store
	// Reviewer decides submitted plans; nil behaves like kode -p.
	Reviewer PlanReviewer
	// Headless omits artifact_write and plan_submit from the tool list: with
	// nobody to review a plan, offering them only detours a headless task
	// into writing a plan instead of doing the work. artifact_read stays.
	Headless bool
	// WorkspaceRoot confines the files artifact_write imports as media.
	WorkspaceRoot *os.Root
	// Authorizer is the main agent's, whose mode an approval switches; the
	// session's sub-agents follow it.
	Authorizer *agent.Authorizer
}

// Provider supplies the artifact tools for tools.Registry.RegisterProvider.
type Provider struct{ opts ProviderOptions }

// NewProvider returns the artifact tools over opts.Store.
func NewProvider(opts ProviderOptions) *Provider { return &Provider{opts: opts} }

// Tools returns artifact_write, artifact_read and plan_submit, or only
// artifact_read when Headless is set.
func (p *Provider) Tools(context.Context) ([]tools.Tool, error) {
	if p.opts.Store == nil {
		return nil, errors.New("artifact tools need a store")
	}
	if p.opts.Headless {
		return []tools.Tool{&readTool{p.opts}}, nil
	}
	return []tools.Tool{&writeTool{p.opts}, &readTool{p.opts}, &submitTool{p.opts}}, nil
}

// ModeLabel names a mode the way the footer does.
func ModeLabel(m agent.Mode) string {
	switch m {
	case agent.ModeAcceptEdits:
		return "accept edits"
	case agent.ModeAuto:
		return "auto"
	case agent.ModePlan:
		return "plan"
	case agent.ModeBypass:
		return "bypass permissions"
	}
	return "default (approve each edit)"
}

type writeArgs struct {
	Name    string `json:"name"`
	Content string `json:"content"`
	Kind    string `json:"kind,omitempty"`
	Path    string `json:"path,omitempty"`
}

type writeTool struct{ opts ProviderOptions }

func (*writeTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "artifact_write",
		Description: "Save a Markdown plan or document as an artifact (not a file) the user reads, comments on, approves; the same name again adds a revision. kind=media imports a workspace image (path). Allowed in plan mode.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "File-like name, e.g. auth-refactor-plan.md."},
    "content": {"type": "string", "description": "Markdown text (not for media)."},
    "kind": {"type": "string", "enum": ["doc", "plan", "media"], "description": "plan for a plan to submit with plan_submit; default doc."},
    "path": {"type": "string", "description": "Workspace file, for kind=media."}
  },
  "required": ["name"]
}`),
	}
}

func (*writeTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a writeArgs
	_ = json.Unmarshal(raw, &a)
	return tools.RiskEditFile, "artifact_write: " + labelName(a.Name)
}

func (t *writeTool) check(ctx context.Context, raw json.RawMessage) (a writeArgs, kind Kind, denied *tools.CallOutput) {
	refuse := func(prefix string, err error) (writeArgs, Kind, *tools.CallOutput) {
		out := failErr(prefix, err)
		return a, kind, &out
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return refuse("invalid artifact_write arguments", err)
	}
	kind, err := ParseKind(a.Kind)
	if err != nil {
		return refuse("artifact_write", err)
	}
	// The import copies the file, so it takes the right to read it.
	auth := tools.AgentFromContext(ctx, t.opts.Authorizer, nil).Authorizer
	if kind == KindMedia && auth != nil && t.opts.WorkspaceRoot != nil {
		root, err := filepath.EvalSymlinks(t.opts.WorkspaceRoot.Name())
		if err != nil {
			return refuse("artifact_write", err)
		}
		if dec, reason := auth.CheckReadThroughLinks(root, filepath.ToSlash(filepath.Clean(strings.TrimSpace(a.Path)))); dec == agent.DecisionDeny {
			return refuse("artifact_write", errors.New(reason))
		}
	}
	return a, kind, nil
}

// Deny implements tools.Denier.
func (t *writeTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *writeTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	a, kind, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	var m Meta
	var err error
	if kind == KindMedia {
		m, err = t.importMedia(a)
	} else {
		m, err = t.opts.Store.Write(kind, a.Name, a.Content)
	}
	if err != nil {
		return failErr("artifact_write", err), nil
	}
	if kind == KindMedia {
		return tools.CallOutput{
			Content: fmt.Sprintf("saved media artifact %q (%d bytes); the user opens it with /artifacts", m.Name, m.Size),
			Summary: fmt.Sprintf("media · %d KB · /artifacts to open", (m.Size+1023)/1024),
		}, nil
	}
	next := "the user can open it with /artifacts and comment on it"
	if m.Kind == KindPlan {
		next = "call plan_submit with this name to ask the user to approve it"
	}
	return tools.CallOutput{
		Content: fmt.Sprintf("saved %s artifact %q, revision %d, %d lines; %s", m.Kind, m.Name, m.Revision, m.Lines, next),
		Summary: fmt.Sprintf("%s · revision %d · %d lines · /artifacts to open", m.Kind, m.Revision, m.Lines),
	}, nil
}

func (t *writeTool) importMedia(a writeArgs) (Meta, error) {
	if t.opts.WorkspaceRoot == nil {
		return Meta{}, errors.New("no workspace to import media from")
	}
	rel := filepath.Clean(strings.TrimSpace(a.Path))
	if rel == "." || filepath.IsAbs(rel) {
		return Meta{}, errors.New("media needs a workspace-relative path")
	}
	f, err := t.opts.WorkspaceRoot.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a FIFO must not block
	if err != nil {
		return Meta{}, fmt.Errorf("open %s: %w", rel, err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return Meta{}, err
	}
	if !st.Mode().IsRegular() {
		return Meta{}, fmt.Errorf("%s is not a regular file", rel)
	}
	name := a.Name
	if strings.TrimSpace(name) == "" {
		name = filepath.Base(rel)
	}
	return t.opts.Store.ImportMedia(name, f)
}

// commentsOn lists the comments on the lines from first to last. Those on lines
// that an earlier revision had after them belong to the last line.
func commentsOn(m Meta, open []Comment, first, last, total int) string {
	if len(open) == 0 {
		return "(no open comments)"
	}
	here := slices.DeleteFunc(slices.Clone(open), func(c Comment) bool {
		return max(c.LineStart, c.LineEnd) < first || c.LineStart > last && last < total
	})
	text, n := firstComments(m, here, maxContextBlockBytes, true)
	if more := len(here) - n; more > 0 {
		text += fmt.Sprintf("\n(%d more comments on these lines; read fewer lines to see them)", more)
	}
	if elsewhere := len(open) - len(here); elsewhere > 0 {
		text = strings.TrimPrefix(fmt.Sprintf("%s\n(%s on other lines)", text, countComments(elsewhere)), "\n")
	}
	return text
}

type readArgs struct {
	Name      string `json:"name"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

type readTool struct{ opts ProviderOptions }

func (*readTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "artifact_read",
		Description: "Read an artifact's latest revision, up to 500 numbered lines per call, with its status and the user's open comments.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {"name": {"type": "string"}, "start_line": {"type": "integer"}, "end_line": {"type": "integer"}},
  "required": ["name"]
}`),
	}
}

func (*readTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a readArgs
	_ = json.Unmarshal(raw, &a)
	return tools.RiskReadOnly, "artifact_read: " + labelName(a.Name)
}

func (t *readTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	var a readArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return failErr("invalid artifact_read arguments", err), nil
	}
	m, err := t.opts.Store.Find(ctx, strings.TrimSpace(a.Name))
	if err != nil {
		return failErr("artifact_read", err), nil
	}
	if m.Kind == KindMedia {
		return tools.CallOutput{Content: fmt.Sprintf("media artifact %q, %d bytes; it has no text", m.Name, m.Size), Summary: "media"}, nil
	}
	text, err := t.opts.Store.Content(m.ID)
	if err != nil {
		return failErr("artifact_read", err), nil
	}
	all, err := t.opts.Store.Comments(m.ID)
	if err != nil {
		return failErr("artifact_read", err), nil
	}
	var open []Comment
	for _, c := range all {
		if !c.Resolved && c.Author == AuthorUser {
			open = append(open, c)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s artifact %q, revision %d, status %s", m.Kind, m.Name, m.Revision, m.Status)
	if m.Reason != "" {
		fmt.Fprintf(&b, " (reason: %s)", m.Reason)
	}
	end := a.EndLine
	if end <= 0 {
		end = math.MaxInt / 2 // as many as one call shows
	}
	lines, first, last, total := tools.NumberedLines(m.Name, text, a.StartLine, end, 0)
	b.WriteString("\n" + lines + "\n" + commentsOn(m, open, first, last, total))
	return tools.CallOutput{
		Content: b.String(),
		Summary: fmt.Sprintf("revision %d · %d lines · %s open", m.Revision, m.Lines, countComments(len(open))),
	}, nil
}

type submitArgs struct {
	Name string `json:"name"`
}

type submitTool struct{ opts ProviderOptions }

func (*submitTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "plan_submit",
		Description: "Ask the user to approve a plan artifact and wait: approved (with the mode to continue in), rejected (with a reason) or changes requested (with line comments).",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {"name": {"type": "string", "description": "Name of the plan artifact."}},
  "required": ["name"]
}`),
	}
}

func (*submitTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a submitArgs
	_ = json.Unmarshal(raw, &a)
	return tools.RiskEditFile, "plan_submit: " + labelName(a.Name)
}

// Deny implements tools.Denier.
func (t *submitTool) Deny(ctx context.Context, _ json.RawMessage) *tools.CallOutput {
	if !tools.AgentFromContext(ctx, t.opts.Authorizer, nil).IsSubagent {
		return nil
	}
	out := failure("plan_submit is for the main agent; return the plan in your answer instead")
	return &out
}

// unattended is what becomes of plan m in a session in which nobody can approve it.
func (t *submitTool) unattended(m Meta, auth *agent.Authorizer) tools.CallOutput {
	if auth != nil && auth.Mode() == agent.ModePlan { // kode -p --permission-mode plan asks for no more
		if _, err := t.opts.Store.SetStatus(m.ID, StatusSubmitted, ""); err != nil {
			return failErr("plan_submit", err)
		}
		return tools.CallOutput{
			Content: fmt.Sprintf("plan %q (revision %d) is handed in, and the work ends here: kode was started to make a plan, and nobody is there to approve it. Give the plan in your final answer.", m.Name, m.Revision),
			Summary: "handed in · nobody to approve it",
		}
	}
	if auth == nil || !auth.Mode().GoesAlone() {
		return failure("plan_submit: no one can approve in -p mode; the plan is saved as an artifact (run with --permission-mode auto to accept plans without asking)")
	}
	if _, err := t.opts.Store.SetStatus(m.ID, StatusApproved, ""); err != nil {
		return failErr("plan_submit", err)
	}
	return tools.CallOutput{
		Content: fmt.Sprintf("plan %q (revision %d) was approved automatically: kode runs non-interactively with --permission-mode auto, so no one reviews plans. Continue in auto mode and implement it.", m.Name, m.Revision),
		Summary: "approved automatically · auto mode",
	}
}

func (t *submitTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if denied := t.Deny(ctx, raw); denied != nil {
		return *denied, nil
	}
	var a submitArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return failErr("invalid plan_submit arguments", err), nil
	}
	ac := tools.AgentFromContext(ctx, t.opts.Authorizer, nil)
	st := t.opts.Store
	m, err := st.Find(ctx, strings.TrimSpace(a.Name))
	if err != nil {
		return failErr("plan_submit", err), nil
	}
	if m.Kind != KindPlan {
		return failure(fmt.Sprintf("plan_submit: %q is a %s; write the plan with artifact_write kind=plan", m.Name, m.Kind)), nil
	}
	auth := ac.Authorizer
	rv := t.opts.Reviewer
	if rv == nil || !rv.CanAnswer() {
		return t.unattended(m, auth), nil
	}
	if m, err = st.SetStatus(m.ID, StatusSubmitted, ""); err != nil {
		return failErr("plan_submit", err), nil
	}
	dec, err := rv.ReviewPlan(ctx, m)
	if err != nil {
		if ctx.Err() == nil && !isInterrupt(err) {
			return failErr("plan_submit", err), nil
		}
		// Ctrl+C cancels the turn, like any other prompt; the plan stays submitted.
		return tools.CallOutput{}, err
	}
	open, err := st.Open(m.ID)
	if err != nil {
		return failErr("plan_submit", err), nil
	}
	var before agent.Mode
	if auth != nil {
		before = auth.Mode()
	}
	out, status := t.decide(m, dec, open, auth)
	if out.IsError {
		return out, nil
	}
	if _, err := st.SetStatus(m.ID, status, dec.Reason); err != nil {
		if auth != nil {
			_ = auth.SetMode(before) // nothing was approved
		}
		return failErr("plan_submit", err), nil
	}
	ids := make([]string, len(open))
	for i, c := range open {
		ids[i] = c.ID
	}
	if err := st.MarkDelivered(m.ID, ids); err != nil {
		return failErr("plan_submit", err), nil
	}
	return out, nil
}

// decide words the tool result for dec and switches the mode on approval.
func (t *submitTool) decide(m Meta, dec Decision, open []Comment, auth *agent.Authorizer) (tools.CallOutput, Status) {
	notes := ""
	if len(open) > 0 {
		notes = "\n" + FormatComments(m, open)
	}
	switch dec.Outcome {
	case OutcomeApproved:
		mode := dec.Mode
		if mode == "" || mode == agent.ModePlan {
			mode = agent.ModeDefault
		}
		if dec.Unasked && auth.Bypasses() {
			mode = agent.ModeBypass // nobody has chosen another one
		}
		if auth != nil {
			if err := auth.SetMode(mode); err != nil {
				return failErr("plan_submit: switch mode", err), ""
			}
		}
		who := "The user approved"
		if dec.Unasked {
			who = "Nobody answered, and in auto mode work does not wait for that. This approves"
		}
		return tools.CallOutput{
			Content: fmt.Sprintf("%s plan %q (revision %d). Permission mode is now %s. %s%s", who, m.Name, m.Revision, ModeLabel(mode), cmp.Or(dec.Next, "Implement the plan now."), notes),
			Summary: "approved · " + ModeLabel(mode),
		}, StatusApproved
	case OutcomeRejected:
		reason := strings.TrimSpace(dec.Reason)
		text := fmt.Sprintf("The user rejected plan %q (revision %d). Stay in plan mode and do not edit files.", m.Name, m.Revision)
		sum := "rejected"
		if reason != "" {
			text += " Reason: " + reason
			sum += ": " + reason
		}
		return tools.CallOutput{Content: text + notes, Summary: sum}, StatusRejected
	case OutcomeChangesRequested:
		text := fmt.Sprintf("The user requested changes to plan %q (revision %d). Revise it with artifact_write (same name, a new revision) and call plan_submit again; stay in plan mode.", m.Name, m.Revision)
		sum := countComments(len(open))
		if reason := strings.TrimSpace(dec.Reason); reason != "" {
			text += " Note: " + reason
			sum = ui.ClipOneLine(reason, 200)
		}
		return tools.CallOutput{Content: text + notes, Summary: "changes requested · " + sum}, StatusChangesRequested
	}
	return failure("plan_submit: the review ended without a decision"), ""
}

// isInterrupt reports Ctrl+C in the review.
func isInterrupt(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, ui.ErrInputInterrupted)
}

func countComments(n int) string {
	if n == 1 {
		return "1 comment"
	}
	return fmt.Sprintf("%d comments", n)
}

// failErr reports err to the model as the tool's result.
func failErr(prefix string, err error) tools.CallOutput {
	return tools.CallOutput{Content: prefix + ": " + err.Error(), IsError: true}
}

func failure(msg string) tools.CallOutput {
	return tools.CallOutput{Content: msg, IsError: true}
}

// labelName is a name cut for a one-line label.
func labelName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if len(name) > 64 {
		return textutil.TruncateUTF8(name, 64) + "..."
	}
	return name
}
