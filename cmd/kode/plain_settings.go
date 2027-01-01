package main

import (
	"context"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// plainSettings are the rows of /config for what one word of the config file decides.
func (r *repl) plainSettings() []slash.Setting {
	cfg := r.app.Config
	mode := slash.Setting{
		Grant: slash.OnlyUser, Key: "permissions.default_mode", Label: "Mode at the start",
		Choices: []slash.SettingChoice{
			{Value: "default", Does: "asks before it changes a file or runs a command"},
			{Value: "acceptEdits", Name: "accept edits", Does: "changes files without asking"},
			{Value: "auto", Does: "goes on by itself, in a sandbox and with a second model that judges"},
			{Value: "plan", Does: "reads and plans, and changes nothing"},
			{Value: "bypassPermissions", Name: "bypass permissions", Does: "runs everything, also what deletes, and asks nobody; no sandbox"},
		},
	}
	r.keepPlain(&mode, cfg.Permissions.DefaultMode, func(string) string { return nextStart + "; shift+tab changes this session" })
	graph := slash.Setting{
		Key: "ui.memory_graph", Label: "Memory graph",
		Choices: []slash.SettingChoice{
			{Value: config.MemoryGraphClassic, Does: "is drawn with characters, with the names of most entities"},
			{Value: config.MemoryGraphModern, Does: "is a picture of balls and lines, where the terminal shows pictures"},
		},
	}
	r.keepPlain(&graph, cfg.UI.MemoryGraph, func(v string) string {
		r.prompter.SetModernGraph(v == config.MemoryGraphModern)
		return ""
	})
	sandbox := r.switchSetting("permissions.sandbox", "Sandbox", "holds commands in the project and away from your keys; one that needs more asks you",
		"commands run with all your rights, as if you typed them; auto mode runs builds and tests at once and has a second model judge the rest",
		!cfg.Permissions.SandboxOff(), func(now bool) string {
			r.app.Config.Permissions.Sandbox = &now
			r.app.Authorizer.SetSandboxOff(!now)
			return " · from now on"
		})
	sandbox.Grant, sandbox.Waits = slash.OnlyUser, true // a command that was judged for the sandbox has to run in it
	next := func(bool) string { return nextStart }
	taste := []slash.Setting{
		graph,
		r.switchSetting("ui.bell", "Bell", "rings when a long turn is over or a question is open, and you are not at the keyboard",
			"never rings", cfg.UI.Bell, func(now bool) string { r.screen.SetBell(now); return "" }),
		r.switchSetting("agent.keep_awake", "Keep the computer awake", "while agents work",
			"it may fall asleep in the middle of the work", cfg.Agent.KeepAwake, next),
		r.switchSetting("agents.open_by_default", "Open with the list of sessions", "kode without a prompt shows all sessions first",
			"kode begins with a new conversation", cfg.Agents.OpenByDefault, next),
	}
	for i := range taste {
		taste[i].Grant = slash.Free // none lets anybody do more, or costs more
	}
	return append([]slash.Setting{mode, sandbox}, taste...)
}

// switchSetting is a row that is on or off, now as is says. changed acts on a change and says when
// it applies.
func (r *repl) switchSetting(key, label, does, without string, is bool, changed func(now bool) string) slash.Setting {
	s := slash.Setting{
		Key: key, Label: label,
		Choices: []slash.SettingChoice{{Value: on, Does: does}, {Value: off, Does: without}},
	}
	now := off
	if is {
		now = on
	}
	r.keepPlain(&s, now, func(v string) string { return changed(v == on) })
	return s
}

// keepPlain has s keep its value, now at first, for the session and in the config file. changed
// acts on a change and says when it applies. Both may run beside a turn.
func (r *repl) keepPlain(s *slash.Setting, now string, changed func(value string) string) {
	var value atomic.Pointer[string]
	value.Store(&now)
	s.Value = func() string { return *value.Load() }
	shown, key, label := s.Shown, s.Key, s.Label
	s.Set = func(_ context.Context, to string) (string, error) {
		path := filepath.Join(r.app.Workspace.HomeDir, "config.yaml")
		word := to
		if to == on || to == off {
			word = strconv.FormatBool(to == on)
		}
		saved, err := config.SavePlainSetting(path, key, word)
		value.Store(&to)
		return label + ": " + shown(to) + savedNote(key, word, ui.ShortenPath(path, r.app.Workspace.UserHomeDir, 0), saved, err) + changed(to), nil
	}
}
