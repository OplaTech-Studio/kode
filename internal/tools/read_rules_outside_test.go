package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The logs of truncated output live under ~/.kode, so a rule for hidden files
// of the workspace must not reach them through the name of that directory.
func TestWildcardDenyRuleLeavesOverflowLogsReadable(t *testing.T) {
	t.Parallel()
	env := newSearchEnv(t, []string{".*"}, nil)
	log := filepath.Join(env.ws.TmpDir, "logs", "shell.log")
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte("zebra-output\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := env.run(context.Background(), t, "read_file", map[string]any{"path": log})
	if out.IsError || !strings.Contains(out.Content, "zebra-output") {
		t.Errorf("read_file of an overflow log: %q", out.Content)
	}

	env.write(t, ".hidden/k.txt", "tok-hidden\n")
	out = env.run(context.Background(), t, "read_file", map[string]any{"path": filepath.Join(env.ws.WorktreeRoot, ".hidden", "k.txt")})
	if !out.IsError || strings.Contains(out.Content, "tok-hidden") {
		t.Errorf("read_file below a denied directory: %q", out.Content)
	}
}
