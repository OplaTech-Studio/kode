package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// kodeInfoTool is kode_info: what the commands that only show something say, for the
// model. Users ask kode about itself, and without it the model guessed: which terminal it
// is in, why the memory server shows nothing, that there is no board.
type kodeInfoTool struct{ app *app }

// kodeInfo are the commands behind what the tool shows.
var kodeInfo = map[string]string{
	"status": "/doctor", "usage": "/cost", "context": "/context", "commands": "/help", "guide": "/help guide", "memory": "/memory sync",
}

func (kodeInfoTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "kode_info",
		Description: `What kode itself is, can do and is doing right now. Look here before you answer any question about kode (you, this program) or say that it cannot do something; do not guess, and never ask for a key.
status: provider, memory and its server, terminal, sandbox, MCP. usage: tokens, speed, price. context: what fills it. memory: sends to the memory server and says what came of it. commands: all commands and keys. guide: how memory, swarm, sessions, charts, models, permissions and settings work.`,
		Parameters: json.RawMessage(`{"type":"object","properties":{"show":{"type":"string","enum":["status","usage","context","memory","commands","guide"]}},"required":["show"]}`),
	}
}

func (kodeInfoTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var in struct{ Show string }
	_ = json.Unmarshal(raw, &in) // Execute says what is wrong with it
	return tools.RiskReadOnly, strings.TrimSpace("kode_info " + in.Show)
}

func (t kodeInfoTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	var in struct{ Show string }
	_ = json.Unmarshal(raw, &in) // without a word that is known there is no command
	command, shows := kodeInfo[in.Show], t.app.shows.Load()
	if command == "" || shows == nil {
		return tools.CallOutput{Content: "show is one of status, usage, context, memory, commands and guide", IsError: true}, nil
	}
	return tools.CallOutput{Content: "The user sees the same with " + command + ":\n" + strings.TrimSpace((*shows)(ctx, command))}, nil
}

// showsItself lets the model see what the commands of this session show.
func (r *repl) showsItself() {
	shows := func(ctx context.Context, line string) string {
		res, err := r.router.Load().DispatchBeside(ctx, line)
		if err != nil {
			return "it failed: " + err.Error()
		}
		return res.Output
	}
	r.app.shows.Store(&shows)
}

// terminal says what draws this session.
func (r *repl) terminal() string {
	view := config.TUIClassic
	if r.screen.Active() {
		view = config.TUIFullscreen
	}
	pictures := "charts drawn with characters, no pictures"
	if p := config.TerminalImages(); p != "none" {
		pictures = "pictures by the " + p + " protocol"
	}
	return ui.TermSafe(config.TerminalName()) + ", " + view + ", " + pictures
}
