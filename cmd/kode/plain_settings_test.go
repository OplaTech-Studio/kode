package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What only the config file knew of is in /config, too, and is saved there.
func TestConfigChangesHowKodeStarts(t *testing.T) {
	t.Parallel()
	home, repo := newTUITestRepo(t, "http://127.0.0.1:1/v1", "")
	send, screen, end := openSession(t, cliOptions{HomeDir: home, CWD: repo})
	send("/config permissions.default_mode=acceptEdits\r")
	waitForOutput(t, screen, "Mode at the start: accept edits, saved as permissions.default_mode")
	for line, want := range map[string]string{
		"/config permissions.default_mode=auto": "Mode at the start: auto, saved as permissions.default_mode",
		"/config permissions.sandbox=off":       "Sandbox: off, saved as permissions.sandbox",
		"/config ui.bell=off":                   "Bell: off, saved as ui.bell",
		"/config ui.memory_graph=modern":        "Memory graph: modern, saved as ui.memory_graph",
		"/config agent.keep_awake=off":          "Keep the computer awake: off, saved as agent.keep_awake",
		"/config agents.open_by_default=on":     "Open with the list of sessions: on, saved as agents.open_by_default",
	} {
		send(line + "\r")
		waitForOutput(t, screen, want)
	}
	end()
	raw, err := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"default_mode: auto", "sandbox: false", "bell: false", "memory_graph: modern", "keep_awake: false", "open_by_default: true"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the file has no %q:\n%s", want, raw)
		}
	}
}
