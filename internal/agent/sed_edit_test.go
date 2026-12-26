package agent_test

import (
	"runtime"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// acceptEdits runs a sed edit without asking only when GNU sed and BSD sed
// read the same arguments as the same edit: one script of s commands and the
// same files, all of them writable. Anything the two could read differently,
// or a script kode cannot read (a delimiter that is a letter, the w flag) is
// answered with a question instead.
func TestAcceptEditsRunsSedOnlyWhereBothDialectsAgree(t *testing.T) {
	t.Parallel()
	auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "acceptEdits"}, true)
	// BSD sed has no long options: --expression and --in-place can only be
	// taken for the edit they mean where BSD sed is not the other reading.
	longOption := agent.DecisionAsk
	if runtime.GOOS == "linux" {
		longOption = agent.DecisionAllow
	}
	for _, tc := range []struct {
		name string
		cmd  string
		want agent.Decision
	}{
		{"-- ends the options for both dialects", "sed -e 's/a/b/' -i -- x", agent.DecisionAllow},
		{"-i before -e edits only the file given", "sed -i -e 's/a/b/' -- x", agent.DecisionAllow},
		{"--expression with a value", "sed --expression='s/a/b/' -i -- x", longOption},
		{"--expression takes the next word as its script", "sed --expression 's/a/b/' -i -- x", longOption},
		{"--in-place with a backup suffix", "sed --in-place=.bak --expression='s/a/b/' x", longOption},
		{"a backup suffix with a path in it is refused", "sed --expression='s/a/b/' --in-place=x/y x", agent.DecisionAsk},
		{"--quiet takes no value", "sed --quiet=1 -e 's/a/b/' -- x", agent.DecisionAsk},
		{"--expression with no script after it", "sed --expression", agent.DecisionAsk},
		{"-i with nothing to edit", "sed -e 's/a/b/' -i", agent.DecisionAsk},
		{"-e with no script after it", "sed -i -e", agent.DecisionAsk},
		{"-- with no file after it", "sed -i --", agent.DecisionAsk},
		{"no script and no file", "sed --", agent.DecisionAsk},
		{"a delimiter that is a letter", "sed -i 'sxaxbx' x", agent.DecisionAsk},
		{"the w flag writes a file of its own", "sed -e 's/a/b/w out' -i -- x", agent.DecisionAsk},
		{"a file outside the worktree", "sed -e 's/a/b/' -i -- /etc/hosts", agent.DecisionAsk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := auth.EvaluateShell(tc.cmd)
			if plan.Decision != tc.want {
				t.Fatalf("%q = %v (%s), want %v", tc.cmd, plan.Decision, plan.Reason, tc.want)
			}
			// An allowed edit runs as the words given, with no shell reading them again.
			if tc.want == agent.DecisionAllow && plan.DirectArgv == nil {
				t.Errorf("%q = %v, want it run directly as the words given", tc.cmd, plan)
			}
		})
	}
}
