package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Touched-coverage: a change whose executable lines no test runs is reported
// loudly (a GitHub warning annotation and a job summary line). It never fails
// the build: coverage is evidence for the reviewer, not a gate.

type lineRange struct{ start, end int }

// parseTouchedLines reads `git diff -U0` output and returns, per file, the
// line ranges the change added or rewrote on the new side.
func parseTouchedLines(r io.Reader) (map[string][]lineRange, error) {
	out := map[string][]lineRange{}
	file := ""
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "+++ "):
			file = strings.TrimPrefix(strings.TrimPrefix(line, "+++ "), "b/")
			if file == "/dev/null" {
				file = ""
			}
		case strings.HasPrefix(line, "@@ ") && file != "":
			// @@ -a[,b] +c[,d] @@
			fields := strings.Fields(line)
			if len(fields) < 3 || !strings.HasPrefix(fields[2], "+") {
				return nil, fmt.Errorf("malformed hunk header %q", line)
			}
			startText, countText, hasCount := strings.Cut(strings.TrimPrefix(fields[2], "+"), ",")
			start, err := strconv.Atoi(startText)
			if err != nil {
				return nil, fmt.Errorf("hunk header %q: %w", line, err)
			}
			count := 1
			if hasCount {
				if count, err = strconv.Atoi(countText); err != nil {
					return nil, fmt.Errorf("hunk header %q: %w", line, err)
				}
			}
			if count > 0 {
				out[file] = append(out[file], lineRange{start, start + count - 1})
			}
		}
	}
	return out, sc.Err()
}

type coverBlock struct {
	lineRange
	count int
}

// parseCoverProfile reads a Go cover profile into blocks per repository
// path. With -coverpkg every test binary reports every block, so a block is
// covered when any report of it has a non-zero count.
func parseCoverProfile(r io.Reader, module string) (map[string][]coverBlock, error) {
	merged := map[string]map[lineRange]int{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		// path/file.go:start.col,end.col statements count
		loc, rest, ok := strings.Cut(line, " ")
		fields := strings.Fields(rest)
		path, span, ok2 := strings.Cut(loc, ":")
		from, to, ok3 := strings.Cut(span, ",")
		if !ok || !ok2 || !ok3 || len(fields) != 2 {
			return nil, fmt.Errorf("malformed cover line %q", line)
		}
		startLine, err1 := strconv.Atoi(strings.Split(from, ".")[0])
		endLine, err2 := strconv.Atoi(strings.Split(to, ".")[0])
		count, err3 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || err3 != nil {
			return nil, fmt.Errorf("malformed cover line %q", line)
		}
		file := strings.TrimPrefix(strings.TrimPrefix(path, module), "/")
		if merged[file] == nil {
			merged[file] = map[lineRange]int{}
		}
		key := lineRange{startLine, endLine}
		merged[file][key] = max(merged[file][key], count)
	}
	out := map[string][]coverBlock{}
	for file, blocks := range merged {
		for r, c := range blocks {
			out[file] = append(out[file], coverBlock{r, c})
		}
	}
	return out, sc.Err()
}

type uncoveredHunk struct {
	file string
	lineRange
}

// findUncoveredHunks returns the hunks that touch executable code (lines
// inside a cover block) of which no line ran under any test. Hunks of only
// comments, declarations or imports touch no block and are not reported.
func findUncoveredHunks(touched map[string][]lineRange, blocks map[string][]coverBlock) []uncoveredHunk {
	var out []uncoveredHunk
	for file, ranges := range touched {
		for _, r := range ranges {
			executable, covered := false, false
			for _, b := range blocks[file] {
				if b.end < r.start || b.start > r.end {
					continue
				}
				executable = true
				covered = covered || b.count > 0
			}
			if executable && !covered {
				out = append(out, uncoveredHunk{file, r})
			}
		}
	}
	slices.SortFunc(out, func(a, b uncoveredHunk) int {
		return strings.Compare(fmt.Sprintf("%s:%09d", a.file, a.start), fmt.Sprintf("%s:%09d", b.file, b.start))
	})
	return out
}

const touchedCoverageSubcommand = "touched-coverage"

