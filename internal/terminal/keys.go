package terminal

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// arrows are the keys that a program can ask to be sent differently.
var arrows = map[string]string{"up": "A", "down": "B", "right": "C", "left": "D", "home": "H", "end": "F"}

var named = map[string]string{
	"enter": "\r", "tab": "\t", "shift+tab": "\x1b[Z", "esc": "\x1b", "escape": "\x1b", "space": " ", "backspace": "\x7f",
	"delete": "\x1b[3~", "insert": "\x1b[2~", "pgup": "\x1b[5~", "pageup": "\x1b[5~", "pgdn": "\x1b[6~", "pagedown": "\x1b[6~",
	"f1": "\x1bOP", "f2": "\x1bOQ", "f3": "\x1bOR", "f4": "\x1bOS", "f5": "\x1b[15~", "f6": "\x1b[17~", "f7": "\x1b[18~", "f8": "\x1b[19~",
	"f9": "\x1b[20~", "f10": "\x1b[21~", "f11": "\x1b[23~", "f12": "\x1b[24~",
	"ctrl+space": "\x00", "ctrl+@": "\x00", "ctrl+[": "\x1b", `ctrl+\`: "\x1c", "ctrl+]": "\x1d", "ctrl+^": "\x1e", "ctrl+_": "\x1f", "ctrl+/": "\x1f",
}

// Key returns what a terminal sends for a key such as "enter", "ctrl+c", "alt+b" or "x".
func (s *Screen) Key(name string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	if r, n := utf8.DecodeRuneInString(strings.TrimSpace(name)); n > 0 && n == len(strings.TrimSpace(name)) && unicode.IsPrint(r) {
		return string(r), nil
	}
	if final, ok := arrows[key]; ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.keypad {
			return "\x1bO" + final, nil
		}
		return "\x1b[" + final, nil
	}
	if sent, ok := named[key]; ok {
		return sent, nil
	}
	if letter, ok := strings.CutPrefix(key, "ctrl+"); ok && len(letter) == 1 && letter[0] >= 'a' && letter[0] <= 'z' {
		return string(rune(letter[0] - 'a' + 1)), nil
	}
	if rest, ok := strings.CutPrefix(strings.TrimSpace(name), "alt+"); ok && rest != "" {
		sent, err := s.Key(rest)
		return "\x1b" + sent, err
	}
	return "", fmt.Errorf("unknown key %q; keys are %s, up, down, left, right, home, end, ctrl+a to ctrl+z, alt+ and a key, or one character", name, strings.Join(keyNames(), ", "))
}

func keyNames() []string {
	var out []string
	for name := range named {
		if !strings.HasPrefix(name, "ctrl+") && name != "escape" && !strings.HasPrefix(name, "page") {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// moves are the keys that change nothing by themselves: they move, or break something off.
var moves = []string{"up", "down", "left", "right", "home", "end", "pgup", "pageup", "pgdn", "pagedown", "esc", "escape", "ctrl+c", "ctrl+l"}

// Moves reports whether a key only moves about or breaks something off.
func Moves(name string) bool { return slices.Contains(moves, strings.ToLower(strings.TrimSpace(name))) }
