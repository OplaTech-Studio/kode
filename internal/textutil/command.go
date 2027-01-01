package textutil

import "strings"

// SplitCommand splits a "/name args" line. ok is false for a line that is no command,
// including "/usr/bin/foo fails, why?", which is a question about a path. name is in lower
// case, and empty for a bare "/".
func SplitCommand(line string) (name, args string, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(line), "/")
	if !found {
		return "", "", false
	}
	name = rest
	if at := strings.IndexAny(rest, " \t\n"); at >= 0 {
		name, args = rest[:at], strings.TrimSpace(rest[at+1:])
	}
	if strings.Contains(name, "/") {
		return "", "", false
	}
	return strings.ToLower(name), args, true
}

// IsCommand reports whether line is one, as SplitCommand sees it.
func IsCommand(line string) bool {
	_, _, ok := SplitCommand(line)
	return ok
}
