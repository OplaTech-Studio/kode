package config

import (
	"os"
	"strconv"
	"strings"
)

// TerminalHyperlinks reports whether the terminal draws OSC 8 hyperlinks.
// KODE_HYPERLINKS=1 or 0 decides outright. Otherwise known terminals that
// support them say yes, and tmux says no: it drops or mangles OSC 8 unless
// its hyperlinks feature is configured, which kode cannot see.
func TerminalHyperlinks() bool {
	return terminalHyperlinks(os.LookupEnv)
}

func terminalHyperlinks(lookup func(string) (string, bool)) bool {
	if v, ok := lookup("KODE_HYPERLINKS"); ok {
		if on, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return on
		}
	}
	if _, inTmux := lookup("TMUX"); inTmux {
		return false
	}
	get := func(k string) string { v, _ := lookup(k); return v }
	switch get("TERM_PROGRAM") {
	case "ghostty", "iTerm.app", "WezTerm", "vscode":
		return true
	}
	term := get("TERM")
	for _, name := range []string{"kitty", "ghostty", "wezterm"} {
		if strings.Contains(term, name) {
			return true
		}
	}
	if _, ok := lookup("WT_SESSION"); ok { // Windows Terminal
		return true
	}
	// GNOME Terminal and other VTE terminals since 0.50.
	if v, err := strconv.Atoi(get("VTE_VERSION")); err == nil && v >= 5000 {
		return true
	}
	return false
}

// TerminalImages names the inline image protocol the terminal draws: "kitty"
// (Ghostty, Kitty, WezTerm), "iterm2" (iTerm2) or "none". KODE_IMAGES set to
// one of those decides outright; tmux gets "none" because it does not pass
// image data through unless configured to.
func TerminalImages() string {
	return terminalImages(os.LookupEnv)
}

func terminalImages(lookup func(string) (string, bool)) string {
	if v, ok := lookup("KODE_IMAGES"); ok {
		switch v = strings.ToLower(strings.TrimSpace(v)); v {
		case "kitty", "iterm2", "none":
			return v
		}
	}
	if _, inTmux := lookup("TMUX"); inTmux {
		return "none"
	}
	get := func(k string) string { v, _ := lookup(k); return v }
	switch get("TERM_PROGRAM") {
	case "ghostty", "WezTerm":
		return "kitty"
	case "iTerm.app":
		return "iterm2"
	}
	if term := get("TERM"); strings.Contains(term, "kitty") || strings.Contains(term, "ghostty") {
		return "kitty"
	}
	return "none"
}

// TerminalImageCells reports whether the terminal shows an image in cells of text
// (kitty's Unicode placeholders): Ghostty and Kitty do, WezTerm knows only the rest of
// the protocol.
func TerminalImageCells() bool {
	return terminalImageCells(os.LookupEnv)
}

func terminalImageCells(lookup func(string) (string, bool)) bool {
	program, _ := lookup("TERM_PROGRAM")
	return program != "WezTerm" && terminalImages(lookup) == "kitty"
}

// TerminalPointers reports whether the terminal shows another mouse pointer when it is
// asked to (OSC 22 with the names of CSS).
func TerminalPointers() bool {
	return terminalPointers(os.LookupEnv)
}

func terminalPointers(lookup func(string) (string, bool)) bool {
	if _, inTmux := lookup("TMUX"); inTmux {
		return false
	}
	program, _ := lookup("TERM_PROGRAM")
	term, _ := lookup("TERM")
	return program == "ghostty" || strings.Contains(term, "ghostty") || strings.Contains(term, "kitty")
}

// TerminalNotices reports whether the terminal turns OSC 9 into a notification of
// the system, and whether it shows the progress of OSC 9;4 in its tab or window. A
// terminal that knows only the first would show the numbers of the second as text.
func TerminalNotices() (notify, progress bool) {
	return terminalNotices(os.LookupEnv)
}

func terminalNotices(lookup func(string) (string, bool)) (notify, progress bool) {
	if _, inTmux := lookup("TMUX"); inTmux {
		return false, false
	}
	switch program, _ := lookup("TERM_PROGRAM"); program {
	case "ghostty", "WezTerm":
		return true, true
	case "iTerm.app":
		return true, false
	}
	term, _ := lookup("TERM")
	return strings.Contains(term, "kitty") || strings.Contains(term, "ghostty"), strings.Contains(term, "ghostty")
}

// ConfiguredEditor returns the user's explicitly configured editor command
// ($VISUAL, else $EDITOR), split into words, or nil when neither is set.
func ConfiguredEditor() []string {
	return configuredEditor(os.LookupEnv)
}

func configuredEditor(lookup func(string) (string, bool)) []string {
	for _, k := range []string{"VISUAL", "EDITOR"} {
		if v, ok := lookup(k); ok {
			if f := strings.Fields(v); len(f) > 0 {
				return f
			}
		}
	}
	return nil
}

// TerminalEditor is the user's editor command, split into words: $VISUAL,
// else $EDITOR, else vi. It is run directly, never through a shell.
func TerminalEditor() []string {
	return terminalEditor(os.LookupEnv)
}

func terminalEditor(lookup func(string) (string, bool)) []string {
	if ed := configuredEditor(lookup); len(ed) > 0 {
		return ed
	}
	return []string{"vi"}
}
