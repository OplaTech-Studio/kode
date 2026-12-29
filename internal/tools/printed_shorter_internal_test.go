package tools

import (
	"fmt"
	"strings"
	"testing"
)

func TestTheNameOfAFileIsWrittenOnceAboveItsMatches(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ command, printed, want string }{
		{"grep -rn x .", "a.go:1:x\na.go:2:x: y\na.go:9:a.go:1:x\nb.go:3:x\nb.go:4:x\n", "a.go\n1:x\n2:x: y\n9:a.go:1:x\nb.go:3:x\nb.go:4:x\n"},
		{"cd /x && rg -n x | head -5; grep -n y c.go", "a/b.go:1:x\na/b.go:2:x\na/b.go:3:x\n7:y\n8:y", "a/b.go\n1:x\n2:x\n3:x\n\n7:y\n8:y"},
		{"go vet ./...", "a.go:1:2: x\na.go:2:2: x\na.go:3:2: x", "a.go:1:2: x\na.go:2:2: x\na.go:3:2: x"},
		{"grep ERROR app.log", "2026-12-29T10:11:12Z ERROR a\n2026-12-29T10:42:55Z ERROR b\n2026-12-29T10:43:01Z ERROR c", "2026-12-29T10:11:12Z ERROR a\n2026-12-29T10:42:55Z ERROR b\n2026-12-29T10:43:01Z ERROR c"},
		{"grep y app.log", "[12:34:56] y\n[12:34:57] y\n[12:34:58] y", "[12:34:56] y\n[12:34:57] y\n[12:34:58] y"},
		{"grep y app.log", "ts=2026-12-29T12:34:56Z y\nts=2026-12-29T12:34:57Z y\nts=2026-12-29T12:34:58Z y", "ts=2026-12-29T12:34:56Z y\nts=2026-12-29T12:34:57Z y\nts=2026-12-29T12:34:58Z y"},
		{"kubectl logs x | grep y", "10:11:12 y\n10:11:13 y\n10:11:14 y", "10:11:12 y\n10:11:13 y\n10:11:14 y"},
		{"grep -rl x .", "a.go\nb.go\nc.go", "a.go\nb.go\nc.go"},
		{"grep -c x *.go", "a.go:1\na.go:2\na.go:3", "a.go:1\na.go:2\na.go:3"},
		{"grep x a", "", ""},
		{`cat "my grep notes.txt"`, "a.go:1:x\na.go:2:x\na.go:3:x", "a.go:1:x\na.go:2:x\na.go:3:x"},
		{"LC_ALL=C nice -n 5 grep -n x a", "a.go:1:x\na.go:2:x\na.go:3:x", "a.go\n1:x\n2:x\n3:x"},
		{"sudo cat grep notes", "a.go:1:x\na.go:2:x\na.go:3:x", "a.go:1:x\na.go:2:x\na.go:3:x"},
		{"grep -rn x .", "a.go:1:x\na.go:2:x\na.go:3:x\n2024-notes.md:5:x", "a.go\n1:x\n2:x\n3:x\n2024-notes.md:5:x"},
		{"find . | xargs /usr/bin/grep -n x", "a.go:1:x\na.go:2:x\na.go:3:x", "a.go\n1:x\n2:x\n3:x"},
	} {
		if got := shorter(tc.command, tc.printed); got != tc.want {
			t.Errorf("%s:\n%q\nwant\n%q", tc.command, got, tc.want)
		}
	}
}

// A person is asked about the command as it will run, and what is in quotes for another
// program stays theirs.
func TestWhereATmpPathBeginsAWord(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]bool{
		"cat > /tmp/kode-none-q": true, "sh </tmp/kode-none-q": true, "cp /tmp/kode-none-q x": true,
		`python3 -c 'open("/tmp/kode-none-q")'`: false, "make test ARGS=/tmp/kode-none-q": false,
	} {
		if moved, _, words := tmpInside(command, "/d"); words != want || moved == command {
			t.Errorf("%s: %s, %v", command, moved, words)
		}
	}
}

func TestTheStepsOfATestAreLeftOut(t *testing.T) {
	t.Parallel()
	const printed = `=== RUN   TestA
=== PAUSE TestA
=== RUN   TestB
    b_test.go:9: said by B
=== RUN   TestB/part
--- FAIL: TestB (0.00s)
    --- FAIL: TestB/part (0.00s)
=== CONT  TestA
--- PASS: TestA (0.00s)
=== RUN   TestHangs
panic: test timed out after 1s
FAIL`
	const want = `=== RUN   TestB
    b_test.go:9: said by B
--- FAIL: TestB (0.00s)
    --- FAIL: TestB/part (0.00s)
--- PASS: TestA (0.00s)
=== RUN   TestHangs
panic: test timed out after 1s
FAIL`
	if got := shorter("go test -v ./...", printed); got != want {
		t.Errorf("got\n%s", got)
	}
	if got := shorter("cat log.txt", printed); got != printed {
		t.Errorf("a saved log became\n%s", got)
	}
	// Another package has a test of the same name, which ended.
	const two = "=== RUN   TestA\n--- PASS: TestA (0.00s)\nok  \tc\t0.1s\n=== RUN   TestA\n=== PAUSE TestA\n=== RUN   TestB\n--- PASS: TestB (0.00s)\nFAIL\td\t1s"
	if got, want := shorter("go test -v ./...", two), "--- PASS: TestA (0.00s)\nok  \tc\t0.1s\n=== RUN   TestA\n=== PAUSE TestA\n--- PASS: TestB (0.00s)\nFAIL\td\t1s"; got != want {
		t.Errorf("two packages:\n%s", got)
	}
}

// Names stay before each match when the answer is cut: its end would have no file.
func TestALongAnswerOfGrepKeepsItsNames(t *testing.T) {
	t.Parallel()
	var long strings.Builder
	for f := range 80 {
		for l := range 3 {
			_, _ = fmt.Fprintf(&long, "dir/file%d.go:%d:x\n", f, l+1)
		}
	}
	if got := shorter("grep -rn x .", long.String()); got != long.String() {
		t.Errorf("%d lines became %d", strings.Count(long.String(), "\n"), strings.Count(got, "\n"))
	}
}
