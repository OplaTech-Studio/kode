package agent_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// What runs a command decides what it means: bash and sh split "$x" into
// words, and sh may know none of the syntax of bash.
func TestAutoModeReadsACommandAsItsShellDoes(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(base, "outside"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(worktree, "link")); err != nil {
		t.Fatal(err)
	}
	const allow, ask = agent.DecisionAllow, agent.DecisionAsk
	deny := config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"git log"}}
	asks := config.PermissionsConfig{DefaultMode: "auto", AskCommands: []string{"git log"}}
	free := config.PermissionsConfig{DefaultMode: "auto"}
	for _, tc := range []struct {
		perms         config.PermissionsConfig
		cmd           string
		zsh, bash, sh agent.Decision
	}{
		// Values that come apart into words.
		{free, `x='README.md /opt/other/f'; cat $x`, allow, ask, ask},
		{free, `x='-n /opt/other/f'; cat ${x}`, allow, ask, ask},
		{free, `for f in 'README.md /opt/other/f'; do cat $f; done`, allow, ask, ask},
		{free, `set -- 'README.md /opt/other/f'; cat $1`, allow, ask, ask},
		{free, `IFS=:; x='README.md:/opt/other/f'; cat $x`, allow, ask, ask},
		{free, `x='l*k'; ls $x/`, allow, ask, ask},
		{free, `cat $(echo 'README.md /opt/other/f')`, ask, ask, ask},
		{free, `sh -c 'x="README.md /opt/other/f"; cat $x'`, ask, ask, ask},
		{free, `x='README.md /opt/other/f'; echo "$x"`, allow, allow, allow},
		{free, `git commit -m 'read /opt/other/f' && x=$(git rev-parse HEAD)`, allow, allow, allow},
		{free, `for i in 1 2; do echo $i; done`, allow, allow, allow},

		// Syntax of bash that hides a command from sh.
		{deny, `echo $'a\'; git log --oneline; #'`, allow, allow, ask},
		{asks, `echo $'a\'; git log --oneline; #'`, allow, allow, ask},
		{deny, `[[ x || git == log ]]`, allow, allow, ask},
		{deny, `((git)) || true`, allow, allow, ask},
		{free, `ls nope &>/dev/null; echo rc=$?`, allow, allow, ask},
		{deny, `sh -c "echo \$'a\\'; git log; #'"`, ask, ask, ask},
		{deny, "dash <<'EOF'\necho $'a\\'; git log; #'\nEOF", ask, ask, ask},
		{deny, `eval "echo \$'a\\'; git log; #'"`, ask, ask, ask},
		{deny, `git log`, agent.DecisionDeny, agent.DecisionDeny, agent.DecisionDeny},
		{free, `export X=1 Y; local z="$X"; if [ -f x ]; then cat x; fi`, allow, allow, allow},
		{free, `export X=$'a\'; git log; #'`, allow, allow, ask},

		// Code in what a rule sees as text.
		{deny, `let 'a[$(git log)0]=1'`, ask, ask, ask},
		{deny, "x='a[`git log`]'; echo $((x))", ask, ask, ask},
		{asks, `read "a[\$(git log)]" < x`, ask, ask, ask},
		{deny, `echo 'a[1]' "$(date)" 'costs $(5)'`, allow, allow, allow},
		{deny, `compgen -C 'git log'`, ask, ask, ask},
		{deny, `mapfile -c 1 -C 'git log' x < y`, ask, ask, ask},
		{deny, `mapfile -t x < y`, allow, allow, allow},
	} {
		for shell, want := range map[string]agent.Decision{"zsh": tc.zsh, "bash": tc.bash, "sh": tc.sh} {
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
				Shell: shell, Config: tc.perms, WorktreeRoot: worktree, HomeKodeDir: filepath.Join(base, ".kode"), SandboxAvailable: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if plan := auth.EvaluateShell(tc.cmd); stopped(plan) != want {
				t.Errorf("%s with %v: %s\n got %v (%s), want %v", shell, tc.perms, tc.cmd, plan.Decision, plan.Reason, want)
			}
		}
	}
}
