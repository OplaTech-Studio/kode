package ui

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// The accent of a dark terminal cannot be read on a white one: what stands there already is
// drawn again in the darker ink once the terminal has told its color.
func TestTheAccentIsDarkOnALightTerminal(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer string
		light  bool
	}{
		"white":            {"\x1b]11;rgb:ffff/ffff/ffff\x1b\\", true},
		"solarized light":  {"\x1b]11;rgb:fd/f6/e3\a", true},
		"nearly black":     {"\x1b]11;rgb:1616/1616/1a1a\x1b\\", false},
		"no color at all":  {"\x1b]11;?\a", false},
		"another question": {"\x1b]10;rgb:ffff/ffff/ffff\a", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 16)
			line := r.readLine()
			r.waitPrompt(t)
			if _, err := io.WriteString(r.scr, NewStyles(false).Accent("a border")+"\n"); err != nil {
				t.Fatal(err)
			}
			r.waitText(t, "a border")
			r.typeKeys(t, tc.answer+"x\r")
			wantLine(t, line, "x")
			r.scr.paintNow()
			last := r.buf.String()
			last = last[strings.LastIndex(last, "a border")-40:]
			if dark := strings.Contains(last, string(accentOnLight)); dark != tc.light {
				t.Errorf("drawn as %q", last)
			}
		})
	}
	var asked bytes.Buffer
	s := NewScreen(&asked, screenTTY{80, 24}, NewStyles(true))
	s.AskBackground()
	if got := asked.String(); got != "" {
		t.Errorf("a screen that is off asks %q", got)
	}
}
