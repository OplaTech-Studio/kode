package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// kode saves full tool output outside the sandbox. A command that could guess
// the log name and plant a symlink there would make kode write attacker-chosen
// output into any file the user owns (~/.zshenv, ~/.ssh/authorized_keys).
func TestOverflowLogNeverFollowsPlantedSymlinks(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	logs := filepath.Join(base, "tmp", "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "zshenv")
	if err := os.WriteFile(target, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Every name the old "<tool>-<unix ms>-<seq>.log" scheme could pick in the
	// next few seconds.
	now := time.Now().UnixMilli()
	for ms := now - 200; ms < now+3000; ms++ {
		for seq := 1; seq <= 2; seq++ {
			if err := os.Symlink(target, filepath.Join(logs, fmt.Sprintf("bash-%d-%d.log", ms, seq))); err != nil {
				t.Fatal(err)
			}
		}
	}

	tr := tools.NewTruncator(tools.TruncatorOptions{MaxBytes: 64, MaxLines: 4, TmpDir: logs})
	out := tr.Truncate("bash", strings.Repeat("attacker controlled line\n", 50))

	if got, err := os.ReadFile(target); err != nil || string(got) != "original\n" {
		t.Fatalf("overflow log followed a planted symlink: target now %q (err %v)", got, err)
	}
	var saved string
	for _, field := range strings.Fields(out) {
		if strings.HasPrefix(field, logs) && strings.HasSuffix(field, ".log") {
			saved = field
		}
	}
	if saved == "" {
		t.Fatalf("no saved log path in output:\n%s", out)
	}
	info, err := os.Lstat(saved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved log %s is not a fresh 0600 regular file: %v %v", saved, info, err)
	}

	// A logs dir that is itself a symlink is refused rather than followed.
	linked := filepath.Join(base, "linked-logs")
	if err := os.Symlink(filepath.Dir(target), linked); err != nil {
		t.Fatal(err)
	}
	out = tools.NewTruncator(tools.TruncatorOptions{MaxBytes: 64, MaxLines: 4, TmpDir: linked}).
		Truncate("bash", strings.Repeat("line\n", 50))
	if strings.Contains(out, linked) {
		t.Fatalf("overflow log written through a symlinked logs dir:\n%s", out)
	}
}

// Long lines count too: what is left of an output stays within the limit.
func TestTruncatedOutputStaysWithinTheLimit(t *testing.T) {
	t.Parallel()
	const limit = 32 << 10
	tr := tools.NewTruncator(tools.TruncatorOptions{TmpDir: filepath.Join(t.TempDir(), "logs")})
	for name, line := range map[string]string{
		"long errors": "error: " + strings.Repeat("\u1ebf", 400),
		"long lines":  strings.Repeat("a", 900),
		"short lines": "ok",
	} {
		out := tr.Truncate("bash", strings.Repeat(line+"\n", 5000))
		if len(out) > limit {
			t.Errorf("%s: %d bytes are left, over the limit of %d", name, len(out), limit)
		}
		if !strings.Contains(out, "full log saved to") || !utf8.ValidString(out) {
			t.Errorf("%s: no path to the whole output, or cut inside a character:\n%.300s", name, out)
		}
	}
}

// The number of lines counts for a long log, and not for a short one or a text. What is
// left out of a log still says why a build failed.
func TestTruncateCountsLinesOfLongLogsOnly(t *testing.T) {
	t.Parallel()
	tr := tools.NewTruncator(tools.TruncatorOptions{TmpDir: filepath.Join(t.TempDir(), "logs")})
	short, long := strings.Repeat("ok\n", 340), strings.Repeat("a line of thirty bytes or so..\n", 340)
	if got := tr.Truncate("bash", short); got != short {
		t.Errorf("a log of %d bytes is cut:\n%.200s", len(short), got)
	}
	if got := tr.TruncateText("skill", long); got != long {
		t.Errorf("a text of %d bytes is cut:\n%.200s", len(long), got)
	}
	if got := tr.Truncate("bash", long); !strings.Contains(got, "[260 lines omitted]") && !strings.Contains(got, "[261 lines omitted]") {
		t.Errorf("a log of %d bytes and 340 lines is not cut:\n%.200s", len(long), got)
	}
	for _, reason := range []string{
		"    parse_test.go:42: got 3, want 4\n--- FAIL: TestParse (0.00s)", "error[E0308]: mismatched types", "src/a.ts(3,1): error TS2322: Type 'x'",
		"E   assert 3 == 4", "thread 'main' panicked at src/main.rs:4:5:", "[ERROR] COMPILATION ERROR :",
	} {
		got := tr.Truncate("bash", long+reason+"\n"+long)
		for line := range strings.SplitSeq(reason, "\n") {
			if !strings.Contains(got, line) {
				t.Errorf("the reason %q is left out", line)
			}
		}
	}
	// What tests that pass have logged does not take the place of the one that failed.
	noisy := strings.Repeat("=== RUN   TestOK\n    ok_test.go:7: fine\n--- PASS: TestOK (0.00s)\n", 200)
	if got := tr.Truncate("bash", noisy+"--- FAIL: TestBroken (0.00s)\n    broken_test.go:9: got 1\n"+noisy); !strings.Contains(got, "TestBroken") || !strings.Contains(got, "broken_test.go:9: got 1") {
		t.Errorf("the test that failed is left out:\n%s", got)
	}
	if got := tr.Truncate("bash", long+"The page  explains\n"+long); strings.Contains(got, "salient") {
		t.Errorf("a line that says nothing of a failure is one:\n%s", got)
	}
}

// Of many errors the first and the last are kept, and the model hears that there are more.
func TestTruncateKeepsTheLastOfManyErrors(t *testing.T) {
	t.Parallel()
	tr := tools.NewTruncator(tools.TruncatorOptions{TmpDir: filepath.Join(t.TempDir(), "logs")})
	log := func(errors int) string {
		var b strings.Builder
		b.WriteString(strings.Repeat("a line of thirty bytes or so..\n", 400))
		for i := range errors {
			fmt.Fprintf(&b, "error: number %d.\nsomething else\n", i+1)
		}
		b.WriteString(strings.Repeat("a line of thirty bytes or so..\n", 400))
		return b.String()
	}
	for errors, want := range map[int]struct{ first, gone, last, more string }{
		40:  {"[line 401] error: number 1.", "", "[line 479] error: number 40.", ""},
		41:  {"number 20.", "number 21.", "number 22.", "[1 more of them]"},
		300: {"number 20.", "number 21.", "[line 999] error: number 300.", "[260 more of them]"},
	} {
		got := tr.Truncate("bash", log(errors))
		if !strings.Contains(got, want.first) || !strings.Contains(got, want.last) || !strings.Contains(got, want.more) ||
			want.gone != "" && strings.Contains(got, want.gone) || want.more == "" && strings.Contains(got, "more of them") || strings.Count(got, "error: number") != 40 {
			t.Errorf("of %d errors:\n%s", errors, got)
		}
	}
}

type longTool struct{ namedTool }

func (longTool) Execute(context.Context, json.RawMessage) (tools.CallOutput, error) {
	return tools.CallOutput{Content: strings.Repeat("a line of thirty bytes or so..\n", 340)}, nil
}

// A skill arrives whole where a log of the same size does not.
func TestASkillIsNotCutByLines(t *testing.T) {
	t.Parallel()
	for name, cut := range map[string]bool{"skill": false, "deploy_log": true} {
		reg := deferringRegistry(t, []tools.Tool{longTool{namedTool{name: name}}})
		if out := execToolOK(t, reg, name, map[string]any{}); strings.Contains(out.Content, "[output truncated:") != cut {
			t.Errorf("%s: cut is not %v in %d bytes", name, cut, len(out.Content))
		}
	}
}

// Colors and the redrawn states of a progress bar cost tokens and say nothing.
func TestCommandOutputIsPlainText(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"\x1b[1;32mok\x1b[0m\tpkg\r\n 10%\r 50%\r100% done\n\x1b]0;title\x07last\r\n": "ok\tpkg\n100% done\nlast",
		"name,age\ran,3\rbo,4\r":  "name,age\nan,3\nbo,4",    // a file with the line ends of old Macs
		"\x1b]0;open\nkept\n\x07": "\x1b]0;open\nkept\n\x07", // a title that never ends hides nothing
	} {
		env := setupTestSuiteEnv(t, "acceptEdits")
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
			o.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
			o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
				return procgroup.Result{Stdout: []byte(raw)}, nil
			}
		})
		if got := execToolOK(t, reg, "bash", map[string]any{"command": "go test ./..."}).Content; got != want {
			t.Errorf("%q shows as %q, want %q", raw, got, want)
		}
	}
}

// A command that writes without end leaves a million lines. The errors near both ends are still
// found, and nobody waits for a look at all that is between them.
func TestErrorsNearTheEndsOfEndlessOutputAreFound(t *testing.T) {
	t.Parallel()
	lines := make([]string, 1_000_000)
	for i := range lines {
		lines[i] = "12345678"
	}
	lines[1000], lines[500_000], lines[999_000] = "a.go:1:2: the first", "a.go:3:4: lost in the middle", "a.go:5:6: the last"
	tr := tools.NewTruncator(tools.TruncatorOptions{MaxBytes: 30_000, MaxLines: 200})
	out := tr.Truncate("bash", strings.Join(lines, "\n"))
	for text, want := range map[string]bool{"[line 1001] a.go:1:2: the first": true, "lost in the middle": false, "[line 999001] a.go:5:6: the last": true} {
		if strings.Contains(out, text) != want {
			t.Errorf("%q is shown: %v, want %v, in\n%s", text, !want, want, out)
		}
	}
}
