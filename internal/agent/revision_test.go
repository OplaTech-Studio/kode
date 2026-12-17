package agent_test

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestGitRevisionSuffixesAreSafeLiterals(t *testing.T) {
	t.Parallel()

	// "HEAD~1" and "HEAD^" are the most common way to name a commit. zsh leaves
	// "~" and "^" alone inside a word, so they read the same to zsh and git; only
	// a leading "~" (home directory) or other text after them stays unsafe.
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "default"}, true)
	cases := append(allow(
		"git diff HEAD~1",
		"git show HEAD^",
		"git log main~3^2",
		"git diff HEAD~1 HEAD",
		"git status && git diff HEAD~2",
	), ask(
		"cat ~root/x",
		"ls a~b",
		"ls x^y",
		"git diff ~1",
		"git show HEAD~1x",
	)...)
	runShellCases(t, f, cases)
}
