package config

import (
	"os"
	"strconv"
	"strings"
)

// TerminalName is what the terminal calls itself, or "" when it does not. Inside tmux it
// is the one that tmux was started in, which need not be the one that shows it now.
func TerminalName() string {
	name := os.Getenv("TERM_PROGRAM")
	if _, inTmux := os.LookupEnv("TMUX"); inTmux {
		return "tmux"
	}
	if name == "" {
		name = os.Getenv("TERM")
	}
	return name
}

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
// (Ghostty, Kitty, WezTerm, Konsole since 22.04) or "none". KODE_IMAGES decides
// outright, also for "iterm2": iTerm2 first asks its user whether a program may show a
// picture, and versions before 3.7.7 print the data of the picture as text then. tmux
// gets "none" because it does not pass image data through unless configured to.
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
	}
	if term := get("TERM"); strings.Contains(term, "kitty") || strings.Contains(term, "ghostty") {
		return "kitty"
	}
	if v, err := strconv.Atoi(get("KONSOLE_VERSION")); err == nil && v >= 220400 {
		return "kitty"
	}
	return "none"
}

// TerminalImageCells reports whether the terminal shows an image in cells of text
// (kitty's Unicode placeholders). Only Ghostty and Kitty do: any other one that draws
// pictures knows only the rest of the protocol, and shows the cells as odd characters.
func TerminalImageCells() bool {
	return terminalImageCells(os.LookupEnv)
}

func terminalImageCells(lookup func(string) (string, bool)) bool {
	program, _ := lookup("TERM_PROGRAM")
	term, _ := lookup("TERM")
	known := program == "ghostty" || strings.Contains(term, "ghostty") || strings.Contains(term, "kitty")
	return known && terminalImages(lookup) == "kitty"
}

// TmuxSocket is where the tmux that kode runs in listens, or "" outside of tmux.
func TmuxSocket() string {
	socket, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
	return socket
}

// OverSSH reports whether the person who sees the terminal sits at another computer.
func OverSSH() bool { return os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" }

// TerminalSaysItsVersion reports whether the terminal shows images in cells only since a
// version that it has to be asked for.
func TerminalSaysItsVersion() bool {
	return strings.Contains(os.Getenv("TERM"), "kitty") && TerminalImageCells()
}

// TerminalTellsItsBackground reports whether the terminal may be asked for the color of its
// background. The console of Linux prints such a question.
func TerminalTellsItsBackground() bool {
	term := os.Getenv("TERM")
	return term != "" && term != "dumb" && term != "linux"
}

// LacksImageCells reports whether name, the terminal's answer, is of a kitty from before
// 0.28: it shows the cells as odd characters. Debian 12 has such a one.
func LacksImageCells(name string) bool {
	version, ok := strings.CutPrefix(name, "kitty(0.")
	minor, _, _ := strings.Cut(version, ".")
	n, err := strconv.Atoi(minor)
	return ok && err == nil && n < 28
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
