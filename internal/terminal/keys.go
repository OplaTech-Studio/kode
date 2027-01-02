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

// modifiers and others are the names that tmux, Emacs, vim and browsers have for keys.
var (
	modifiers = map[string]string{"ctrl": "ctrl", "control": "ctrl", "c": "ctrl", "alt": "alt", "meta": "alt", "option": "alt", "m": "alt", "shift": "shift", "s": "shift"}
	others    = map[string]string{
		"return": "enter", "cr": "enter", "spacebar": "space", "bs": "backspace", "bspace": "backspace", "del": "delete", "ins": "insert",
		"arrowup": "up", "arrowdown": "down", "arrowleft": "left", "arrowright": "right", "uparrow": "up", "downarrow": "down", "leftarrow": "left", "rightarrow": "right",
		"backtab": "shift+tab", "btab": "shift+tab",
	}
)

// KeyName is the name that a key has here, for one that is called as elsewhere, such as "C-c",
// "^C", "<CR>", "Return", "ArrowDown" or "shift+g". What it does not know stays as it is.
func KeyName(name string) string {
	key := strings.TrimSpace(name)
	if utf8.RuneCountInString(key) < 2 {
		return key
	}
	if strings.HasPrefix(key, "<") && strings.HasSuffix(key, ">") && len(key) > 3 {
		key = key[1 : len(key)-1]
	}
	if len(key) == 2 && key[0] == '^' {
		key = "ctrl+" + key[1:]
	}
	with := ""
	for {
		i := strings.IndexAny(key, "+-")
		if i < 1 || i == len(key)-1 || modifiers[strings.ToLower(key[:i])] == "" {
			break
		}
		with += modifiers[strings.ToLower(key[:i])] + "+"
		key = key[i+1:]
	}
	if utf8.RuneCountInString(key) == 1 {
		switch {
		case with == "shift+":
			return strings.ToUpper(key)
		case strings.HasPrefix(with, "ctrl+"):
			key = strings.ToLower(key)
		}
		return with + key
	}
	key = strings.ToLower(key)
	if joined := strings.NewReplacer("_", "", "-", "", " ", "").Replace(key); others[joined] != "" {
		key = others[joined]
	} else if named[joined] != "" || arrows[joined] != "" {
		key = joined
	}
	return with + key
}

// Key returns what a terminal sends for a key such as "enter", "ctrl+c", "alt+b" or "x".
func (s *Screen) Key(name string) (string, error) {
	name = KeyName(name)
	key := strings.ToLower(name)
	if r, n := utf8.DecodeRuneInString(name); n > 0 && n == len(name) && unicode.IsPrint(r) {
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
	if rest, ok := strings.CutPrefix(name, "alt+"); ok && rest != "" {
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
func Moves(name string) bool { return slices.Contains(moves, KeyName(name)) }
