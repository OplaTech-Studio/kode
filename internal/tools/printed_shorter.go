package tools

import (
	"regexp"
	"strings"
)

var (
	greps     = regexp.MustCompile(`(?:^|[\s;|&(])(?:grep|egrep|fgrep|rg)\s`)
	matchLine = regexp.MustCompile(`^([^\s:]+):\d+:`)
	bareLine  = regexp.MustCompile(`^\d+[:-]`)

	testStep   = regexp.MustCompile(`^=== (?:RUN|PAUSE|CONT|NAME)\s+(\S+)$`)
	testResult = regexp.MustCompile(`(?m)^\s*--- (?:PASS|FAIL|SKIP): (\S+) `)
)

// shorter is what command printed for the model, without what says nothing.
func shorter(command, printed string) string {
	return withoutTestSteps(pathsOnce(command, printed))
}

// withoutTestSteps leaves out that a test of "go test -v" began, waited and went on,
// when its result is there and no line of its own follows. A test without a result is
// the one that hung.
func withoutTestSteps(printed string) string {
	if !strings.Contains(printed, "=== RUN") {
		return printed
	}
	ended := map[string]bool{}
	for _, m := range testResult.FindAllStringSubmatch(printed, -1) {
		ended[m[1]] = true
	}
	lines := strings.Split(printed, "\n")
	out := lines[:0:0]
	for i, line := range lines {
		m := testStep.FindStringSubmatch(line)
		if m != nil && ended[m[1]] && i+1 < len(lines) && (testStep.MatchString(lines[i+1]) || testResult.MatchString(lines[i+1])) {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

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
