package config

import "testing"

func TestTerminalHyperlinksFollowsTheTerminal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"ghostty", map[string]string{"TERM_PROGRAM": "ghostty"}, true},
		{"iterm2", map[string]string{"TERM_PROGRAM": "iTerm.app"}, true},
		{"kitty by TERM", map[string]string{"TERM": "xterm-kitty"}, true},
		{"new VTE", map[string]string{"VTE_VERSION": "7600"}, true},
		{"apple terminal", map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, false},
		{"unknown", map[string]string{"TERM": "xterm-256color"}, false},
		{"tmux inside ghostty", map[string]string{"TERM_PROGRAM": "ghostty", "TMUX": "/tmp/tmux-1/default,1,0"}, false},
		{"forced on in tmux", map[string]string{"TMUX": "x", "KODE_HYPERLINKS": "1"}, true},
		{"forced off", map[string]string{"TERM_PROGRAM": "ghostty", "KODE_HYPERLINKS": "0"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lookup := func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }
			if got := terminalHyperlinks(lookup); got != tc.want {
				t.Fatalf("terminalHyperlinks(%v) = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}

func TestTerminalImagesPicksTheProtocol(t *testing.T) {
	t.Parallel()

	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"TERM_PROGRAM": "ghostty"}, "kitty"},
		{map[string]string{"TERM": "xterm-kitty"}, "kitty"},
		{map[string]string{"TERM_PROGRAM": "WezTerm"}, "kitty"},
		{map[string]string{"TERM_PROGRAM": "iTerm.app"}, "none"},
		{map[string]string{"TERM_PROGRAM": "iTerm.app", "KODE_IMAGES": "iterm2"}, "iterm2"},
		{map[string]string{"KONSOLE_VERSION": "221203"}, "kitty"},
		{map[string]string{"KONSOLE_VERSION": "210800"}, "none"},
		{map[string]string{"TERM": "xterm-256color", "KODE_IMAGES": "kitty"}, "kitty"},
		{map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, "none"},
		{map[string]string{"TERM_PROGRAM": "ghostty", "TMUX": "x"}, "none"},
		{map[string]string{"TMUX": "x", "KODE_IMAGES": "kitty"}, "kitty"},
		{map[string]string{"TERM_PROGRAM": "iTerm.app", "KODE_IMAGES": "none"}, "none"},
	}
	for _, tc := range cases {
		lookup := func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }
		if got := terminalImages(lookup); got != tc.want {
			t.Errorf("terminalImages(%v) = %q, want %q", tc.env, got, tc.want)
		}
		if got, want := terminalImageCells(lookup), tc.want == "kitty" && (tc.env["TERM_PROGRAM"] == "ghostty" || tc.env["TERM"] == "xterm-kitty"); got != want {
			t.Errorf("terminalImageCells(%v) = %v, want %v", tc.env, got, want)
		}
	}
}

func TestTerminalNotices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		env              map[string]string
		notify, progress bool
	}{
		{map[string]string{"TERM_PROGRAM": "ghostty"}, true, true},
		{map[string]string{"TERM_PROGRAM": "iTerm.app"}, true, false},
		{map[string]string{"TERM": "xterm-kitty"}, true, false},
		{map[string]string{"TERM_PROGRAM": "Apple_Terminal", "TERM": "xterm-256color"}, false, false},
		{map[string]string{"TERM_PROGRAM": "ghostty", "TMUX": "/tmp/x"}, false, false},
	} {
		notify, progress := terminalNotices(func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok })
		if notify != tc.notify || progress != tc.progress {
			t.Errorf("%v: notify %v, progress %v", tc.env, notify, progress)
		}
		_, inTmux := tc.env["TMUX"]
		if got, want := terminalPointers(func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }), !inTmux && (tc.env["TERM_PROGRAM"] == "ghostty" || tc.env["TERM"] == "xterm-kitty"); got != want {
			t.Errorf("%v: pointers %v", tc.env, got)
		}
	}
}

func TestTerminalEditorPrefersVisualThenEditor(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"nothing set", nil, "vi"},
		{"editor", map[string]string{"EDITOR": "nano"}, "nano"},
		{"visual wins, split into words", map[string]string{"VISUAL": "code -w", "EDITOR": "nano"}, "code|-w"},
		{"blank visual falls back", map[string]string{"VISUAL": "  ", "EDITOR": "hx"}, "hx"},
	}
	for _, tc := range cases {
		lookup := func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }
		got := terminalEditor(lookup)
		joined := ""
		for i, w := range got {
			if i > 0 {
				joined += "|"
			}
			joined += w
		}
		if joined != tc.want {
			t.Errorf("%s: terminalEditor = %q, want %q", tc.name, joined, tc.want)
		}
	}

	if got := configuredEditor(func(string) (string, bool) { return "", false }); len(got) != 0 {
		t.Errorf("configuredEditor when unset = %v, want nil", got)
	}
	if got := configuredEditor(func(k string) (string, bool) {
		if k == "EDITOR" {
			return "hx --clean", true
		}
		return "", false
	}); len(got) != 2 || got[0] != "hx" || got[1] != "--clean" {
		t.Errorf("configuredEditor = %v, want [hx --clean]", got)
	}
}

func TestAnOldKittyLacksImageCells(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"kitty(0.26.5)": true, "kitty(0.27.1)": true, "kitty(0.28.0)": false, "kitty(0.51.1)": false, "kitty(1.2.3)": false,
		"WezTerm 20240203": false, "ghostty 1.2.0": false, "kitty(0.x)": false, "": false,
	} {
		if got := LacksImageCells(name); got != want {
			t.Errorf("LacksImageCells(%q) = %v, want %v", name, got, want)
		}
	}
}
