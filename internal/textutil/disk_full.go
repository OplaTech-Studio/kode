package textutil

import (
	"slices"
	"strings"
)

// SaysDiskFull reports whether text has what the system, git or SQLite says of a disk without
// room. Of a program that failed for it there is often only what it printed.
func SaysDiskFull(text string) bool {
	text = strings.ToLower(text)
	return slices.ContainsFunc([]string{"no space left on device", "out of diskspace", "disk is full", "disk quota exceeded"}, func(says string) bool {
		return strings.Contains(text, says)
	})
}
