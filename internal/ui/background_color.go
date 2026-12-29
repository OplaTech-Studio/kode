package ui

import (
	"bytes"
	"strconv"
	"strings"
)

const askBackground = "\x1b]11;?\x1b\\"

// The mint of the accent has a contrast of 10 on a dark terminal and of less than 2 on a
// white one, where the same hue has to be darker.
var (
	accentInk     = []byte("38;2;94;219;184")
	accentOnLight = []byte("38;2;0;118;91")
)

// AskBackground asks the terminal for the color of its background, which the accent has to
// stand out from. The answer comes with the keys, so fullscreen has to be on already.
func (s *Screen) AskBackground() {
	if s.Active() {
		s.signal(askBackground)
	}
}

// backgroundSaid takes the terminal's answer to askBackground and draws the screen anew
// when it is a light one.
func (s *Screen) backgroundSaid(answer string) {
	color, ok := strings.CutPrefix(answer, "11;rgb:")
	if s == nil || !ok {
		return
	}
	light, ok := isLight(strings.TrimRight(color, "\x1b"))
	if !ok {
		return
	}
	s.mu.Lock()
	changed := s.light != light
	s.light = light
	s.mu.Unlock()
	if changed {
		s.repaint()
	}
}

// isLight reports whether color, as in ffff/ffff/f0f0, is nearer to white than to black.
func isLight(color string) (light, ok bool) {
	parts := strings.Split(color, "/")
	if len(parts) != 3 {
		return false, false
	}
	luma := 0.0
	for i, weight := range []float64{0.299, 0.587, 0.114} {
		v, err := strconv.ParseUint(parts[i], 16, 16)
		if err != nil {
			return false, false
		}
		luma += weight * float64(v) / float64(uint64(1)<<(4*len(parts[i]))-1)
	}
	return luma > 0.5, true
}

// inkLocked is frame in colors that can be read on the background.
func (s *Screen) inkLocked(frame []byte) []byte {
	if !s.light {
		return frame
	}
	return bytes.ReplaceAll(frame, accentInk, accentOnLight)
}
