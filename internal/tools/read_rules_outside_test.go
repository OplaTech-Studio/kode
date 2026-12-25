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

// The bash tool tells the model to put temporary files in $TMPDIR, which is below
// ~/.kode too. An agent took a screenshot there and could not look at it.
func TestWhatACommandLeftInTmpdirCanBeReadAndNothingBehindIt(t *testing.T) {
	t.Parallel()
	env := newSearchEnv(t, nil, nil)
	tmp, home := env.ws.SandboxTmpDir, env.ws.HomeDir
	if err := os.MkdirAll(filepath.Join(tmp, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(home, ".env")
	for path, text := range map[string]string{filepath.Join(tmp, "out", "a.txt"): "seen\n", secret: "KEY=hidden\n"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secret, filepath.Join(tmp, "soft")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(tmp, "hard")); err != nil {
		t.Fatal(err)
	}
	for path, readable := range map[string]bool{
		filepath.Join(tmp, "out", "a.txt"): true, "$TMPDIR/out/a.txt": true,
		"$TMPDIR/soft": false, "$TMPDIR/hard": false, filepath.Join(tmp, "hard"): false,
		"$TMPDIR/../../../../.env": false, "$TMPDIR/..": false, secret: false,
	} {
		out := env.run(context.Background(), t, "read_file", map[string]any{"path": path})
		if strings.Contains(out.Content, "hidden") || out.IsError == readable || readable && !strings.Contains(out.Content, "seen") {
			t.Errorf("read_file %s: %+v", path, out)
		}
	}
}
