package agent

import (
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// foldVolumeName is s as a macOS volume compares names: case-insensitively, by
// full Unicode case folding ("\u017f" opens "s", "ss" opens "\u00df"), which
// lowercasing alone does not do.
func foldVolumeName(s string) string {
	// Lowercased too: cases.Fold leaves the two cases of Cherokee apart.
	return strings.ToLower(cases.Fold().String(norm.NFD.String(s)))
}
