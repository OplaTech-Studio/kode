package agent_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A model that tries something out makes a directory in the temporary place and goes into
// it. Refused, it puts its files into the project.
func TestAutoModeGoesIntoADirectoryThatMktempHasMade(t *testing.T) {
	t.Parallel()
	auto := func(cfg config.PermissionsConfig) fixture {
		cfg.DefaultMode = "auto"
		f := newFixture(t, cfg, true)
		if err := os.MkdirAll(filepath.Join(f.kodeHome, "t", "1a2b3c4d5e", "s"), 0o700); err != nil {
			t.Fatal(err)
		}
		return f
	}
	runShellCases(t, auto(config.PermissionsConfig{}), allow(
		`d=$(mktemp -d "$TMPDIR/try.XXXX") && cd "$d" && cat > main.go <<'EOF'`+"\npackage main\nEOF\ngo run main.go",
		`T="$(mktemp -d "${TMPDIR:-/tmp}/age.XXXXXX")"; cp -R . "$T/"; cd "$T" && go test ./...`,
		`cd "$(mktemp -d)" && git init -q . && ls`,
		"d=$(mktemp -d)\ntrap 'rm -rf \"$d\"' EXIT\ncd \"${d}\"\nls",
		`d=$(mktemp -d -t try.XXXX) || exit 1; cd "$d"; touch x`,
		`d=$(mktemp -qd) && (cd "$d" && touch x) && ls`,
		`D="$TMPDIR/try" && mkdir -p "$D"; cd "$D" && ls`, `mkdir -p x && D="$TMPDIR/try" && cd "$D" && ls`,
		`D="${TMPDIR:-/tmp}/try_$$"; mkdir -p "$D"; cp -r . "$D/"; sed -i s/a/b/ "$D/x"; cd "$D" && python3 x.py; rm -rf "$D"`,
		`D="$TMPDIR/try"; python3 - "$D" <<'EOF'`+"\nD=1\nEOF\ngrep x \"$D/a\" | head -3; cat > \"$D/b/x\" <<'EOF'\nD=/etc\nEOF\ncd $D/b && go test ./...",
	))
	f := auto(config.PermissionsConfig{DenyPaths: []string{"secret.txt"}})
	for _, cmd := range []string{
		// What the variable holds is not known, or not that directory.
		`cd "$d" && ls`, `d=$(mktemp -d); d=/etc; cd "$d" && cat passwd`, `d=$(mktemp -d); read d < x; cd "$d" && ls`,
		`d=$(mktemp -d); export d=/etc; cd "$d"`, `d=$(mktemp -d); d+=/../..; cd "$d"`, `d=$(mktemp -d); for d in /etc; do cd "$d"; done`,
		`d=$(mktemp -d); printf -v d /etc; cd "$d"`, `d=$(mktemp -d); { d=/etc; }; cd "$d"`, `d=$(mktemp -d); sh -c 'd=/etc; cd "$d"; cat passwd'`,
		`d=$(mktemp -d) & cd "$d"`, `d=$(mktemp -d) || d=/etc; cd "$d"`, `true && d=/etc || d=$(mktemp -d); cd "$d"`, `d=$(mktemp -d); unset e; cd "$e"`,
		`D="$TMPDIR/try"; D=/etc; cd "$D"`, `D="$TMPDIR/try"; read D < x; cd "$D"`, `D="$TMPDIR/try"; cat x | read D; cd "$D"`, `D="$TMPDIR/try" | cat; cd "$D"`,
		`D="$TMPDIR/try"; cd "$D/../../../.."`, `D="$TMPDIR/../../../.."; cd "$D"`, `D="$TMPDIR/$x"; cd "$D"`, `D="$TMPDIR/try"; trap 'D=/etc' DEBUG; cd "$D"`,
		`false && D="$TMPDIR/try" || true; cd "$D"`, `D="$TMPDIR/try" & cd "$D"`, `D="$TMPDIR/try"; for D in /etc; do cd "$D"; done`, `D="$TMPDIR/try"; cd "$D" && cat ../../../../state.db`,
		`false && D="$TMPDIR/try"; cd "$D"`, `D="$TMPDIR/a"; false && D="$TMPDIR/try"; cd "$D"`, `false && true && D="$TMPDIR/try"; ls; cd "$D"`,
		// The directory is somewhere else, or not made.
		`d=$(mktemp -d /etc/x.XXXX) && cd "$d"`, `d=$(mktemp -d "$TMPDIR/../../x.XXXX") && cd "$d"`, `d=$(mktemp -d "$HOME/x.XXXX"); cd "$d"`, `d=$(mktemp -d -p /etc); cd "$d"`,
		`d=$(mktemp); cd "$d"`, `d=$(mktemp -u -d); cd "$d"`, `cd "$(mktemp -d; echo /etc)"`, `cd "$(mktemp -d)/../../.."`, `cd "$(cat where)"`,
		// mktemp or the place mean something else.
		`mktemp() { echo /etc; }; cd "$(mktemp -d)"`, `alias mktemp='echo /etc'; d=$(mktemp -d); cd "$d"`, `PATH=.:$PATH; d=$(mktemp -d); cd "$d"`,
		`TMPDIR=/etc; d=$(mktemp -d); cd "$d"`, `d=$(TMPDIR=/etc mktemp -d); cd "$d"`, `d=$(mktemp -d); cd "$d" "${d:=/etc}"`,
		// Where mktemp fails, an empty word goes home, and a path below it to the root.
		`d=$(mktemp -d); cd $d; ls`, `d=$(mktemp -d); cd "$d/etc"; ls`,
		// What follows is still held against every place where it may run.
		`d=$(mktemp -d) && cd "$d" && cat ../../../state.db`, `d=$(mktemp -d); cd "$d"; cat secret.txt`, `cd "$(mktemp -d)" && cat ~/.ssh/id_rsa`,
	} {
		if plan := f.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionDeny {
			t.Errorf("%s: %v, want a refusal", cmd, plan.Decision)
		}
	}
}
