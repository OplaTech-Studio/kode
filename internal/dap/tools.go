package dap

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Provider exposes kode's DAP debugger tools as a tools.Provider.
type Provider struct {
	manager *Manager
}

// NewProvider wraps mgr as a tools.Provider for Registry.RegisterProvider.
func NewProvider(mgr *Manager) *Provider {
	return &Provider{manager: mgr}
}

// Tools returns the debug_* tools.
func (p *Provider) Tools(_ context.Context) ([]tools.Tool, error) {
	return []tools.Tool{
		&debugStartTool{gate{p.manager, "debug_start"}},
		&debugAttachTool{gate{p.manager, "debug_attach"}},
		&debugBreakTool{gate{p.manager, "debug_break"}},
		&debugContinueTool{gate{p.manager, "debug_continue"}},
		&debugStepTool{gate{p.manager, "debug_step"}},
		&debugStackTool{gate{p.manager, "debug_stack"}},
		&debugEvalTool{gate{p.manager, "debug_eval"}},
		&debugStopTool{gate{p.manager, "debug_stop"}},
	}, nil
}

// gate refuses a tool in the modes that have no debugger.
type gate struct {
	mgr  *Manager
	name string
}

// Deny implements tools.Denier.
func (g gate) Deny(ctx context.Context, _ json.RawMessage) *tools.CallOutput {
	return g.mgr.refusal(ctx, g.name)
}

type debugStartArgs struct {
	Program string   `json:"program,omitempty"`
	Test    string   `json:"test,omitempty"`
	Args    []string `json:"args,omitempty"`
}

type debugBreakArgs struct {
	Action     string   `json:"action,omitempty"`
	File       string   `json:"file,omitempty"`
	Line       int      `json:"line,omitempty"`
	Condition  string   `json:"condition,omitempty"`
	Log        string   `json:"log,omitempty"`
	Exceptions []string `json:"exceptions,omitempty"`
}

type debugContinueArgs struct{}

type debugStepArgs struct {
	Kind string `json:"kind"`
}

type debugStackArgs struct{}

type debugEvalArgs struct {
	Expr  string `json:"expr"`
	Frame *int   `json:"frame,omitempty"`
}

type debugStopArgs struct{}

func decodeStrictArgs[T any](raw json.RawMessage, toolName string) (T, *tools.CallOutput) {
	var parsed T
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		trimmed = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return parsed, &tools.CallOutput{
			Content: fmt.Sprintf("invalid %s arguments: %s", toolName, ui.TermSafe(err.Error())),
			Summary: "invalid arguments",
			IsError: true,
		}
	}
	var trailing any
	if dec.Decode(&trailing) == nil {
		return parsed, &tools.CallOutput{
			Content: fmt.Sprintf("invalid %s arguments: unexpected trailing JSON data", toolName),
			Summary: "invalid arguments",
			IsError: true,
		}
	}
	return parsed, nil
}

func compactLabelTarget(s string, maxLen int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	s = ui.TermSafe(s)
	if cut := textutil.TruncateUTF8(s, maxLen); cut != s {
		return cut + "..."
	}
	return s
}

type debugStartTool struct{ gate }

