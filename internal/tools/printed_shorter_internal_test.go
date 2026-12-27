package tools

import "testing"

func TestTheNameOfAFileIsWrittenOnceAboveItsMatches(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ command, printed, want string }{
		{"grep -rn x .", "a.go:1:x\na.go:2:x: y\na.go:9:a.go:1:x\nb.go:3:x\nb.go:4:x\n", "a.go\n1:x\n2:x: y\n9:a.go:1:x\nb.go:3:x\nb.go:4:x\n"},
		{"cd /x && rg -n x | head -5; grep -n y c.go", "a/b.go:1:x\na/b.go:2:x\na/b.go:3:x\n7:y\n8:y", "a/b.go\n1:x\n2:x\n3:x\n\n7:y\n8:y"},
		{"go vet ./...", "a.go:1:2: x\na.go:2:2: x\na.go:3:2: x", "a.go:1:2: x\na.go:2:2: x\na.go:3:2: x"},
		{"grep -rl x .", "a.go\nb.go\nc.go", "a.go\nb.go\nc.go"},
		{"grep -c x *.go", "a.go:1\na.go:2\na.go:3", "a.go:1\na.go:2\na.go:3"},
		{"grep x a", "", ""},
	} {
		if got := pathsOnce(tc.command, tc.printed); got != tc.want {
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
	if got := shorter("cat notes", "a\nb"); got != "a\nb" {
		t.Errorf("became %q", got)
	}
}
