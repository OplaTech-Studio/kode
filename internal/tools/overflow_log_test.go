package tools_test

import (
	"context"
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
