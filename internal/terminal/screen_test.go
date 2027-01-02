package terminal

import (
	"strings"
	"testing"
)

// Each case is what a program writes and what then stands on a screen of 10 columns and 4
// rows, as tmux shows it.
func TestWhatAProgramWritesStandsOnTheScreen(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ in, want string }{
		"lines":                        {"one\r\ntwo", "one|two||"},
		"a line that wraps":            {"0123456789ab", "0123456789|ab||"},
		"the last column waits":        {"0123456789\r\nx", "0123456789|x||"},
		"no wrap":                      {"\x1b[?7l0123456789ab", "012345678b|||"},
		"it scrolls":                   {"1\r\n2\r\n3\r\n4\r\n5", "2|3|4|5"},
		"places":                       {"\x1b[2;3Hab\x1b[1;1Hc\x1b[4d#\x1b[2G!", "c|  ab|| !"},
		"moves":                        {"abc\x1b[2D-\x1b[B+\x1b[A*\x1b[10C.\x1b[E>", "a-c*     .|> +||"},
		"clear to the end":             {"aaaaa\r\nbbbbb\x1b[1;3H\x1b[J", "aa|||"},
		"clear before":                 {"aaaaa\r\nbbbbb\x1b[2;3H\x1b[1J", "|   bb||"},
		"clear parts of a line":        {"abcdef\x1b[3G\x1b[1K\r\nabcdef\x1b[3G\x1b[K\r\nabcdef\x1b[2K", "   def|ab||"},
		"clear behind a full line":     {"0123456789\x1b[m\x1b[K\r\n0123456789\x1b[J", "0123456789|0123456789||"},
		"lines down and up in a part":  {"\x1b[2;3r\x1b[2;4Ha\x1b[9Eb\x1b[9Fc", "|c  a|b|"},
		"take out and put in":          {"abcdef\x1b[2G\x1b[2P\x1b[@_", "a_def|||"},
		"blank out":                    {"abcdef\x1b[2G\x1b[3X", "a   ef|||"},
		"rows out and in":              {"1\r\n2\r\n3\r\n4\x1b[2;1H\x1b[M\x1b[1;1H\x1b[L", "|1|3|4"},
		"a part that scrolls":          {"1\r\n2\r\n3\r\n4\x1b[2;3r\x1b[3;1H\n5", "1|3|5|4"},
		"back over the top":            {"1\r\n2\x1b[1;1H\x1bM0", "0|1|2|"},
		"saved place":                  {"ab\x1b7\x1b[4;4Hx\x1b8c", "abc|||   x"},
		"another screen and back":      {"shell\x1b[?1049h\x1b[Heditor\x1b[?1049l$", "shell$|||"},
		"on the other screen":          {"shell\x1b[?1049h\x1b[Heditor", "editor|||"},
		"wide characters":              {"漢字\x1b[2Gx", " x字|||"},
		"a wide one at the edge":       {"123456789漢", "123456789|漢||"},
		"a wide one comes in":          {"abcdefgh漢\x1b[1G\x1b[P\x1b[9Gz", "bcdefgh z|||"},
		"half of a wide one goes":      {"a漢b\x1b[3G\x1b[P\r\n漢b\x1b[1G\x1b[P\r\n漢字x\x1b[2G\x1b[2P", "a漢b|b|漢x|"},
		"half of a wide one leaves":    {"12345678漢\x1b[1G\x1b[4hx\x1b[4l\r\n12345678漢\x1b[1G\x1b[@x", "x12345678|x12345678||"},
		"marks join":                   {"e\u0302\u0301a", "e\u0302\u0301a|||"},
		"a character in two parts":     {"\xe1\xba", "|||"},
		"boxes":                        {"\x1b(0lqk\x1b(B q", "┌─┐ q|||"},
		"again":                        {"-\x1b[4b", "-----|||"},
		"tabs":                         {"a\tb\x1b[Zc", "a       c|||"},
		"colors are no text":           {"\x1b[38;5;1ma\x1b[48;2;1;2;3mb\x1b[m", "ab|||"},
		"titles and other texts":       {"\x1b]0;title\x07a\x1bP+q\x1b\\b\x1b_x\x1b\\c", "abc|||"},
		"a text that nobody ends":      {"\x1b]0;" + strings.Repeat("x", 9000) + "\x07ok", "ok|||"},
		"what is unknown is left out":  {"\x1b[>4;2m\x1b[?2026h\x1b=a\x1b[?1u\x1b[5 qb", "ab|||"},
		"numbers that are far too big": {"\x1b[99999999;99999999Hx\x1b[999999999A\x1b[999999999Py", "         y|||         x"},
	} {
		s := New(10, 4, nil)
		for i := range len(c.in) { // a byte at a time, as a slow program may write
			s.Draw([]byte{c.in[i]})
		}
		if got := strings.Join(s.View(0).Lines, "|"); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestAScreenTellsWhereThingsAre(t *testing.T) {
	t.Parallel()
	s := New(10, 4, nil)
	s.Draw([]byte("1\r\n2\r\n3\r\n4\r\n5\r\n6\r\n \x1b[7mpick\x1b[27m me"))
	v := s.View(0)
	if v.Row != 4 || v.Col != 9 || strings.Join(v.Scrolled, "|") != "1|2|3" || v.Marked[4] != "pick" || len(v.Marked) != 1 {
		t.Errorf("%+v", v)
	}
	if v = s.View(2); strings.Join(v.Scrolled, "|") != "3" || v.From != 2 {
		t.Errorf("since the second line: %+v", v)
	}
	s.Draw([]byte("\x1b[?25l" + strings.Repeat("x\r\n", 2*maxScrolled)))
	if v = s.View(3); v.Row != 0 || len(v.Scrolled) != maxScrolled || v.From != 2*maxScrolled+3-maxScrolled {
		t.Errorf("after many lines: row %d, %d lines from %d", v.Row, len(v.Scrolled), v.From)
	}
}

// A program that asks its terminal something waits for the answer.
func TestATerminalAnswers(t *testing.T) {
	t.Parallel()
	for asked, want := range map[string]string{
		"ab\x1b[6n": "\x1b[1;3R", "\x1b[5n": "\x1b[0n", "\x1b[c": "\x1b[?62;22c", "\x1b[>c": "\x1b[>0;0;0c", "\x1b[18t": "\x1b[8;4;10t",
		"\x1b[?2026$p": "\x1b[?2026;0$y", "\x1b]11;?\x07": "\x1b]11;rgb:0000/0000/0000\x1b\\", "\x1b]10;?\x1b\\": "\x1b]10;rgb:dddd/dddd/dddd\x1b\\",
	} {
		var got string
		s := New(10, 4, func(p []byte) { got += string(p) })
		s.Draw([]byte(asked))
		if got != want {
			t.Errorf("%q: %q, want %q", asked, got, want)
		}
	}
}

func TestKeys(t *testing.T) {
	t.Parallel()
	s := New(10, 4, nil)
	for key, want := range map[string]string{
		"Enter": "\r", "esc": "\x1b", "shift+tab": "\x1b[Z", "ctrl+c": "\x03", "Ctrl+W": "\x17", "alt+b": "\x1bb", "alt+B": "\x1bB",
		"up": "\x1b[A", "f5": "\x1b[15~", "x": "x", "G": "G", "đ": "đ", "space": " ",
		"ctrl-c": "\x03", "C-c": "\x03", "^C": "\x03", "<C-c>": "\x03", "Control+C": "\x03", "Alt+B": "\x1bB", "M-b": "\x1bb", "return": "\r", "<CR>": "\r", "shift+g": "G",
		"ArrowDown": "\x1b[B", "arrow_up": "\x1b[A", "Page Down": "\x1b[6~", "page-up": "\x1b[5~", "S-Tab": "\x1b[Z", "-": "-", "+": "+", "^": "^", "<": "<", "Del": "\x1b[3~",
	} {
		if got, err := s.Key(key); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", key, got, err, want)
		}
	}
	s.Draw([]byte("\x1b[?1h\x1b[?2004h"))
	if got, _ := s.Key("up"); got != "\x1bOA" || !s.Pastes() {
		t.Errorf("up in a program with a keypad: %q, pastes %v", got, s.Pastes())
	}
	if _, err := s.Key("super+q"); err == nil || !strings.Contains(err.Error(), "shift+tab") {
		t.Errorf("an unknown key: %v", err)
	}
	if !Moves("PgDn") || !Moves("^C") || Moves("enter") || Moves("d") {
		t.Error("which keys only move")
	}
}
