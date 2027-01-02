package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const maxRiskLabelRunes = 96

// Provider exposes kode's built-in CDP browser tools to tools.Registry.
type Provider struct {
	mgr *Manager
}

// NewProvider returns a tools.Provider backed by mgr.
func NewProvider(mgr *Manager) *Provider {
	return &Provider{mgr: mgr}
}

// Tools returns the browser_* tools.
func (p *Provider) Tools(_ context.Context) ([]tools.Tool, error) {
	if p == nil || p.mgr == nil {
		return nil, errors.New("browser tools require a manager")
	}
	return []tools.Tool{
		&openTool{gate{p.mgr, "browser_open"}},
		&snapshotTool{gate{p.mgr, "browser_snapshot"}},
		&clickTool{gate{p.mgr, "browser_click"}},
		&typeTool{gate{p.mgr, "browser_type"}},
		&actTool{gate{p.mgr, "browser_act"}},
		&screenshotTool{gate{p.mgr, "browser_screenshot"}},
		&consoleTool{gate{p.mgr, "browser_console"}},
		&closeTool{gate{p.mgr, "browser_close"}},
	}, nil
}

// gate refuses a tool in the modes that have no browser.
type gate struct {
	mgr  *Manager
	name string
}

// Deny implements tools.Denier.
func (g gate) Deny(ctx context.Context, _ json.RawMessage) *tools.CallOutput {
	return g.mgr.checkModeAllowed(tools.AgentFromContext(ctx, g.mgr.opts.Authorizer, nil), g.name)
}

type openArgs struct {
	URL    string `json:"url"`
	NewTab bool   `json:"new_tab,omitempty"`
}

type openTool struct{ gate }

func (*openTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "browser_open",
		Description: "Open a web page in an isolated headless Chrome session over HTTPS (or HTTP on an explicitly allowed loopback target), enforcing per-domain network permissions.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "url": {
      "type": "string",
      "description": "Absolute HTTPS URL to open; HTTP only on this machine, such as http://127.0.0.1:8080. Or a file of the workspace, such as site/index.html."
    },
    "new_tab": {"type": "boolean", "description": "Keep the current page open and use a new tab."}
  },
  "required": ["url"]
}`),
	}
}

func (*openTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a openArgs
	_ = json.Unmarshal(raw, &a)
	safe := ui.ClipOneLine(httpclient.RedactURL(a.URL), maxRiskLabelRunes)
	if safe == "" {
		return tools.RiskExecShell, "browser_open"
	}
	return tools.RiskExecShell, "browser_open: " + safe
}

func (t *openTool) check(ctx context.Context, raw json.RawMessage) (args openArgs, ac tools.AgentContext, denied *tools.CallOutput) {
	ac = tools.AgentFromContext(ctx, t.mgr.opts.Authorizer, nil)
	if denied = t.gate.Deny(ctx, raw); denied != nil {
		return args, ac, denied
	}
	if args, denied = decodeStrictArgs[openArgs](raw, t.name); denied != nil {
		t.mgr.markNoTab(ac.Name)
		return args, ac, denied
	}
	if args.URL = strings.TrimSpace(args.URL); args.URL == "" {
		t.mgr.markNoTab(ac.Name)
		return args, ac, &tools.CallOutput{Content: "browser_open: url is required", Summary: "missing url", IsError: true}
	}
	address, err := t.mgr.fileAddress(args.URL)
	if err == nil {
		args.URL = address
		err = t.mgr.refusedAddress(ac, t.name, address)
	}
	if err != nil {
		t.mgr.markNoTab(ac.Name)
		out, _ := blockedResult(ctx, t.name, "browser_open blocked", err)
		return args, ac, &out
	}
	return args, ac, nil
}

// Deny implements tools.Denier.
func (t *openTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *openTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	args, ac, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	return t.mgr.Open(ctx, ac, args.URL, args.NewTab)
}

type snapshotTool struct{ gate }

func (*snapshotTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "browser_snapshot",
		Description: "Read the current browser page's accessibility tree with element refs (e1, e2, ...) for clicking and typing, tagged as untrusted external content.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}
}

func (*snapshotTool) Risk(json.RawMessage) (tools.RiskLevel, string) {
	return tools.RiskExecShell, "browser_snapshot"
}

func (t *snapshotTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if argErr := verifyEmptyArgs(raw, "browser_snapshot"); argErr != nil {
		return *argErr, nil
	}
	ac := tools.AgentFromContext(ctx, t.mgr.opts.Authorizer, nil)
	return t.mgr.Snapshot(ctx, ac)
}

type clickArgs struct {
	Ref string `json:"ref"`
}

type clickTool struct{ gate }

func (*clickTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "browser_click",
		Description: "Click an interactive element ref (such as e1) from the latest browser_snapshot.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "ref": {
      "type": "string",
      "description": "Element reference from the latest browser_snapshot (e.g. e1)."
    }
  },
  "required": ["ref"]
}`),
	}
}

func (*clickTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a clickArgs
	_ = json.Unmarshal(raw, &a)
	ref := ui.ClipOneLine(a.Ref, 24)
	if ref == "" {
		return tools.RiskExecShell, "browser_click"
	}
	return tools.RiskExecShell, "browser_click: " + ref
}

func (t *clickTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	args, argErr := decodeStrictArgs[clickArgs](raw, "browser_click")
	if argErr != nil {
		return *argErr, nil
	}
	ac := tools.AgentFromContext(ctx, t.mgr.opts.Authorizer, nil)
	return t.mgr.Click(ctx, ac, args.Ref)
}

type typeArgs struct {
	Ref    string `json:"ref"`
	Text   string `json:"text"`
	Submit bool   `json:"submit,omitempty"`
}

type typeTool struct{ gate }

