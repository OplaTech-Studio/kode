package agent_test

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

var shellModes = []string{"default", "acceptEdits", "auto", "plan"}

// An unset variable expands to nothing, so the words after it still reach the
// program and the deny rules must read them.
func TestShellDenyRulesReadPastAWordTheyCannotRead(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyCommands: []string{"rm -rf", "git push"}}, true)
		runShellCases(t, f, deny(
			"rm $E -rf build",
			"rm ${E} -rf build",
			"git $E push origin main",
		))
		runShellCases(t, f, ask(
			"rm -r$E -f build",
			"git p$E origin",
			"git -C . $E push",
			"x=push; git $x",
			"timeout 5 $X -rf build",
			"sh $E -c 'rm -rf build'",
			"env $E sh -c 'rm -rf build'",
		))
	}
	noRules := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	runShellCases(t, noRules, ask("find . $E -delete", "git $E push", "git $E -c core.pager=id log", "$E curl x"))
}

// Reading past unknown words must not turn everyday commands into prompts.
func TestShellRulesLeaveEverydayCommandsUnasked(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{
		DefaultMode:  "auto",
		DenyCommands: []string{"rm -rf", "git push", "git reset --hard", "sudo"},
		AskCommands:  []string{"make deploy"},
	}, true)
	runShellCases(t, f, allow(
		`git commit -m "$MSG"`,
		"git commit -m \"$(cat <<'EOF'\nfix: x\n\nbody with * and $x\nEOF\n)\"",
		`git log --since="$D" --oneline`,
		`go test -run "$T" ./...`,
		"x=1; echo $x",
		"rm a.txt",
		"echo $((1+2))",
		"[ -f a.txt ] && echo yes",
	))
}
