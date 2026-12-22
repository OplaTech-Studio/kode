package agent_test

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// A path the check cannot render must not be taken for one inside the
// workspace.
func TestShellAutoModeAsksForPathsItCannotRender(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	runShellCases(t, f, ask(
		"ls $HOME$x",
		`cat "$HOME$x"`,
		"cat ${PWD:h}/other/.env",
		"cat ${PWD%/*}/other/.env",
		"cat ${PWD:0:1}etc/shadow",
		"cat ${HOME:h}/other",
		"cat $=HOME/.zsh_history",
	))
	runShellCases(t, f, allow(
		"cat $PWD/a.txt",
		"cat ${PWD}/a.txt",
		`cat "$PWD"/README.md`,
		"grep -c 'a$' a.txt",
		`grep -c "a$" a.txt`,
	))
}
