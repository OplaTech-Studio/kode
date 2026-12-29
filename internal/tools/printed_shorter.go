package tools

import (
	"regexp"
	"strings"
)

var (
	greps     = regexp.MustCompile(`(?:^|[;|&(\n])\s*(?:\w+=\S*\s+|(?:xargs|sudo|git|time|nice|env|command)\s+(?:-\S+\s+(?:[^\s-]\S*\s+)??)*)*(?:[\w./-]*/)?(?:grep|egrep|fgrep|rg)\s`)
	goTests   = regexp.MustCompile(`\bgo\s+test\b`)
	matchLine = regexp.MustCompile(`^([^\s:]+):\d+:`)
	bareLine  = regexp.MustCompile(`^\d+[:-]`)
	clockName = regexp.MustCompile(`(?:^|[^\w.])(?:\d{4}-\d\d-\d\d[Tt_])?\d{1,2}$`)

	testStep   = regexp.MustCompile(`^=== (?:RUN|PAUSE|CONT|NAME)\s+(\S+)$`)
	testResult = regexp.MustCompile(`^\s*--- (?:PASS|FAIL|SKIP): (\S+) `)
	packageEnd = regexp.MustCompile(`^(?:ok|FAIL|\?)\s+\S`)
)

// shorter is what command printed for the model, without what says nothing.
func shorter(command, printed string) string {
	if greps.MatchString(command) {
		printed = pathsOnce(printed, 3)
	}
	if goTests.MatchString(command) && strings.Contains(printed, "=== RUN") {
		printed = withoutTestSteps(printed)
	}
	return printed
}

// withoutTestSteps leaves out that a test of "go test -v" began, waited and went on,
// when its result is there and no line of its own follows. A test without a result is
// the one that hung.
func withoutTestSteps(printed string) string {
	lines := strings.Split(printed, "\n")
	var out []string
	var ended map[string]bool
	for i, line := range lines {
		if i == 0 || packageEnd.MatchString(lines[i-1]) {
			ended = testsEnded(lines[i:])
		}
		m := testStep.FindStringSubmatch(line)
		if m != nil && ended[m[1]] && i+1 < len(lines) && (testStep.MatchString(lines[i+1]) || testResult.MatchString(lines[i+1])) {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// testsEnded are the tests with a result up to the end of the package that lines begin
// with. Those of the next one may have the same names.
func testsEnded(lines []string) map[string]bool {
	ended := map[string]bool{}
	for _, line := range lines {
		if m := testResult.FindStringSubmatch(line); m != nil {
			ended[m[1]] = true
		}
		if packageEnd.MatchString(line) {
			break
		}
	}
	return ended
}

// pathsOnce is what grep printed with the name of a file once above its matches, as rg
// writes it on a terminal, and not before each of them, where a file has least or more. In
// measured runs the names were a sixth of what grep answered. Nothing changes when the
// answer would be cut for its length, as the lines after the cut would lose their file.
func pathsOnce(printed string, least int) string {
	lines := strings.Split(printed, "\n")
	out := make([]string, 0, len(lines)+8)
	for i := 0; i < len(lines); {
		m := matchLine.FindStringSubmatch(lines[i])
		if m != nil && clockName.MatchString(m[1]) {
			m = nil // the time of a log line, not a file and its line
		}
		end := i + 1
		for m != nil && end < len(lines) && strings.HasPrefix(lines[end], m[1]+":") && matchLine.MatchString(lines[end]) {
			end++
		}
		if m == nil || end-i < least {
			out = append(out, lines[i:end]...)
			i = end
			continue
		}
		out = append(out, m[1])
		for _, line := range lines[i:end] {
			out = append(out, line[len(m[1])+1:])
		}
		if i = end; i < len(lines) && bareLine.MatchString(lines[i]) && !matchLine.MatchString(lines[i]) {
			out = append(out, "") // of another command, and so of another file
		}
	}
	// Notes and the exit code come after it, and count too.
	if once := strings.Join(out, "\n"); len(out) < defaultMaxInlineLines-10 && len(once) < defaultMaxInlineBytes-2<<10 {
		return once
	}
	return printed
}