func (t *debugStartTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "debug_start",
		Description: "Run a workspace program or test under its debugger (Go, Python, JavaScript/TypeScript, native binary) until the first breakpoint, uncaught exception or exit.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "program": {
      "type": "string",
      "description": "Go package directory, .py, .js or .ts file, or compiled binary with debug information."
    },
    "test": {
      "type": "string",
      "description": "Instead of program: Go package directory (select with -test.run in args), pytest path, or node:test file."
    },
    "args": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Arguments of the program or test run."
    }
  },
  "additionalProperties": false
}`),
	}
}

func (t *debugStartTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a debugStartArgs
	_ = json.Unmarshal(raw, &a)
	target := strings.TrimSpace(a.Program)
	if target == "" && strings.TrimSpace(a.Test) != "" {
		target = "test " + strings.TrimSpace(a.Test)
	}
	if len(a.Args) > 0 {
		target = strings.TrimSpace(target + " " + strings.Join(a.Args, " "))
	}
	target = compactLabelTarget(target, 72)
	if target == "" {
		return tools.RiskExecShell, "debug_start"
	}
	return tools.RiskExecShell, "debug_start: " + target
}

// Deny implements tools.Denier.
func (t *debugStartTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	args, denied := decodeStrictArgs[debugStartArgs](raw, t.name)
	if denied != nil {
		return denied
	}
	_, denied, err := t.mgr.planStart(ctx, StartRequest(args))
	return cmp.Or(denied, refusedTarget(t.name, err))
}

// refusedTarget is the refusal for err, a problem with the target of a call. A
// file that is not there is none yet: a hook may be what builds it.
func refusedTarget(toolName string, err error) *tools.CallOutput {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	out := errorOutput(toolName + ": " + ui.TermSafe(err.Error()))
	return &out
}

func (t *debugStartTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, bad := decodeStrictArgs[debugStartArgs](raw, "debug_start")
	if bad != nil {
		return *bad, nil
	}
	out, err := t.mgr.Start(ctx, StartRequest(args))
	return t.mgr.explainOffline(out), err
}

type debugAttachTool struct{ gate }

type debugAttachArgs struct {
	PID int `json:"pid"`
}

func (t *debugAttachTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "debug_attach",
		Description: "Debug a running Go or native process of the user and pause it at once. The user is asked every time. debug_stop lets it go on.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": { "pid": { "type": "integer" } },
  "required": ["pid"],
  "additionalProperties": false
}`),
	}
}

func (t *debugAttachTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a debugAttachArgs
	_ = json.Unmarshal(raw, &a)
	return tools.RiskExecShell, fmt.Sprintf("debug_attach: %d", a.PID)
}

func (t *debugAttachTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, bad := decodeStrictArgs[debugAttachArgs](raw, "debug_attach")
	if bad != nil {
		return *bad, nil
	}
	return t.mgr.Attach(ctx, args.PID)
}

type debugBreakTool struct{ gate }

func (t *debugBreakTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "debug_break",
		Description: "Set, remove or list breakpoints, or choose the exceptions that pause. Works before debug_start (queued) and during a session.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": ["set", "remove", "list", "exceptions"],
      "description": "Default set. remove without line takes all of file, without file all."
    },
    "file": { "type": "string", "description": "Workspace file." },
    "line": { "type": "integer", "description": "1-based." },
    "condition": { "type": "string", "description": "Pause only when true." },
    "log": { "type": "string", "description": "Print this instead of pausing; {expr} is evaluated." },
    "exceptions": {
      "type": "array",
      "items": { "type": "string" },
      "description": "For action exceptions: the adapter's filter names, as list shows them."
    }
  },
  "additionalProperties": false
}`),
	}
}

func (t *debugBreakTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a debugBreakArgs
	_ = json.Unmarshal(raw, &a)
	bp := BreakpointInfo{File: compactLabelTarget(a.File, 56), Line: a.Line, Condition: compactLabelTarget(a.Condition, 32), Log: compactLabelTarget(a.Log, 32)}
	label := bp.String()
	switch {
	case a.Action == "exceptions":
		label = compactLabelTarget("exceptions "+strings.Join(a.Exceptions, ", "), 72)
	case a.Action != "" && a.Action != "set":
		label = compactLabelTarget(a.Action, 16)
		if a.File != "" {
			label += " " + bp.File
		}
		if a.Line != 0 {
			label += fmt.Sprintf(":%d", a.Line)
		}
	}
	return tools.RiskExecShell, "debug_break: " + label
}

// Deny implements tools.Denier.
func (t *debugBreakTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	if denied := t.gate.Deny(ctx, raw); denied != nil {
		return denied
	}
	args, denied := decodeStrictArgs[debugBreakArgs](raw, t.name)
	if denied != nil || args.File == "" || args.Action == "remove" {
		return denied
	}
	_, _, err := t.mgr.resolveTargetPath(ctx, args.File)
	return refusedTarget(t.name, err)
}

func (t *debugBreakTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, bad := decodeStrictArgs[debugBreakArgs](raw, "debug_break")
	if bad != nil {
		return *bad, nil
	}
	return t.mgr.Break(ctx, BreakRequest(args))
}

type debugContinueTool struct{ gate }

func (t *debugContinueTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "debug_continue",
		Description: "Resume execution of a paused debug session until the next breakpoint or program exit.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {},
  "additionalProperties": false
}`),
	}
}

