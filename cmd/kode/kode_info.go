package main

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// kodeInfoTool is kode_info: what the commands that only show something say, for the
// model, and the commands that it may give for the user. Users ask kode about itself, and
// without it the model guessed: which terminal it is in, why the memory server shows
// nothing, that there is no board. Who asked it to rename the session was told which
// command to type.
type kodeInfoTool struct {
	app      *app
	prompter *ui.Prompter
}

// kodeInfo are the commands behind what the tool shows.
var kodeInfo = map[string]string{
	"status": "/doctor", "usage": "/cost", "context": "/context", "commands": "/help", "guide": "/help guide", "memory": "/memory sync",
}

// ownCommands are those of this session, for the model.
type ownCommands struct {
	router     *atomic.Pointer[slash.Router]
	background bool
}

func (kodeInfoTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "kode_info",
		Description: `kode itself (you, this program): what it is, can do and is doing, and its / commands.
show: look here before you answer any question about kode or say that it cannot do something; do not guess, and never ask for a key. status: provider, memory and its server, terminal, sandbox, MCP. usage: tokens, speed, price. context: what fills it. memory: sends to the memory server and says what came of it. commands: all commands and keys. guide: how memory, swarm, sessions, charts, models, permissions and settings work.
run: gives one of its commands in this session, at once: /rename, /export, /copy, /model, /effort, /mcp reconnect, /lsp restart, /config bell=off, /compact, /resume, /fork, /remote-control, /quit. Only when the user tells you to do that here and now; then do it, do not tell them to type it. When they ask about a command, quote or write about one, or mean another program, run nothing and answer them.`,
		Parameters: json.RawMessage(`{"type":"object","properties":{"show":{"type":"string","enum":["status","usage","context","memory","commands","guide"]},` +
			`"run":{"type":"string","description":"Such as /rename Shop"}}}`),
	}
}

type kodeInfoArgs struct{ Show, Run string }

func (kodeInfoTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var in kodeInfoArgs
	_ = json.Unmarshal(raw, &in) // Execute says what is wrong with it
	if line := strings.TrimSpace(in.Run); line != "" {
		return tools.RiskEditFile, "kode_info " + line // one after the other, in the order of the model
	}
	return tools.RiskReadOnly, strings.TrimSpace("kode_info " + in.Show)
}

func (t kodeInfoTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	var in kodeInfoArgs
	_ = json.Unmarshal(raw, &in) // without a word that is known there is no command
	own := t.app.commands.Load()
	if own != nil && strings.TrimSpace(in.Run) != "" {
		return t.give(ctx, own, in.Run)
	}
	command := kodeInfo[in.Show]
	if command == "" || own == nil {
		return tools.CallOutput{Content: "show is one of status, usage, context, memory, commands and guide", IsError: true}, nil
	}
	return tools.CallOutput{Content: "The user sees the same with " + command + ":\n" + own.run(ctx, command)}, nil
}

// Deny implements tools.Denier.
func (t kodeInfoTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	var in kodeInfoArgs
	_ = json.Unmarshal(raw, &in)
	own := t.app.commands.Load()
	if own == nil || strings.TrimSpace(in.Run) == "" {
		return nil
	}
	_, _, denied := t.rule(ctx, own, in.Run)
	return denied
}

// rule says what comes of a command that the model gives, denied when it does not run.
func (t kodeInfoTool) rule(ctx context.Context, own *ownCommands, given string) (line string, rule slash.Ruling, denied *tools.CallOutput) {
	no := func(why string) (string, slash.Ruling, *tools.CallOutput) {
		return "", slash.Ruling{}, &tools.CallOutput{Content: why, IsError: true}
	}
	if tools.AgentFromContext(ctx, nil, nil).IsSubagent {
		return no("only the main agent gives commands of kode: say in your answer what should be done")
	}
	line, rule = own.router.Load().RuleFor(ctx, given)
	switch {
	case rule.Grant == slash.Unsorted:
		return no("not run: " + rule.Why)
	case rule.Grant == slash.OtherTool:
		return no(line + " is not for you: " + rule.Why)
	case rule.Grant == slash.OnlyUser:
		return no("Only the user gives " + line + ": " + rule.Why + ". Do not do it another way. Tell them in one sentence to type it, and why you do not.")
	case line == "/goal stop" && !t.app.userSpoke.Load():
		return no("the goal ends when it holds, or when the user wants it to end: go on with it")
	case rule.Grant == slash.Free && !t.app.userSpoke.Load():
		rule = slash.Ruling{Grant: slash.WithYes, Why: "This turn began by itself: you did not write anything in it."}
	}
	after := own.router.Load().RunsAfterTurn(line, own.background)
	switch {
	case after && rule.Grant == slash.Shows && !t.app.userSpoke.Load():
		return no("this turn began by itself, and nobody is there to see what " + line + " shows")
	case after && (t.app.modeWish.Load() != nil || t.app.commandWish.Load() != nil):
		return no("something else begins already when your turn has ended; give " + line + " in the turn after that")
	}
	return line, rule, nil
}

// give runs a command that the user has asked for in their own words.
func (t kodeInfoTool) give(ctx context.Context, own *ownCommands, given string) (tools.CallOutput, error) {
	line, rule, denied := t.rule(ctx, own, given)
	if denied != nil {
		return *denied, nil
	}
	if rule.Grant == slash.WithYes {
		if !ui.CanAsk(ctx, t.prompter) {
			return tools.CallOutput{Content: line + " needs a yes of the user, and nobody is here to ask: tell them to type it", IsError: true}, nil
		}
		res, err := t.prompter.ApproveOwnCommand(ctx, line, rule.Why)
		if err != nil {
			return tools.CallOutput{}, err
		}
		if !res.Approved || !res.ByPerson {
			return tools.CallOutput{Content: line + " was not run. " + cmp.Or(res.Feedback, "The user said no: do not do it another way."), IsError: true, UserRejected: true, Feedback: res.Feedback}, nil
		}
	}
	if own.router.Load().RunsAfterTurn(line, own.background) {
		t.app.commandWish.Store(&line)
		return tools.CallOutput{Content: line + " runs as soon as your turn has ended, and the user sees what comes of it. Finish what else they asked for, then end the turn."}, nil
	}
	return tools.CallOutput{Content: "Done as if the user had typed " + line + ":\n" + own.run(ctx, line)}, nil
}

// run is the text that a command answers with.
func (c *ownCommands) run(ctx context.Context, line string) string {
	res, err := c.router.Load().DispatchAfar(slash.ByModel(ctx), line)
	if err != nil {
		return "it failed: " + scrubSecretsOnly(err.Error())
	}
	return cmp.Or(strings.TrimSpace(res.Output), "done")
}

// offersCommands lets the model see what the commands of this session show, and give them.
func (r *repl) offersCommands() {
	r.app.commands.Store(&ownCommands{router: &r.router, background: r.opts.Background != nil})
}

// takeCommandWish has the next line be the command that the model gave for the end of its turn.
func (r *repl) takeCommandWish() {
	if r.pending != "" {
		return // a mode begins, and the command comes after its first turn
	}
	if wish := r.app.commandWish.Swap(nil); wish != nil {
		r.pending = *wish
	}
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
