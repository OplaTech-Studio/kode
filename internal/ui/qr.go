package ui

import "strings"

const (
	sgrQR    = "\x1b[30;107m" // black on white in every theme, or a camera sees nothing
	qrMargin = 2              // light modules around the code
)

// QR draws a QR code, true for a dark module, two rows in one line of the terminal, with
// before in front of each. Without colors the light modules are drawn, for a dark terminal.
func (s Styles) QR(code [][]bool, before string) []string {
	size := len(code)
	dark := func(y, x int) bool { return y >= 0 && y < size && x >= 0 && x < size && code[y][x] }
	var lines []string
	for y := -qrMargin; y < size+qrMargin; y += 2 {
		var b strings.Builder
		for x := -qrMargin; x < size+qrMargin; x++ {
			b.WriteString(halfBlock(dark(y, x) != s.noColor, dark(y+1, x) != s.noColor))
		}
		line := b.String()
		if !s.noColor {
			line = sgrQR + line + sgrReset
		}
		lines = append(lines, before+line)
	}
	return lines
}

func halfBlock(upper, lower bool) string {
	switch {
	case upper && lower:
		return "█"
	case upper:
		return "▀"
	case lower:
		return "▄"
	}
	return " "
}
