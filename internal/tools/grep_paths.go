package tools

import (
	"regexp"
	"strings"
)

var (
	greps     = regexp.MustCompile(`(?:^|[\s;|&(])(?:grep|egrep|fgrep|rg)\s`)
	matchLine = regexp.MustCompile(`^([^\s:]+):\d+:`)
	bareLine  = regexp.MustCompile(`^\d+[:-]`)
)

// pathsOnce is what command printed with the name of a file once above its matches, as
// rg writes it on a terminal, and not before each of them. In measured runs the names
// were a sixth of what grep answered.
func pathsOnce(command, printed string) string {
	if !greps.MatchString(command) {
		return printed
	}
	lines := strings.Split(printed, "\n")
	out := make([]string, 0, len(lines)+8)
	for i := 0; i < len(lines); {
		m := matchLine.FindStringSubmatch(lines[i])
		end := i + 1
		for m != nil && end < len(lines) && strings.HasPrefix(lines[end], m[1]+":") && matchLine.MatchString(lines[end]) {
			end++
		}
		if end-i < 3 {
			out = append(out, lines[i:end]...)
			i = end
			continue
		}
		out = append(out, m[1])
		for _, line := range lines[i:end] {
			out = append(out, line[len(m[1])+1:])
		}
		if i = end; i < len(lines) && bareLine.MatchString(lines[i]) {
			out = append(out, "") // of another command, and so of another file
		}
	}
	return strings.Join(out, "\n")
}
