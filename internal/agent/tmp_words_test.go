package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// Without the sandbox a command that only looks, or works in the temporary directory of the
// project, asks nobody: a second model took a minute for each, and then the user was asked.
func TestThePlaceForTemporaryFilesIsItsOwn(t *testing.T) {
	t.Parallel()
	root, home := t.TempDir(), t.TempDir()
	tmp := filepath.Join(home, "t", "x", "s")
	if err := os.MkdirAll(filepath.Join(tmp, "copy", "internal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "copy", "internal", "a.go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(tmp, "link")); err != nil {
		t.Fatal(err)
	}
	for cmd, want := range map[string]Decision{
		`cd "$TMPDIR/copy" && sed -n 84,275p internal/a.go; echo '=== next'; sed -n 1,5p internal/a.go`: DecisionAllow,
		`cd $TMPDIR/copy && grep -n foo internal/a.go | head -20`:                                       DecisionAllow,
		`cat "$TMPDIR/a.txt"`:                          DecisionAllow,
		`grep -rn foo "$TMPDIR"`:                       DecisionAllow,
		`cp go.mod "$TMPDIR/x.mod"`:                    DecisionAllow,
		`mkdir -p "$TMPDIR/a" && cp a.go "$TMPDIR/a/"`: DecisionAllow,
		`mv a.go "$TMPDIR/a.go"`:                       DecisionAllow,
		`mv "$TMPDIR/a.go" .`:                          DecisionAllow,
		`rm -rf "$TMPDIR/a"`:                           DecisionAllow,
		`echo "=== a"`:                                 DecisionAllow,

		`rm -rf "$TMPDIR"`:                                  DecisionAsk,
		`cd "$TMPDIR/copy" && git status`:                   DecisionAsk, // its files may name a program
		`cd "$TMPDIR/copy" && ./run.sh`:                     DecisionAsk,
		`"$TMPDIR/run.sh"`:                                  DecisionAsk,
		`cat "$TMPDIR/../../../config.yaml"`:                DecisionAsk,
		`cat "$TMPDIR/link/passwd"`:                         DecisionAsk,
		`ln -s / "$TMPDIR/l" && cat "$TMPDIR/l/etc/passwd"`: DecisionAsk,
		`TMPDIR=/etc; cat "$TMPDIR/passwd"`:                 DecisionAsk,
		`export TMPDIR=/etc && cat "$TMPDIR/passwd"`:        DecisionAsk,
		`cat "$TMPDIR/$(whoami)"`:                           DecisionAsk,
		`cp ~/.ssh/id "$TMPDIR/k"`:                          DecisionAsk,
		`touch './--pre=sh' && rg x *`:                      DecisionAsk, // the pattern matches it by then
		`mkdir ./-S && grep -r x *`:                         DecisionAsk,
		`mv . "$TMPDIR/gone"`:                               DecisionAsk,
		`mv ` + root + ` "$TMPDIR/gone"`:                    DecisionAsk,
		`mv "$TMPDIR" gone`:                                 DecisionAsk,
		`cd "$TMPDIR/copy" && go list .`:                    DecisionAsk, // go asks git there
		`cat "$TMPDIR/tree/l$$/secret.txt"`:                 DecisionAsk,
		`echo =ls`:                                          DecisionAsk,
		`echo ''=ls`:                                        DecisionAsk,
	} {
		for _, mode := range []string{"auto", "acceptEdits"} {
			auth, err := NewAuthorizer(AuthorizerOptions{
				Config: config.PermissionsConfig{DefaultMode: mode}, WorktreeRoot: root, HomeKodeDir: home, SandboxTmpDir: tmp, SandboxAvailable: true, SandboxOff: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := auth.EvaluateShell(cmd); got.Decision != want {
				t.Errorf("%s: %s: %s (%s), want %s", mode, cmd, got.Decision, got.Reason, want)
			}
		}
	}
}
