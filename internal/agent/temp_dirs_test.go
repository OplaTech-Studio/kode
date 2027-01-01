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
		f := withoutLinks(t, newFixture(t, cfg, true)) // cp -r would take along what they lead to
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
		`set -euo pipefail; for f in a b; do echo "$f"; done; ./build.sh; export D="$TMPDIR/try"; [ -d "$D" ] && ls; X=1 mytool --out "$D"; cd "$D" && ls`,
		// What stands before it, or in between, sets nothing or something else.
		`d=$(mktemp -d); trap 'rm -rf "$d"' EXIT INT TERM; cd "$d" && ls`, `trap 'rm -rf "$TMPDIR/try"' EXIT INT TERM; mkdir -p "$TMPDIR/try"; cd "$TMPDIR/try" && ls`, `d=$(mktemp -d); trap 'rm -rf "$d"' 0; cd "$d" && ls`,
		`command -v git >/dev/null || exit 1; D="$TMPDIR/try"; mkdir -p "$D"; cd "$D" && ls`, `n=3; if [ "$n" -gt 0 ]; then echo yes; fi; D="$TMPDIR/try"; cd "$D" && ls`,
		`D="$TMPDIR/try"; if [ "$n" -gt 0 ]; then echo yes; fi; make; [ $? -eq 0 ]; [ a -nt b ]; cd "$D" && ls`, `n=$((2*3)); D="$TMPDIR/try"; cd "$D" && ls`,
		`files=(a b); D="$TMPDIR/try"; for f in "${files[@]}"; do cp "$f" "$D"; done; echo ${s:0:3}; cd "$D" && ls`, `unset GOFLAGS; D="$TMPDIR/try"; cd "$D" && ls`,
		`D="$TMPDIR/try"; ls | while IFS= read -r f; do cp "$f" "$D"; done; cd "$D" && ls`, `set -eEuo pipefail; D="$TMPDIR/try"; cd "$D" && ls`, `export TMPDIR; cd "$TMPDIR" && ls`,
		`D="$TMPDIR/try"; sleep 1 & printf '%-10s %s\n' a b; ln -s a b; cd "$D" && ls`, `for i in 1 2 3; do echo $((i*2)); done; D="$TMPDIR/try"; mkdir -p "$D" && cd "$D" && ls`,
		`for _ in 1 2 3; do ls; done; D="$TMPDIR/try"; mkdir -p "$D"; cd "$D" && ls`, `SECONDS=0; prompt="say hi"; match=$(grep -c x a.txt); D="$TMPDIR/try"; cd "$D" && ls`, `export HOME="$TMPDIR/home"; D="$TMPDIR/try"; cd "$D" && ls`,
		`ln -sf "$PWD/README.md" "$TMPDIR/R.md"; D="$TMPDIR/try"; cd "$D" && ls`, "D=\"$TMPDIR/try\"; cat > \"$D/x.sh\" <<E\nif [ \\$# -gt 0 ]; then echo \\$1; fi\nE\ncd \"$D\" && ls", `D="$TMPDIR/try"; echo "price \$5 [each]"; cd "$D" && ls`,
		`readonly ROOT="$PWD"; d=$(mktemp -d); cd "$d" && ls`, `declare -A seen; D="$TMPDIR/try"; cd "$D" && ls`, `d=$(mktemp -d); trap "rm -rf '$d'" EXIT INT TERM; cd "$d" && ls`, `d=$(mktemp -d); trap 'code=$?; rm -rf "$d"; exit $code' EXIT INT TERM; cd "$d" && ls`,
		`D="$TMPDIR/try"; n=$((2*3)); echo "took $((e-s))s ${a[$i]} ${s:$n:3}"; if [[ $n -gt 3 ]]; then echo yes; fi; cd "$D" && ls`, `D="$TMPDIR/try"; for ((i=0; i<3; i++)); do ls; done; ((n++)); cd "$D" && ls`,
		`D="$TMPDIR/try"; mkdir -p "$D"; cp a.txt "$D"; ln -s "$PWD/lib" "$D/lib"; cd "$D" && ls`, `sleep 1 & disown; D="$TMPDIR/try"; cd "$D" && ls`, `set -a; X=1; set +a; D="$TMPDIR/try"; cd "$D" && ls`,
		`declare -i n=0; D="$TMPDIR/try"; cd "$D" && ls`, `d=$(mktemp -d); trap "[ -d '$d' ] && rm -rf '$d'" EXIT INT TERM; cd "$d" && ls`,
		`IFS=$'\n'; shopt -s nullglob; D="$TMPDIR/try"; cd "$D" && ls`,
		`if [ -f go.mod ]; then echo yes; fi; ./gen || true; d=$(mktemp -d); printf '%s\n' "${d##*/}" > "$d/x"; cd "$d" && ls`,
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
		// Something in between, or before, gives the variable another value unseen.
		`D="$TMPDIR/a/b/c"; mkdir -p "$D"; trap 'D=sub' 'DEBUG'; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; trap 'D=sub' USR1; (kill -USR1 $$); cd "$D" && cat ../../x`,
		`trap 'D=sub' CHLD; D="$TMPDIR/a/b/c"; ls; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; echo $((D=1)); cd "$D" && cat ../../x`,
		`D="$TMPDIR/a/b/c"; ((D=1)); cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c" n=$((D=1)); cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; echo "${a[D++]}"; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; for ((D=0; D<3; D++)); do ls; done; cd "$D" && cat ../../x`,
		`IFS=/; D="$TMPDIR/a/b/c"; cd $D && cat ../../x`, `D="$TMPDIR/a/b/c"; trap "D=$x" INT; cd "$D" && cat ../../x`, `readonly D=sub; D="$TMPDIR/a/b/c" || cd "$D" && cat ../../x`,
		`D="$TMPDIR/a/b/c"; echo hi {D}>/dev/null; cd "$D" && cat ../../x`,
		`typeset -T D d; D="$TMPDIR/a/b/c"; d=(sub); cd "$D" && cat ../../x`, `declare -n R=D; D="$TMPDIR/a/b/c"; R=sub; cd "$D" && cat ../../x`,
		`readonly D=sub; D="$TMPDIR/a/b/c"; cd "$D" && cat ../../x`, `integer D; D="$TMPDIR/a/b/c"; cd "$D" && cat ../../x`,
		`_="$TMPDIR/a/b/c"; mkdir -p "$TMPDIR/a/b/c" sub; cd "$_" && cat ../../x`, `OLDPWD="$TMPDIR/a/b/c"; cd sub && cd "$OLDPWD" && cat ../../x`,
		`SECONDS="$TMPDIR/a/b/c"; cd "$SECONDS" && cat ../../x`, `D="$TMPDIR/a/b/c"; D=sub :; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; \read D < x; cd "$D" && cat ../../x`,
		`D="$TMPDIR/a/b/c"; if [ -f x ]; then typeset -i D; fi; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; for i in 1; do printf -v D sub; done; cd "$D" && cat ../../x`,
		"D=\"$TMPDIR/a/b/c\"; cat <<EOF\n$((D=1))\nEOF\ncd \"$D\" && cat ../../x", `d=$(mktemp -d); trap 'd=sub' DEBUG; cd "$d" && cat ../../x`,
		`D="$TMPDIR/a b/c"; cd $D && cat ../x`,
		// It never came to the assignment, or that was in another process.
		`D="$TMPDIR/a" && mkdir -p "$D" && ls nofile && D="$TMPDIR/a/b/c/d"; cd "$D" && cat ../../../pw`, `D="$TMPDIR/a/b/c"; D=sub && false && D="$TMPDIR/a/b/c"; cd "$D" && cat ../../x`,
		`d=$(cat w); [ -z "$d" ] && d=$(mktemp -d); cd "$d" && cat pw`, `D=sub; D="$TMPDIR/a/b/c" | (cd "$D" && cat ../../x)`, `D="$TMPDIR/a/b/c"; D=sub || true; cd "$D" && cat ../../x`,
		`D=sub; D="$TMPDIR/a/b/c" > nodir/x; cd "$D" && cat ../../x`, `D=sub; export D="$TMPDIR/a/b/c" > nodir/x; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; { false && D=sub; true; } && cd "$D" && cat ../../x`,
		`D="$TMPDIR/a/b/c"; if [ -f x ]; then D=sub; fi; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; cat x | while read -r D; do ls; done; cd "$D" && cat ../../x`,
		// These set it as well.
		`D="$TMPDIR/a/b/c"; printf 'abc%n' D; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; printf '%d\n' D=3; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; printf '%*s' D=3 x; cd "$D" && cat ../../x`,
		`D="$TMPDIR/a/b/c"; echo $v[D=1]; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; echo "$v[D=1]"; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; echo $#v[D=1]; cd "$D" && cat ../../x`,
		`D="$TMPDIR/a/b/c"; echo ${s:D=1}; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; echo ${s[D=1]}; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; {read D} < s; cd "$D" && cat ../../x`,
		`PS2="$TMPDIR/a/b/c"; PROMPT2=sub; cd "$PS2" && cat ../../x`, `D="$TMPDIR/a/b/c"; jobs -x read D < s; cd "$D" && cat ../../x`, `functions[cd]='builtin cd sub'; D="$TMPDIR/a/b/c"; cd "$D" && cat ../../x`,
		`D="$TMPDIR/a/b/c"; command read D < s; cd "$D" && cat ../../x`, `trap 'D=sub' EXIT INT; D="$TMPDIR/a/b/c"; cd "$D" && cat ../../x`, `D="$TMPDIR/a/b/c"; n=D; read $n < s; cd "$D" && cat ../../x`,
		// A link, or a block that only zsh sees.
		`ln -s "$PWD" "$TMPDIR/repo" && cd "$TMPDIR/repo" && cat ../pw`, `D="$TMPDIR/a"; mkdir -p "$D"; ln -s "$PWD/sub" "$D/src"; cd "$D/src" && cat ../../pw`, `mkdir -p q/r; ln -s "$PWD/sub" q/r/l; cd "$PWD/q/r/l" && cat ../../x`,
		`D="$TMPDIR/a"; mkdir -p "$D"; ln -s "$PWD/sub" "$D/"; cd "$D/sub" && cat ../../pw`, `D="$TMPDIR/a"; mkdir -p "$D"; ln -s "$PWD/sub" "$PWD/b" "$D/"; cd "$D/sub" && cat ../../pw`,
		`mkdir -p q/r; /bin/ln -s "$PWD/sub" q/r/l; cd q/r/l && cat ../../x`, `mkdir -p q; ln -s "$PWD/sub" q/; cd q/sub && cat ../../x`, `mkdir -p q/r; ln -s "$PWD/sub" l; mv l q/r/m; cd q/r/m && cat ../../x`,
		`mkdir -p q/r && ln -s "$PWD/sub" q/r/l && cd q/r/l && cat ../../x`, `mkdir -p q/r; ln -s "$X" "q/r/$N"; cd q/r/l && cat ../../x`, `{cd ..}; cat pw`,
		// TMPDIR is something else.
		`command unset TMPDIR; cd "$TMPDIR/srv" && cat pw`, `builtin unset TMPDIR; cd "$TMPDIR/srv" && cat pw`, `command read -r TMPDIR < w; cd "$TMPDIR" && cat pw`, `printf -v TMPDIR '%s' "$(cat w)"; cd "$TMPDIR" && cat pw`,
		`for TMPDIR in "$(cat w)"; do ls; done; cd "$TMPDIR" && cat pw`, `export "TMPDIR=$(cat w)"; cd "$TMPDIR" && cat pw`, `n=TMPDIR; read $n < w; cd "$TMPDIR" && cat pw`,
		`n=TMPDIR; unset "$n"; cd "$TMPDIR/srv" && cat pw`, `read PWD < w; cd "$PWD" && cat pw`, `for PWD in /etc; do ls; done; cd "$PWD" && cat pw`, `export "PWD=/etc"; cd "$PWD" && cat pw`,
		`unset TMPDIR; D="$TMPDIR/srv/notes"; cd "$D" && cat plan.txt`, `unset TMPDIR; cd "$TMPDIR/srv/notes" && cat plan.txt`, `read TMPDIR < x; cd "$TMPDIR" && cat passwd`,
		`TMPDIR=/etc; cd "$TMPDIR" && cat passwd`, `export TMPDIR=/etc; cd "$TMPDIR" && cat passwd`,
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
