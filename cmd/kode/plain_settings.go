package main

import (
	"context"
	"path/filepath"
	"strconv"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// plainSettings are the rows of /config for what one word of the config file decides.
func (r *repl) plainSettings() []slash.Setting {
	cfg := &r.app.Config
	mode := slash.Setting{
		Key: "permissions.default_mode", Label: "Mode at the start",
		Choices: []slash.SettingChoice{
			{Value: "default", Does: "asks before it changes a file or runs a command"},
			{Value: "acceptEdits", Name: "accept edits", Does: "changes files without asking"},
			{Value: "auto", Does: "goes on by itself, in a sandbox and with a second model that judges"},
			{Value: "plan", Does: "reads and plans, and changes nothing"},
			{Value: "bypassPermissions", Name: "bypass permissions", Does: "runs everything, also what deletes, and asks nobody; no sandbox"},
		},
		Value: func() string { return cfg.Permissions.DefaultMode },
	}
	mode.Set = r.savePlain(mode, func(v string) { cfg.Permissions.DefaultMode = v }, nextStart+"; shift+tab changes this session")
	graph := slash.Setting{
		Key: "ui.memory_graph", Label: "Memory graph",
		Choices: []slash.SettingChoice{
			{Value: config.MemoryGraphClassic, Does: "is drawn with characters, with the names of most entities"},
			{Value: config.MemoryGraphModern, Does: "is a picture of balls and lines, where the terminal shows pictures"},
		},
		Value: func() string { return cfg.UI.MemoryGraph },
	}
	graph.Set = r.savePlain(graph, func(v string) {
		cfg.UI.MemoryGraph = v
		r.prompter.SetModernGraph(v == config.MemoryGraphModern)
	}, "")
	sandboxed := !cfg.Permissions.SandboxOff()
	return []slash.Setting{
		mode,
		r.switchSetting("permissions.sandbox", "Sandbox", "holds commands in the project and away from your keys; one that needs more asks you",
			"commands run with all your rights, as if you typed them; auto mode runs builds and tests at once and has a second model judge the rest", &sandboxed, func() string {
				cfg.Permissions.Sandbox = &sandboxed
				r.app.Authorizer.SetSandboxOff(!sandboxed)
				return " · from now on"
			}),
		graph,
		r.switchSetting("ui.bell", "Bell", "rings when a long turn is over or a question is open, and you are not at the keyboard",
			"never rings", &cfg.UI.Bell, func() string { r.screen.SetBell(cfg.UI.Bell); return "" }),
		r.switchSetting("agent.keep_awake", "Keep the computer awake", "while agents work",
			"it may fall asleep in the middle of the work", &cfg.Agent.KeepAwake, func() string { return nextStart }),
		r.switchSetting("agents.open_by_default", "Open with the list of sessions", "kode without a prompt shows all sessions first",
			"kode begins with a new conversation", &cfg.Agents.OpenByDefault, func() string { return nextStart }),
	}
}

// switchSetting is a row that is on or off. set is where the session keeps it, and
// changed acts on a change and says when it applies.
func (r *repl) switchSetting(key, label, does, without string, set *bool, changed func() string) slash.Setting {
	s := slash.Setting{
		Key: key, Label: label,
		Choices: []slash.SettingChoice{{Value: on, Does: does}, {Value: off, Does: without}},
		Value: func() string {
			if *set {
				return on
			}
			return off
		},
	}
	save := r.savePlain(s, func(v string) { *set = v == on }, "")
	s.Set = func(ctx context.Context, value string) (string, error) {
		said, err := save(ctx, value)
		if err != nil {
			return "", err
		}
		return said + changed(), nil
	}
	return s
}

// savePlain returns what sets s: in the session with keep and in the config file.
func (r *repl) savePlain(s slash.Setting, keep func(value string), applies string) func(context.Context, string) (string, error) {
	return func(_ context.Context, value string) (string, error) {
		path := filepath.Join(r.app.Workspace.HomeDir, "config.yaml")
		word := value
		if value == on || value == off {
			word = strconv.FormatBool(value == on)
		}
		saved, err := config.SavePlainSetting(path, s.Key, word)
		keep(value)
		return s.Label + ": " + s.Shown(value) + savedNote(s.Key, word, ui.ShortenPath(path, r.app.Workspace.UserHomeDir, 0), saved, err) + applies, nil
	}
}
