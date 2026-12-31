//go:build integration

package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// A shell in a terminal is held by the sandbox like any command: it draws, takes keys and
// Ctrl+C, and reaches no file outside the project and no terminal of somebody else.
func TestIntegrationAShellInATerminalStaysInTheSandbox(t *testing.T) {
	t.Parallel()
	ws, home, reg, ctx := setupSandboxedBackgroundRegistry(t)
	call := func(tool string, args map[string]any) string {
		t.Helper()
		out, err := reg.Execute(ctx, tool, mustJSON(t, args))
		if err != nil || out.IsError {
			t.Fatalf("%s %v: %+v, %v", tool, args, out, err)
		}
		return out.Content
	}
	say := func(line, want string) string {
		t.Helper()
		got := call("terminal_type", map[string]any{"id": "bg_1", "text": line + "\n", "wait_for": want, "wait_ms": 10000})
		if !strings.Contains(got, want) || strings.Contains(got, "did not come") {
			t.Fatalf("%s: no %q in\n%s", line, want, got)
		}
		return got
	}
	if got := call("terminal_start", map[string]any{"command": "zsh -f", "cols": 90, "rows": 20}); !strings.Contains(got, "started bg_1") {
		t.Fatalf("start: %s", got)
	}
	say("PS1='go> '; echo size $(stty size)", "size 20 90")
	say("[ -t 0 ] && [ -t 1 ] && : > /dev/tty && echo has a terminal", "\n")

	call("terminal_type", map[string]any{"id": "bg_1", "text": "sleep 60\n"})
	begun := time.Now()
	call("terminal_type", map[string]any{"id": "bg_1", "keys": []string{"ctrl+c"}})
	say("echo back$((1+1))", "back2")
	if took := time.Since(begun); took > 20*time.Second {
		t.Errorf("ctrl+c did not end the program: %s", took)
	}

	theirs, err := procgroup.OpenTerminal(80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer theirs.Close()
	say("(echo stolen > "+theirs.Name()+") 2>/dev/null || echo write$((1+1))", "write2")
	say("(head -c1 < "+theirs.Name()+") 2>/dev/null || echo read$((1+1))", "read2")
	outside := filepath.Join(home, "escaped.txt")
	say("(echo x > "+outside+") 2>/dev/null || echo out$((1+1))", "out2")
	if _, err := os.Stat(outside); err == nil {
		t.Error("it wrote outside the project")
	}
	say("echo inside > src/made.txt; cat src/made.txt; echo made$((1+1))", "made2")
	if _, err := os.Stat(filepath.Join(ws.WorktreeRoot, "src", "made.txt")); err != nil {
		t.Error(err)
	}
	if got := call("bash_kill", map[string]any{"id": "bg_1"}); !strings.Contains(got, "bg_1") {
		t.Errorf("kill: %s", got)
	}
}
