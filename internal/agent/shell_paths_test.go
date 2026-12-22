package agent_test

import (
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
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

// deniedFiles fills the worktree with files deny_paths covers and two links to
// one of them.
func deniedFiles(t *testing.T, worktree string) {
	t.Helper()
	mustMkdir(t, filepath.Join(worktree, "sub"))
	mustMkdir(t, filepath.Join(worktree, "secrets"))
	mustWrite(t, filepath.Join(worktree, ".env"), "TOKEN=x\n")
	mustWrite(t, filepath.Join(worktree, "secrets", "prod.txt"), "x\n")
	mustSymlink(t, "../.env", filepath.Join(worktree, "sub", "e"))
}

var denyPathsConfig = []string{".env", "secrets/", "*.pem"}

// A command that prints a file is refused what read_file is refused.
func TestShellDenyPathsRefuseWhatReadFileRefuses(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyPaths: denyPathsConfig}, true)
		deniedFiles(t, f.worktree)
		for _, path := range []string{".env", "./.env", "sub/../.env", "secrets/prod.txt", "{wt}/.env"} {
			path = f.expand(path)
			if dec, _ := f.auth.CheckRead(path); dec != agent.DecisionDeny {
				t.Fatalf("precondition: CheckRead(%q) = %v", path, dec)
			}
			for _, printer := range []string{"cat", "head", "tail", "less", "more"} {
				runShellCases(t, f, deny(printer+" "+path))
			}
		}
		runShellCases(t, f, deny(
			"cat sub/e",
			"cat .e*",
			"cat .en{v,x}",
			"cat $PWD/.env",
			`cat "$PWD"/.env`,
			"sh -c 'cat .env'",
			"cat a.txt .env",
			"timeout 5 cat .env",
			`cat "secrets/$f"`,
			"cat **/e", // more than the check can follow counts as covered
		))
	}
}

// Anything else that names a denied path asks, and so does a read whose path
// kode cannot see.
func TestShellDenyPathsAskWhenACommandNamesADeniedFile(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{
			DefaultMode: mode, DenyPaths: denyPathsConfig, AllowCommands: []string{"echo", "grep", "cp", "ln", "base64", "git"},
		}, true)
		deniedFiles(t, f.worktree)
		runShellCases(t, f, ask(
			"git show HEAD:.env",
			"git show :0:.env",
			"git show HEAD:./.env",
			"git log -p -- ':(top).env'",
			"git log -p -- :/.env",
			"grep x .env",
			"base64 .env",
			"base64 --input=.env",
			"echo .env >> .gitignore",
			"echo x > .env",
			"cp .env b",
			"ln -s .env y",
			"cat < .env",
			"f=.env; cat $f",
			"for f in .env; do cat $f; done",
		))
	}
	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig}, true)
	runShellCases(t, auto, ask(`python3 -c "open('.env')"`, "make", "./run.sh"))
}

func TestShellDenyPathsHoldWhenTheWorktreeIsOpenedThroughASymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	worktree, link := filepath.Join(base, "real"), filepath.Join(base, "link")
	mustMkdir(t, worktree)
	deniedFiles(t, worktree)
	mustSymlink(t, worktree, link)
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig},
		WorktreeRoot: link, HomeKodeDir: filepath.Join(base, ".kode"), SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"cat .env", "cat sub/e", "cat " + worktree + "/.env", "cat " + link + "/.env"} {
		if plan := auth.EvaluateShell(cmd); plan.Decision != agent.DecisionDeny {
			t.Errorf("%q = %v (%s), want Deny", cmd, plan.Decision, plan.Reason)
		}
	}
}