func (t *debugContinueTool) Risk(_ json.RawMessage) (tools.RiskLevel, string) {
	return tools.RiskExecShell, "debug_continue"
}

func (t *debugContinueTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if _, bad := decodeStrictArgs[debugContinueArgs](raw, "debug_continue"); bad != nil {
		return *bad, nil
	}
	out, err := t.mgr.Continue(ctx)
	return t.mgr.explainOffline(out), err
}

type debugStepTool struct{ gate }

func (t *debugStepTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "debug_step",
		Description: "Step execution of a paused debug session by one source line (over, in, or out).",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "kind": {
      "type": "string",
      "enum": ["over", "in", "out"],
      "description": "Step mode: over (next line), in (enter call), or out (finish current function)."
    }
  },
  "required": ["kind"],
  "additionalProperties": false
}`),
	}
}

func (t *debugStepTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a debugStepArgs
	_ = json.Unmarshal(raw, &a)
	k := compactLabelTarget(a.Kind, 16)
	if k == "" {
		return tools.RiskExecShell, "debug_step"
	}
	return tools.RiskExecShell, "debug_step: " + k
}

func (t *debugStepTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, bad := decodeStrictArgs[debugStepArgs](raw, "debug_step")
	if bad != nil {
		return *bad, nil
	}
	return t.mgr.Step(ctx, args.Kind)
}

type debugStackTool struct{ gate }

func (t *debugStackTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "debug_stack",
		Description: "Inspect the current stack trace and top-frame local variables of a paused debug session.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {},
  "additionalProperties": false
}`),
	}
}

func (t *debugStackTool) Risk(_ json.RawMessage) (tools.RiskLevel, string) {
	return tools.RiskExecShell, "debug_stack"
}

func (t *debugStackTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if _, bad := decodeStrictArgs[debugStackArgs](raw, "debug_stack"); bad != nil {
		return *bad, nil
	}
	return t.mgr.Stack(ctx)
}

type debugEvalTool struct{ gate }

func (t *debugEvalTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "debug_eval",
		Description: "Evaluate an expression in a frame of a paused debug session.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "expr": {
      "type": "string",
      "description": "Expression to evaluate in the paused target."
    },
    "frame": {
      "type": "integer",
      "description": "Number of a frame in the stack (default: the one whose locals were shown)."
    }
  },
  "required": ["expr"],
  "additionalProperties": false
}`),
	}
}

func (t *debugEvalTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a debugEvalArgs
	_ = json.Unmarshal(raw, &a)
	expr := compactLabelTarget(a.Expr, 64)
	if expr == "" {
		return tools.RiskExecShell, "debug_eval"
	}
	return tools.RiskExecShell, "debug_eval: " + expr
}

func (t *debugEvalTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, bad := decodeStrictArgs[debugEvalArgs](raw, "debug_eval")
	if bad != nil {
		return *bad, nil
	}
	return t.mgr.Eval(ctx, EvalRequest(args))
}

type debugStopTool struct{ gate }

func (t *debugStopTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "debug_stop",
		Description: "Disconnect the active debug session and terminate the debug adapter and debuggee process group.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {},
  "additionalProperties": false
}`),
	}
}

func (t *debugStopTool) Risk(_ json.RawMessage) (tools.RiskLevel, string) {
	return tools.RiskExecShell, "debug_stop"
}

func (t *debugStopTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if _, bad := decodeStrictArgs[debugStopArgs](raw, "debug_stop"); bad != nil {
		return *bad, nil
	}
	return t.mgr.StopTool(ctx)
}