func (*typeTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "browser_type",
		Description: "Focus an input element ref from browser_snapshot, type text into it, and optionally press Enter to submit.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "ref": {
      "type": "string",
      "description": "Input element reference from the latest browser_snapshot (e.g. e2)."
    },
    "text": {
      "type": "string",
      "description": "Text to insert, for a date like 2026-12-31."
    },
    "submit": {
      "type": "boolean",
      "description": "Press Enter after inserting text."
    }
  },
  "required": ["ref", "text"]
}`),
	}
}

func (*typeTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a typeArgs
	_ = json.Unmarshal(raw, &a)
	// Never include typed text in status labels.
	ref := ui.ClipOneLine(a.Ref, 24)
	if ref == "" {
		return tools.RiskExecShell, "browser_type"
	}
	return tools.RiskExecShell, "browser_type: " + ref
}

func (t *typeTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	args, argErr := decodeStrictArgs[typeArgs](raw, "browser_type")
	if argErr != nil {
		return *argErr, nil
	}
	ac := tools.AgentFromContext(ctx, t.mgr.opts.Authorizer, nil)
	return t.mgr.Type(ctx, ac, args.Ref, args.Text, args.Submit)
}

type actTool struct{ gate }

func (*actTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "browser_act",
		Description: "Scroll, press a key, pick an option of a select list, hover, wait for text, go back or forward, reload, resize the viewport or switch the color scheme on the open page, or change or close a tab.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["scroll", "press_key", "select", "hover", "wait_for", "back", "forward", "reload", "resize", "color_scheme", "tab", "close_tab"]},
    "ref": {
      "type": "string",
      "description": "Element reference from the latest browser_snapshot: required for select and hover; scroll and press_key act on the page without it."
    },
    "value": {
      "type": "string",
      "description": "scroll: down (default), up, top or bottom. press_key: a key such as Escape or Control+a. select: the option's text. wait_for: the text. resize: such as 390x844. color_scheme: light or dark. tab, close_tab: the tab number; tab without one lists the tabs."
    }
  },
  "required": ["action"]
}`),
	}
}

func (*actTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a actArgs
	_ = json.Unmarshal(raw, &a)
	// Never include the value: a key or an option may be part of a secret.
	what := strings.TrimSpace(ui.ClipOneLine(a.Action, 24) + " " + ui.ClipOneLine(a.Ref, 24))
	if what == "" {
		return tools.RiskExecShell, "browser_act"
	}
	return tools.RiskExecShell, "browser_act: " + what
}

func (t *actTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	args, argErr := decodeStrictArgs[actArgs](raw, "browser_act")
	if argErr != nil {
		return *argErr, nil
	}
	return t.mgr.Act(ctx, tools.AgentFromContext(ctx, t.mgr.opts.Authorizer, nil), args)
}

type screenshotTool struct{ gate }

type screenshotArgs struct {
	Path string `json:"path"`
}

func (*screenshotTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "browser_screenshot",
		Description: "See the current browser viewport as a picture, which is also stored for the user (/artifacts).",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Save it as this .png file of the project too."}}}`),
	}
}

func (*screenshotTool) Risk(json.RawMessage) (tools.RiskLevel, string) {
	return tools.RiskExecShell, "browser_screenshot"
}

func (t *screenshotTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	args, argErr := decodeStrictArgs[screenshotArgs](raw, "browser_screenshot")
	if argErr != nil {
		return *argErr, nil
	}
	return t.mgr.Screenshot(ctx, tools.AgentFromContext(ctx, t.mgr.opts.Authorizer, nil), strings.TrimSpace(args.Path))
}

type consoleTool struct{ gate }

func (*consoleTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "browser_console",
		Description: "Read recent browser console messages, JavaScript exceptions, and failed network requests, or the requests of the page with their headers and bodies, tagged as untrusted external content.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"request":{"type":"string","description":"list, or the number of one in that list for its details"}}}`),
	}
}

func (*consoleTool) Risk(json.RawMessage) (tools.RiskLevel, string) {
	return tools.RiskExecShell, "browser_console"
}

func (t *consoleTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	args, argErr := decodeStrictArgs[struct {
		Request string `json:"request"`
	}](raw, "browser_console")
	if argErr != nil {
		return *argErr, nil
	}
	return t.mgr.Console(ctx, tools.AgentFromContext(ctx, t.mgr.opts.Authorizer, nil), args.Request)
}

type closeTool struct{ gate }

func (*closeTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "browser_close",
		Description: "Close the headless browser session, terminate its process group, and delete its temporary profile directory.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}
}

func (*closeTool) Risk(json.RawMessage) (tools.RiskLevel, string) {
	return tools.RiskExecShell, "browser_close"
}

func (t *closeTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if argErr := verifyEmptyArgs(raw, "browser_close"); argErr != nil {
		return *argErr, nil
	}
	ac := tools.AgentFromContext(ctx, t.mgr.opts.Authorizer, nil)
	return t.mgr.CloseTool(ctx, ac)
}

func decodeStrictArgs[T any](raw json.RawMessage, toolName string) (T, *tools.CallOutput) {
	var parsed T
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return parsed, &tools.CallOutput{
			Content: "invalid " + toolName + " arguments: " + ui.ClipOneLine(strings.TrimPrefix(err.Error(), "json: "), 160),
			Summary: "invalid arguments",
			IsError: true,
		}
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return parsed, &tools.CallOutput{
			Content: "invalid " + toolName + " arguments: unexpected trailing JSON data",
			Summary: "invalid arguments",
			IsError: true,
		}
	}
	return parsed, nil
}

func verifyEmptyArgs(raw json.RawMessage, toolName string) *tools.CallOutput {
	_, errOut := decodeStrictArgs[struct{}](raw, toolName)
	return errOut
}