func init() { testSubcommands[touchedCoverageSubcommand] = runTouchedCoverage }

// runTouchedCoverage reads a `git diff -U0` file and a cover profile and
// warns about every touched hunk no test runs. `make touched-coverage` runs it.
func runTouchedCoverage() {
	fail := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
		os.Exit(1)
	}
	if len(os.Args) != 4 {
		fail("usage: %s %s <diff> <cover profile>", os.Args[0], touchedCoverageSubcommand)
	}
	module, err := readModulePath("go.mod")
	if err != nil {
		fail("%v", err)
	}
	diff, err := os.Open(os.Args[2])
	if err != nil {
		fail("%v", err)
	}
	defer func() { _ = diff.Close() }()
	touched, err := parseTouchedLines(diff)
	if err != nil {
		fail("%v", err)
	}
	profile, err := os.Open(os.Args[3])
	if err != nil {
		fail("%v", err)
	}
	defer func() { _ = profile.Close() }()
	blocks, err := parseCoverProfile(profile, module)
	if err != nil {
		fail("%v", err)
	}
	hunks := findUncoveredHunks(touched, blocks)
	var summary strings.Builder
	fmt.Fprintf(&summary, "### Touched code without test coverage: %d hunk(s)\n\n", len(hunks))
	for _, h := range hunks {
		fmt.Printf("::warning file=%s,line=%d,endLine=%d,title=No test runs this change::%s:%d-%d is changed code that no test executes; add a test that exercises it.\n",
			h.file, h.start, h.end, h.file, h.start, h.end)
		fmt.Fprintf(&summary, "- `%s:%d-%d`\n", h.file, h.start, h.end)
	}
	fmt.Print(summary.String())
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			fail("%v", err)
		}
		_, _ = f.WriteString(summary.String())
		_ = f.Close()
	}
}

func readModulePath(goMod string) (string, error) {
	raw, err := os.ReadFile(goMod)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if m, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(m), nil
		}
	}
	return "", fmt.Errorf("%s: no module line", goMod)
}

func TestTouchedCoverageFindsUncoveredChanges(t *testing.T) {
	t.Parallel()

	const diff = `diff --git a/internal/p/a.go b/internal/p/a.go
--- a/internal/p/a.go
+++ b/internal/p/a.go
@@ -10,0 +11,3 @@ func covered() {
@@ -30 +33,2 @@ func uncovered() {
@@ -50,2 +55,0 @@ func removedOnly() {
@@ -60 +62 @@ // only a comment
diff --git a/internal/p/gone.go b/internal/p/gone.go
--- a/internal/p/gone.go
+++ /dev/null
@@ -1,3 +0,0 @@
`
	const profile = `mode: set
example.com/m/internal/p/a.go:9.20,14.2 3 0
example.com/m/internal/p/a.go:9.20,14.2 3 1
example.com/m/internal/p/a.go:32.10,36.2 2 0
example.com/m/internal/p/b.go:1.1,2.2 1 0
`
	touched, err := parseTouchedLines(strings.NewReader(diff))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]lineRange{"internal/p/a.go": {{11, 13}, {33, 34}, {62, 62}}}
	if fmt.Sprint(touched) != fmt.Sprint(want) {
		t.Fatalf("touched = %v, want %v", touched, want)
	}
	blocks, err := parseCoverProfile(strings.NewReader(profile), "example.com/m")
	if err != nil {
		t.Fatal(err)
	}
	got := findUncoveredHunks(touched, blocks)
	if len(got) != 1 || got[0] != (uncoveredHunk{"internal/p/a.go", lineRange{33, 34}}) {
		t.Fatalf("uncovered = %+v, want only internal/p/a.go:33-34 (a block reported covered by one binary counts as covered; comments are not code)", got)
	}

	if _, err := parseTouchedLines(strings.NewReader("+++ b/x.go\n@@ garbage\n")); err == nil {
		t.Error("a malformed hunk header must be an error, not a silent pass")
	}
	if _, err := parseCoverProfile(strings.NewReader("mode: set\nnot a cover line\n"), "m"); err == nil {
		t.Error("a malformed cover line must be an error, not a silent pass")
	}
}
