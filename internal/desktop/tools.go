package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	openName = "desktop_open"
	lookName = "desktop_look"
	doName   = "desktop_do"
)

type openArgs struct {
	App    string `json:"app"`
	Folder string `json:"folder"`
}

type lookArgs struct {
	App    string `json:"app"`
	Window string `json:"window"`
	Under  string `json:"under"`
}

type doArgs struct {
	App    string `json:"app"`
	Window string `json:"window"`
	Steps  []step `json:"steps"`
}

// Tools implements tools.Provider.
func (m *Manager) Tools(context.Context) ([]tools.Tool, error) {
	if m.opts.System == nil {
		return nil, nil // not on this operating system
	}
	out := []tools.Tool{&lookTool{m}, &doTool{m}}
	if m.opts.System.Abilities()&(CanOpenApps|CanOpenFolders) != 0 {
		out = append(out, &openTool{m})
	}
	return out, nil
}

// read unmarshals the arguments of a call and says what is missing.
func read(raw json.RawMessage, into any, app *string) *tools.CallOutput {
	if err := json.Unmarshal(raw, into); err != nil {
		return refuse("invalid arguments", fmt.Errorf("invalid arguments: %w", err))
	}
	if app != nil && strings.TrimSpace(*app) == "" {
		return refuse("invalid arguments", errors.New("\"app\" is missing: the name of the app, as the user says it"))
	}
	return nil
}

// label names a call in the conversation.
func label(tool, what string) string { return strings.TrimSpace(tool + " " + clip(what, maxName)) }

type lookTool struct{ m *Manager }

func (*lookTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: lookName,
		Description: "See what is in a window of an app on the user's desktop: buttons, fields, texts, each with a number and a name. " +
			"For what has no command, file or web page that does it better. The window stays behind what the user looks at.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "app": {"type": "string", "description": "Name of the app."},
    "window": {"type": "string", "description": "Title of the window; without it the front one of the app."},
    "under": {"type": "string", "description": "Only what stands in the group of this name."}
  },
  "required": ["app"]
}`),
	}
}

func (*lookTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var args lookArgs
	_ = json.Unmarshal(raw, &args) // what cannot be read has no label
	return tools.RiskReadOnly, label(lookName, args.App)
}

func (t *lookTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	var args lookArgs
	if out := read(raw, &args, &args.App); out != nil {
		return out
	}
	return t.m.mayWork(t.m.agentOf(ctx), lookName, false)
}

func (t *lookTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	var args lookArgs
	if out := read(raw, &args, &args.App); out != nil {
		return *out, nil
	}
	if out := t.Deny(ctx, raw); out != nil {
		return *out, nil
	}
	return t.m.look(ctx, args)
}

type doTool struct{ m *Manager }

func (t *doTool) Spec() llm.ToolSpec {
	steps, menus := `"press", "fill", "expect"`, ""
	if t.m.opts.System.Abilities()&CanUseMenus != 0 {
		steps, menus = `"press", "fill", "menu", "expect"`, ", or the way in the menus such as File > Save"
	}
	return llm.ToolSpec{
		Name: doName,
		Description: "Do steps in an app on the user's desktop, one after the other, all that belong together in one call: where the user is asked, they allow it as a whole. " +
			"It stops at the first step that does not go and says which were done; those are not to be done again. A step that changes more of the window than its own field or box has to be the last but for expect: look again after it. End with an expect step that shows that it worked.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "app": {"type": "string"},
    "window": {"type": "string", "description": "Title of the window; without it the front one of the app."},
    "steps": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "do": {"type": "string", "enum": [` + steps + `]},
          "name": {"type": "string", "description": "What stands on the thing` + menus + `."},
          "number": {"type": "integer", "description": "Its number in the last view, where a name fits twice."},
          "text": {"type": "string", "description": "What to fill in, or what expect waits for."}
        },
        "required": ["do"]
      }
    }
  },
  "required": ["app", "steps"]
}`),
	}
}

func (*doTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var args doArgs
	_ = json.Unmarshal(raw, &args) // what cannot be read has no label
	return tools.RiskExecShell, label(doName, args.App)
}

func (t *doTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	var args doArgs
	if out := read(raw, &args, &args.App); out != nil {
		return out
	}
	if err := checkSteps(args.Steps, t.m.opts.System.Abilities()); err != nil {
		return refuse("invalid steps", err)
	}
	return t.m.mayWork(t.m.agentOf(ctx), doName, true)
}

func (t *doTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if out := t.Deny(ctx, raw); out != nil {
		return *out, nil
	}
	var args doArgs
	if out := read(raw, &args, &args.App); out != nil {
		return *out, nil
	}
	return t.m.do(ctx, args)
}

type openTool struct{ m *Manager }

func (*openTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        openName,
		Description: "Open an app, or show a folder, on the user's desktop, behind what they look at.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "app": {"type": "string", "description": "Name of the app."},
    "folder": {"type": "string", "description": "In place of an app: the absolute path of a folder to show."}
  }
}`),
	}
}

func (*openTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var args openArgs
	_ = json.Unmarshal(raw, &args) // what cannot be read has no label
	return tools.RiskExecShell, label(openName, args.App+args.Folder)
}

func (t *openTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	var args openArgs
	if out := read(raw, &args, nil); out != nil {
		return out
	}
	can := t.m.opts.System.Abilities()
	switch {
	case (args.App == "") == (args.Folder == ""):
		return refuse("invalid arguments", errors.New("give either an app or a folder"))
	case args.App != "" && can&CanOpenApps == 0:
		return refuse("not here", errors.New("apps cannot be opened here; ask the user to open it"))
	case args.Folder != "" && can&CanOpenFolders == 0:
		return refuse("not here", errors.New("folders cannot be shown here"))
	}
	return t.m.mayWork(t.m.agentOf(ctx), openName, true)
}

func (t *openTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if out := t.Deny(ctx, raw); out != nil {
		return *out, nil
	}
	var args openArgs
	if out := read(raw, &args, nil); out != nil {
		return *out, nil
	}
	return t.m.show(ctx, args)
}
