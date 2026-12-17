package ui

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// DefaultMascot is kode's own banner mascot: a small terminal creature.
const DefaultMascot = `  .----.
 ( o  o )
 |  >_  |
  '----'`

const (
	maxMascotLines = 8
	maxMascotCols  = 24
)

// ValidateMascot cleans mascot art, whether drawn by a model or read from
// ~/.kode/mascot.txt, and rejects anything that could drive the terminal or
// break the banner: escape sequences, bidi controls, tabs, invalid UTF-8, more
// than 8 rows or more than 24 columns. Code fences and blank edge rows are
// dropped and trailing spaces trimmed.
func ValidateMascot(art string) (string, error) {
	var rows []string
	for line := range strings.Lines(strings.ReplaceAll(art, "\r\n", "\n")) {
		line = strings.TrimRight(line, " \n")
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			continue
		}
		rows = append(rows, line)
	}
	for len(rows) > 0 && strings.TrimSpace(rows[0]) == "" {
		rows = rows[1:]
	}
	for len(rows) > 0 && strings.TrimSpace(rows[len(rows)-1]) == "" {
		rows = rows[:len(rows)-1]
	}
	if len(rows) == 0 {
		return "", errors.New("mascot is empty")
	}
	if len(rows) > maxMascotLines {
		return "", fmt.Errorf("mascot has %d lines, at most %d allowed", len(rows), maxMascotLines)
	}
	for _, row := range rows {
		for _, r := range row {
			if r == '\t' || r == utf8.RuneError || unsafeRune(r) {
				return "", fmt.Errorf("mascot contains a control character %U", r)
			}
		}
		if w := uniseg.StringWidth(row); w > maxMascotCols {
			return "", fmt.Errorf("mascot row is %d columns wide, at most %d allowed", w, maxMascotCols)
		}
	}
	return strings.Join(rows, "\n"), nil
}
