package agent_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// fixture is a worktree with a git directory, a symlink to it, a symlink to
// kode's home, and a directory named "-" that points outside the worktree.
type fixture struct {
	auth     *agent.Authorizer
	worktree string
	kodeHome string
	permFile string
}

func newFixture(t testing.TB, permCfg config.PermissionsConfig, sandboxAvailable bool) fixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	worktree := filepath.Join(base, "repo")
	kodeHome := filepath.Join(base, ".kode")
	outside := filepath.Join(base, "outside", "deep")
	gitDir := filepath.Join(worktree, ".git")
	for _, dir := range []string{worktree, kodeHome, outside, filepath.Join(gitDir, "hooks"), filepath.Join(worktree, "linkdir-target")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	for name, content := range map[string]string{"README.md": "hello\n", "a.txt": "a\n"} {
		if err := os.WriteFile(filepath.Join(worktree, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	for link, target := range map[string]string{
		"g": gitDir,
		"k": kodeHome,
		"-": outside,
		"o": filepath.Join(base, "outside"),
	} {
		if err := os.Symlink(target, filepath.Join(worktree, link)); err != nil {
			t.Fatalf("symlink %s: %v", link, err)
		}
	}
	permFile := filepath.Join(kodeHome, "projects", "-repo", "permissions.yaml")
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell:               "zsh",
		Config:              permCfg,
		WorktreeRoot:        worktree,
		HomeKodeDir:         kodeHome,
		PermissionsFilePath: permFile,
		SandboxTmpDir:       filepath.Join(kodeHome, "t", "1a2b3c4d5e", "s"),
		SandboxAvailable:    sandboxAvailable,
		PackageDirs:         config.PackageDirs(userHome(t)),
	})
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}
	return fixture{auth: auth, worktree: worktree, kodeHome: kodeHome, permFile: permFile}
}

func userHome(t testing.TB) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return home
}

type shellCase struct {
	cmd  string
	want agent.Decision
	// noPersist requires an Ask decision to hide [p].
	noPersist bool
}

func (f fixture) expand(cmd string) string {
	return strings.NewReplacer("{wt}", f.worktree, "{kh}", f.kodeHome).Replace(cmd)
}

// stopped is the decision of plan with auto mode's refusals counted as asks:
// both keep a command that leaves the workspace from running unasked. So does
// hiding what deny_paths forbids from one that kode cannot follow.
// TestShellAutoModeAsksOnlyForPlacesTheUserNamed and
// TestAutoModeHidesWhatACommandMayRead tell them apart.
func stopped(plan agent.ShellPlan) agent.Decision {
	if plan.Decision == agent.DecisionAllow && plan.Unseen {
		return agent.DecisionAsk
	}
	if plan.Decision == agent.DecisionDeny && strings.Contains(plan.Reason, "auto mode does not ask") {
		return agent.DecisionAsk
	}
	return plan.Decision
}

func runShellCases(t *testing.T, f fixture, cases []shellCase) {
	t.Helper()
	for _, tc := range cases {
		cmd := f.expand(tc.cmd)
		t.Run(cmd, func(t *testing.T) {
			plan := f.auth.EvaluateShell(cmd)
			if stopped(plan) != tc.want {
				t.Fatalf("Decision = %v, want %v (reason=%q)", plan.Decision, tc.want, plan.Reason)
			}
			if tc.noPersist && plan.CanPersistPrefix {
				t.Errorf("[p] offered with prefixes %v, want hidden", plan.PersistPrefixes)
			}
			if plan.Decision != agent.DecisionAllow && plan.DirectArgv != nil {
				t.Errorf("DirectArgv = %v for non-Allow decision", plan.DirectArgv)
			}
		})
	}
}

func allow(cmds ...string) []shellCase {
	out := make([]shellCase, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, shellCase{cmd: c, want: agent.DecisionAllow})
	}
	return out
}

func ask(cmds ...string) []shellCase {
	out := make([]shellCase, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, shellCase{cmd: c, want: agent.DecisionAsk})
	}
	return out
}

func askNoPersist(cmds ...string) []shellCase {
	out := make([]shellCase, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, shellCase{cmd: c, want: agent.DecisionAsk, noPersist: true})
	}
	return out
}

func deny(cmds ...string) []shellCase {
	out := make([]shellCase, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, shellCase{cmd: c, want: agent.DecisionDeny})
	}
	return out
}

func TestShellReadOnlyBuiltinsInDefaultMode(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "default"}, true)

	t.Run("safe read-only commands stay auto-approved", func(t *testing.T) {
		runShellCases(t, f, allow(
			"git status",
			"git status -sb",
			"git diff",
			"git diff --stat HEAD",
			"git diff --cached -- README.md",
			"git diff --text",
			"git -C . log --oneline",
			"git log --oneline",
			"git log -5 --stat",
			"git log -n 3 --format=%h",
			"git show HEAD",
			"git --no-pager log --oneline",
			"ls -la",
			"ls",
			"cat README.md",
			"cat -n README.md",
			"cat -- README.md",
			"head -n 5 README.md",
			"head -20 README.md",
			"tail -n 2 README.md",
			"wc -l README.md",
			"pwd",
			"cat README.md a.txt",
		))
	})

	t.Run("git commands that read outside the repo or run programs ask", func(t *testing.T) {
		runShellCases(t, f, ask(
			"git diff --no-index /dev/null /etc/passwd",
			"git diff --no-index README.md a.txt",
			"git diff --no-ind README.md a.txt",
			"git diff /dev/null /etc/passwd",
			"git diff --ext-diff",
			"git diff --ext",
			"git diff --textconv",
			"git log -p --ext-diff",
			"git show --textconv HEAD",
			"git log -Oorder.txt",
			"git log -O order.txt",
			"git diff -O order.txt",
			"git diff --output=out.patch",
			"git log --output=out.patch",
			"git diff --out=out.patch",
			"git -c core.pager=id log",
			"git --no-pager -c diff.external=id diff",
			"git -C . log --output=out.patch",
			"git -C . -C /tmp status",
			"git -C /tmp status",
			"git commit -m wip",
			"git checkout README.md",
			"git config core.pager",
			"git stash",
			"git log --show-signature",
		))
	})

	t.Run("every operand is checked as a path", func(t *testing.T) {
		runShellCases(t, f, ask(
			"cat /etc/passwd",
			"cat ../outside",
			"cat -- -/../../etc/passwd",
			"cat README.md -/../x",
			"cat README.md -/x",
			"cat README.md /etc/passwd",
			"ls README.md -la /etc",
			"head -n 1 o/deep",
			"cat k/permissions.yaml",
			"cat {kh}/config.yaml",
			"ls {kh}",
		))
	})

	t.Run("words that zsh expands are not safe literals", func(t *testing.T) {
		runShellCases(t, f, askNoPersist(
			"''=zsh",
			"\"\"=ls",
			"cat ''=zsh",
			"cat \"\"=ls",
			"cat =ls",
			"ls ~",
			"ls ~root",
			"cat 'a$(id)'",
			"cat 'a${HOME}'",
			"cat 'a`id`'",
		))
	})

	t.Run("unknown flags on read-only commands ask", func(t *testing.T) {
		runShellCases(t, f, ask(
			"cat --weird README.md",
			"wc --files0-from=list",
			"date -s 12:00",
			"pwd extra",
		))
	})
}

func TestShellReadOnlyDirectArgv(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "default"}, true)

	plan := f.auth.EvaluateShell("git status")
	if plan.Decision != agent.DecisionAllow || !slices.Equal(plan.DirectArgv, []string{"git", "status"}) {
		t.Fatalf("git status: got %+v, want Allow with DirectArgv [git status]", plan)
	}
	wrapped := f.auth.EvaluateShell("timeout 5 git status")
	if wrapped.Decision != agent.DecisionAllow || wrapped.DirectArgv != nil {
		t.Fatalf("timeout 5 git status: got %+v, want Allow run through the shell", wrapped)
	}
}

func TestShellGitAllowRuleStillGuardsProgramExecution(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{
		DefaultMode:   "default",
		AllowCommands: []string{"git", "go test", "find"},
	}, true)

	t.Run("ordinary git use stays allowed", func(t *testing.T) {
		runShellCases(t, f, allow(
			"git status",
			"git commit -m wip",
			"git add README.md",
			"git switch -c feature",
			"git log -c",
			"git config --get user.name",
			"git config get user.name",
			"git config --list",
			"git diff --no-ext-diff",
			"git rebase main",
			"go test ./...",
			"git status && go test ./...",
		))
	})

	t.Run("git options that run programs or rewrite config ask without [p]", func(t *testing.T) {
		runShellCases(t, f, askNoPersist(
			"git difftool -x id",
			"git difftool --extcmd=id",
			"git difftool --extc=id",
			"git mergetool",
			"git rebase --exec id main",
			"git rebase -x id main",
			"git rebase -ix id main",
			"git grep -O x",
			"git grep -Ovim x",
			"git grep --open-files-in-pager x",
			"git grep --open x",
			"git submodule foreach id",
			"git submodule --quiet foreach id",
			"git bisect run id",
			"git filter-branch --tree-filter id",
			"git config alias.x id",
			"git config core.pager id",
			"git config --global core.fsmonitor id",
			"git config set core.hooksPath x",
			"git config --unset core.pager",
			"git config --file=other --get x",
			"git archive --exec=id HEAD",
			"git archive --remote=origin HEAD",
			"git ls-remote --upload-pack=id origin",
			"git ls-remote --upload-pac=id origin",
			"git fetch --upload-pac=id",
			"git clone --upload-pack=id src dst",
			"git clone -u id src dst",
			"git clone -c core.fsmonitor=id src dst",
			"git clone --config core.fsmonitor=id src dst",
			"git clone --template=tpl src dst",
			"git log -c core.pager=id",
			"git -c core.pager=id log",
			"git -ccore.pager=id log",
			"git --config-env=core.pager=X log",
			"git --exec-path=/tmp status",
			"git --git-dir=other status",
			"git diff --no-index README.md a.txt",
			"git diff --ext-diff",
			"git log --textconv",
			"git log --output=x",
			"git push --receive-pack=id origin",
		))
	})

	t.Run("go test exec flags ask without [p]", func(t *testing.T) {
		runShellCases(t, f, askNoPersist(
			"go test -exec /bin/sh ./...",
			"go test -exec=/bin/sh ./...",
			"go test --exec=x ./...",
			"go test -toolexec=/bin/sh ./...",
			"go test -vettool=x ./...",
		))
	})

	t.Run("find with exec or write actions asks without [p]", func(t *testing.T) {
		runShellCases(t, f, allow("find . -name README.md", "find . -type f"))
		runShellCases(t, f, askNoPersist(
			"find . -exec rm x ;",
			"find . -execdir rm x +",
			"find . -ok rm x",
			"find . -okdir rm x",
			"find . -delete",
			"find . -fprint out",
			"find . -fprint0 out",
			"find . -fprintf out %p",
			"find . -fls out",
		))
	})
}

func TestShellAcceptEditsFilesystemCommands(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "acceptEdits"}, true)

	t.Run("edits inside the worktree stay allowed", func(t *testing.T) {
		runShellCases(t, f, allow(
			"mkdir build",
			"mkdir -p a/b",
			"touch new.txt",
			"rm README.md",
			"rm -rf build",
			"rm -rf linkdir-target",
			"rmdir linkdir-target",
			"mv a.txt b.txt",
			"cp README.md copy.md",
			"cp -p README.md copy.md",
			"cat README.md && mkdir build",
		))
	})

	t.Run("git metadata, kode home and the worktree root ask", func(t *testing.T) {
		runShellCases(t, f, ask(
			"cp README.md .git/hooks/pre-commit",
			"cp README.md ./.git/hooks/pre-commit",
			"cp README.md g/hooks/pre-commit",
			"cp README.md .GIT/hooks/pre-commit",
			"cp README.md sub/../.git/config",
			"mv a.txt .git/config",
			"mv .git/config a.txt",
			"rm -rf .git",
			"rm -rf g/hooks",
			"touch .git/hooks/post-checkout",
			"mkdir .git/hooks/x",
			"sed -i '' 's/a/b/' .git/config",
			"cp README.md k/x",
			"touch {kh}/x",
			"rm -rf .",
			"rm -rf ./",
			"rm -rf sub/..",
			"rm -rf {wt}",
			"rm -rf {wt}/",
			"rmdir .",
			"rm -rf /",
			"rm -rf ../outside",
			"mkdir ../outside",
			"touch o/x",
		))
	})

	t.Run("cp and mv flags that follow links or change the target ask", func(t *testing.T) {
		runShellCases(t, f, ask(
			"cp -R a b",
			"cp -r a b",
			"cp -RL a b",
			"cp -L a b",
			"cp -H a b",
			"cp -a a b",
			"cp -t dir a",
			"mv -t dir a",
			"rm --no-preserve-root -rf x",
		))
	})

	t.Run("an earlier command that can create or move paths makes later path checks ask", func(t *testing.T) {
		runShellCases(t, f, ask(
			"mv linkdir-target newdir && cat newdir/link",
			"cp README.md x && cat x",
		))
	})
	t.Run("what mkdir and touch make is where its path says", func(t *testing.T) {
		runShellCases(t, f, allow(
			"mkdir d && ls d",
			"touch a && cat a",
		))
		runShellCases(t, f, ask(
			"mkdir d && cat d/../../outside",
			"mkdir d && ln -s /etc d/l && cat d/l/hosts",
		))
	})
}

func TestShellWriteThroughSymlinkIntoNestedGitDirectoryAsks(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "acceptEdits"}, true)
	if err := os.MkdirAll(filepath.Join(f.worktree, "sub", "lib", ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("sub", "lib", ".git"), filepath.Join(f.worktree, "n")); err != nil {
		t.Fatal(err)
	}
	runShellCases(t, f, ask(
		"cp README.md n/hooks/pre-commit",
		"touch n/hooks/post-checkout",
	))
}

func TestShellAcceptEditsSedScripts(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "acceptEdits"}, true)

	runShellCases(t, f, allow(
		"sed -i '' 's/a/b/g' README.md",
		"sed -i.bak 's/a/b/' README.md",
		"sed -i '' -e 's/a/b/' -e 's/c/d/gI' README.md",
		"sed -n 's/a/b/p' README.md",
		"sed -i '' 's|a|b|2' README.md",
		"sed -E -i '' 's/(a)/\\1/g' README.md",
		"sed -i '' 's/a/b/; s/c/d/' README.md",
	))
	runShellCases(t, f, ask(
		"sed -i.bak '1r /etc/passwd' README.md",
		"sed -i.bak 'r /etc/passwd' README.md",
		"sed -i.bak 'R /etc/passwd' README.md",
		"sed -i.bak 'w out' README.md",
		"sed -i.bak 'W out' README.md",
		"sed -i.bak 's/a/b/w out' README.md",
		"sed -i.bak 's/a/b/e' README.md",
		"sed -i.bak 's/a/b/ge' README.md",
		"sed -i.bak 'e id' README.md",
		"sed -i.bak 's/a/b/;e id' README.md",
		"sed -i.bak -e 's/a/b/' -e 'w x' README.md",
		"sed -i.bak -e '1r /etc/passwd' README.md",
		"sed -i.bak 1d README.md",
		"sed -i.bak 's/a/b' README.md",
		"sed -f script.sed README.md",
		"sed --file=script.sed README.md",
		"sed -i '' 's/a/b/' /etc/hosts",
		"sed -i'/../../x' 's/a/b/' README.md",
		"sed -i '' 's/a/b/' README.md -e 'w x'",
	))

	// BSD sed reads the word after a bare -i as the backup suffix, so the
	// script becomes the file name and "README.md" becomes the script.
	want := agent.DecisionAsk
	if runtime.GOOS == "linux" {
		want = agent.DecisionAllow
	}
	runShellCases(t, f, []shellCase{{cmd: "sed -i 's/a/b/g' README.md", want: want}})
}

// BSD sed reads a delimiter inside a bracket expression as plain text, so
// ending the pattern there hides a w flag, which writes a file, or GNU sed's e
// flag, which runs a command.
func TestShellSedBracketsCannotHideAFlag(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "acceptEdits"}, true)
	runShellCases(t, f, ask(
		"sed 's/[/]/;s|a/w out|b|' a.txt",
		"sed 's/[/]/;s#a/e#b#' a.txt",
		"sed 's/[^]/]/;s|a/w out|b|' a.txt",
		"sed 's/[[:alpha:]/]/;s|a/w out|b|' a.txt",
		"sed 's/[[]/;s|a/w out|b|' a.txt",
		"sed 's,[,],x,' a.txt",
	))
	runShellCases(t, f, allow(
		"sed -i.bak 's/[0-9]*/N/' README.md",
		"sed -i.bak 's/[[:space:]]*$//' README.md",
		"sed -i.bak 's/[^ ]*$//' README.md",
		"sed -i.bak 's/\\[x\\]/y/' README.md",
		"sed -i.bak 's|[/]|x|g' README.md",
	))
}

// GNU sed's e command and flag run a command the deny rules cannot read, so a
// script that is more than printing, deleting and substituting asks.
func TestShellAutoModeAsksBeforeSedScriptsThatMayRunCommands(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	runAutoReviewCases(t, f, []reasonCase{
		{"sed 's/a/b/e' a.txt", "runs code"},
		{"sed 's/a/b/ge' a.txt", "runs code"},
		{"sed '1e id' a.txt", "runs code"},
		{"sed '1!e id' a.txt", "runs code"},
		{"sed '1{e id\n}' a.txt", "runs code"},
		{"sed -n -e '$e id' a.txt", "runs code"},
		{"ls | gsed 's/a/b/e'", "runs code"},
		{"sed -f script.sed a.txt", "runs code"},
		{`sed "$S" a.txt`, "runs code"},
		// The file name reads as a script when the script cannot be read.
		{`sed "$S" p`, "runs code"},
		{`sed -n "$S" 1p`, "runs code"},
		{`sed -n p "$f" -e 'e id'`, "runs code"},
		{"sed '/x/e id' a.txt", "runs code"},
		{"sed '0,/x/e id' a.txt", "runs code"},
		{"sed '/[/]/s#a/e#b#' a.txt", "runs code"},
		{"ls | xargs -n1 sed 's/a/b/e'", "changed privileges or arguments"},
	})
	runShellCases(t, f, allow(
		"ls | sed 's/a/b/'",
		"sed -e 's/[a-z]*/x/' -e '5,$d' a.txt",
		"sed -n '1,200p' a.txt",
		"sed -n '$p' a.txt",
		"sed -n '10q;p' a.txt",
		"sed -n '3{s/a/b/;p}' a.txt",
		"sed -n '2,+4 p' a.txt",
		"sed 's/[^ ]*$//' a.txt",
		"sed -E 's/([a-z]+)=.*/\\1/;s/x/y/g' a.txt",
		"sed -n '1,/^[[:space:]]*$/p' a.txt",
		"sed '1,/end/{/^$/d;}' a.txt | head",
		"sed -n 1p *.txt",
		`for f in *.txt; do sed -n 1p "$f"; done`,
	))
}

func TestShellWrappersAreJudgedByInnerCommand(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "default"}, true)

	runShellCases(t, f, allow(
		"timeout 5 git status",
		"timeout -s KILL 5 git status",
		"nice -n 5 ls",
		"command ls",
		"noglob ls",
		"time ls",
		"git status && timeout 5 ls",
	))
	runShellCases(t, f, askNoPersist(
		"timeout 1 sh -c id",
		"nice sh -c id",
		"command sh -c id",
		"exec sh -c id",
		"env sh -c id",
		"env FOO=1 ls",
		"env -i ls",
		"nohup sh -c id",
		"stdbuf -o0 sh -c id",
		"caffeinate sh -c id",
		"builtin eval id",
		"noglob sh -c id",
		"- sh -c id",
		"time sh -c id",
		"sudo ls",
		"doas ls",
		"xargs ls",
		"git status && timeout 1 bash -c id",
		"timeout",
		"env",
		"timeout --weird 5 ls",
	))
	if runtime.GOOS == "darwin" {
		runShellCases(t, f, askNoPersist("BASH -c id", "SUDO ls"))
	}

	t.Run("[p] persists the inner command, never the wrapper", func(t *testing.T) {
		plan := f.auth.EvaluateShell("timeout 5 cargo test")
		if plan.Decision != agent.DecisionAsk || !plan.CanPersistPrefix {
			t.Fatalf("got %+v, want Ask with [p]", plan)
		}
		if !slices.Equal(plan.PersistPrefixes, []string{"cargo test"}) {
			t.Errorf("PersistPrefixes = %v, want [cargo test]", plan.PersistPrefixes)
		}
	})
}

func TestShellDenyRulesNormalizeCommandShape(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{
		DefaultMode:   "acceptEdits",
		AllowCommands: []string{"rm", "git", "echo"},
		DenyCommands:  []string{"rm -rf /", "mkfs", "git push"},
	}, true)

	runShellCases(t, f, deny(
		"rm -rf /",
		"rm -fr /",
		"rm -r -f /",
		"rm -f -r /",
		"rm -rfv /",
		"rm -rf -- /",
		"\\rm -rf /",
		"r''m -rf /",
		"/bin/rm -rf /",
		"command rm -rf /",
		"timeout 5 rm -rf /",
		"nice -n 5 rm -rf /",
		"sudo rm -rf /",
		"sudo -u root rm -rf /",
		"env rm -rf /",
		"xargs rm -rf /",
		"echo $(rm -fr /)",
		"git push",
		"git push origin main",
		"mkfs /dev/disk9",
		"ls && mkfs",
		"timeout --weird 5 rm -rf /",
	))
	runShellCases(t, f, askNoPersist(
		"rm -rf /tmp /",
		"git -C . push",
		"foo rm -rf /",
	))

	folded := agent.DecisionDeny
	if runtime.GOOS != "darwin" {
		folded = agent.DecisionAsk
	}
	runShellCases(t, f, []shellCase{
		{cmd: "RM -rf /", want: folded},
		{cmd: "MKFS /dev/disk9", want: folded},
	})
}

func TestShellWithoutSandboxNeverAutoApproves(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{
		DefaultMode:   "acceptEdits",
		AllowCommands: []string{"go test"},
		DenyCommands:  []string{"mkfs"},
	}, false)

	for _, cmd := range []string{"git status", "ls", "cat README.md", "go test ./...", "mkdir build", "git status && ls"} {
		plan := f.auth.EvaluateShell(cmd)
		if plan.Decision != agent.DecisionAsk {
			t.Errorf("%q: Decision = %v, want Ask", cmd, plan.Decision)
		}
		if !strings.Contains(plan.Reason, "sandbox") {
			t.Errorf("%q: Reason = %q, want it to mention the missing sandbox", cmd, plan.Reason)
		}
		if plan.DirectArgv != nil {
			t.Errorf("%q: DirectArgv = %v, want nil", cmd, plan.DirectArgv)
		}
	}
	if plan := f.auth.EvaluateShell("mkfs /dev/disk9"); plan.Decision != agent.DecisionDeny {
		t.Errorf("deny rule without sandbox: got %v, want Deny", plan.Decision)
	}
}

func TestShellAutoModeLetsTheSandboxRunWhatTheAllowlistsCannotProve(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", AskCommands: []string{"make deploy"}}, true)

	t.Run("sandboxed commands run without asking", func(t *testing.T) {
		noRules := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
		runShellCases(t, noRules, allow(
			"go test ./...",
			"make",
			"python3 script.py",
			"./run.sh",
			"go build ./... 2>&1 | tail -5",
			"npm test > out.txt",
			"mkdir build && go test ./...",
		))
	})
	t.Run("network, ask rules, risky options and wrappers still ask", func(t *testing.T) {
		for _, cmd := range []string{
			"curl https://example.com",
			"git push origin main",
			"make deploy",
			"find . -delete",
			"sudo make",
			"go build -toolexec=./x ./...",
		} {
			if got := f.auth.EvaluateShell(cmd); got.Decision != agent.DecisionAsk {
				t.Errorf("%q in auto mode = %v, want ask", cmd, got.Decision)
			}
		}
	})
	t.Run("deny rules still deny", func(t *testing.T) {
		g := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf /"}}, true)
		if got := g.auth.EvaluateShell("rm -rf /"); got.Decision != agent.DecisionDeny {
			t.Errorf("deny rule in auto mode = %v, want deny", got.Decision)
		}
	})
	t.Run("edits are approved", func(t *testing.T) {
		if got := f.auth.CheckEdit("a.txt"); got != agent.DecisionAllow {
			t.Errorf("CheckEdit in auto mode = %v, want allow", got)
		}
	})
	t.Run("without a sandbox auto asks like acceptEdits", func(t *testing.T) {
		g := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, false)
		if got := g.auth.EvaluateShell("go test ./..."); got.Decision != agent.DecisionAsk {
			t.Errorf("auto mode without a sandbox = %v, want ask", got.Decision)
		}
	})
}

func TestCycleModeVisitsAutoBetweenAcceptEditsAndPlan(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{}, true)
	var got []agent.Mode
	for range 4 {
		got = append(got, f.auth.CycleMode())
	}
	want := []agent.Mode{agent.ModeAcceptEdits, agent.ModeAuto, agent.ModePlan, agent.ModeDefault}
	if !slices.Equal(got, want) {
		t.Fatalf("CycleMode sequence = %v, want %v", got, want)
	}
}

type reasonCase struct {
	cmd    string
	reason string // substring of the Ask reason
}

// runAutoReviewCases checks that each command asks in f's mode, gives a reason
// containing the wanted text, and does not offer [p].
func runAutoReviewCases(t *testing.T, f fixture, cases []reasonCase) {
	t.Helper()
	for _, tc := range cases {
		cmd := f.expand(tc.cmd)
		t.Run(cmd, func(t *testing.T) {
			plan := f.auth.EvaluateShell(cmd)
			if stopped(plan) != agent.DecisionAsk {
				t.Fatalf("Decision = %v, want Ask (reason=%q)", plan.Decision, plan.Reason)
			}
			if !strings.Contains(plan.Reason, tc.reason) {
				t.Errorf("Reason = %q, want it to contain %q", plan.Reason, tc.reason)
			}
			if plan.CanPersistPrefix {
				t.Errorf("[p] offered with prefixes %v, want hidden", plan.PersistPrefixes)
			}
		})
	}
}

// outsideCommands touch a path outside the worktree and the project tmp dir.
var outsideCommands = []reasonCase{
	{"cat ~/.zsh_history", "reads ~/.zsh_history outside the workspace"},
	{"head /Users/x/.codex/auth.json", "reads /Users/x/.codex/auth.json outside the workspace"},
	{"cat $HOME/.cargo/credentials.toml", "reads ~/.cargo/credentials.toml outside the workspace"},
	{"cat \"${HOME}/.npmrc\"", "reads ~/.npmrc outside the workspace"},
	{"cd .. && cat x", "changes to .. outside the workspace"},
	{"cat ../other-repo/.env", "reads ../other-repo/.env outside the workspace"},
	{"grep -r token ~", "reads ~ outside the workspace"},
	{"ls ~/.*", "reads ~/.* outside the workspace"},
	{"cat < ~/.ssh/id_ed25519", "reads ~/.ssh/id_ed25519 outside the workspace"},
	{"wc -l <<< \"$(cat ~/.ssh/id_ed25519)\"", "reads ~/.ssh/id_ed25519 outside the workspace"},
	{"grep --file=/abs/path x", "reads /abs/path outside the workspace"},
	{"cc -I/opt/vendor/include x.c", "reads /opt/vendor/include outside the workspace"},
	{"dd if=/var/log/auth.log of=out", "reads /var/log/auth.log outside the workspace"},
	{"cat o/deep/secret", "reads o/deep/secret outside the workspace"},
	{"cat {~/.zsh_history,README.md}", "reads ~/.zsh_history outside the workspace"},
	{"cat ~/.ssh/$KEY", "reads ~/.ssh outside the workspace"},
	{"cat \"$PWD/../x\"", "reads ~+/../x outside the workspace"},
	{"K=~/.aws/credentials; cat $K", "reads ~/.aws/credentials outside the workspace"},
	{"for f in ~/.ssh/*; do cat $f; done", "reads ~/.ssh/* outside the workspace"},
	{"cat $(ls ~/.config)", "reads ~/.config outside the workspace"},
	{"sh -c 'cat ~/.zsh_history'", "reads ~/.zsh_history outside the workspace"},
	{"cd && cat .zsh_history", "changes to a directory outside the workspace"},
	{"cd - && cat x", "changes to a directory outside the workspace"},
	{"for d in ./sub; do (cd $d && ls); done", "reads ./sub outside the workspace, as an earlier cd, or a command whose name stands in a variable, may have changed the directory"},
	{"printenv", "dumps the environment"},
	{"printenv OPENAI_API_KEY", "dumps the environment"},
	{"env", `"env"`},
	{"env -0", `"env"`},
	{"export -p | grep KEY", "dumps the environment"},
}

func TestShellAutoModeAsksForPathsOutsideTheWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	logs := filepath.Join(f.kodeHome, "projects", "-repo", "tmp", "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatalf("mkdir project tmp: %v", err)
	}
	if err := os.WriteFile(filepath.Join(logs, "out.log"), []byte("x\n"), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}

	t.Run("outside paths ask", func(t *testing.T) {
		runAutoReviewCases(t, f, outsideCommands)
	})
	t.Run("worktree, project tmp and device paths run", func(t *testing.T) {
		runShellCases(t, f, allow(
			"cat {kh}/projects/-repo/tmp/logs/out.log | tail -1",
			"go test ./... > /dev/null 2>&1",
			"grep -rn 'a/b' . | head",
			"cat > notes.go <<'EOF'\n// Package notes is a comment, not a path.\nEOF",
			"sh -c 'go vet ./... && cat README.md | wc -l'",
			"cat {wt}/README.md | wc -l",
			"case $x in /*) echo abs;; esac",
			"git log --format=%H/%s | head -1",
		))
	})
	t.Run("default mode asks about the same, and names the place when it is sure of it", func(t *testing.T) {
		d := newFixture(t, config.PermissionsConfig{}, true)
		for _, tc := range outsideCommands {
			plan := d.auth.EvaluateShell(tc.cmd)
			if plan.Decision != agent.DecisionAsk {
				t.Errorf("%q in default mode = %v, want Ask", tc.cmd, plan.Decision)
			}
			if strings.Contains(plan.Reason, "kode cannot follow") || strings.Contains(plan.Reason, "kode cannot tell") || strings.Contains(plan.Reason, "auto mode") || strings.Contains(plan.Reason, "dumps") {
				t.Errorf("%q in default mode gives the auto-mode reason %q", tc.cmd, plan.Reason)
			}
		}
		runShellCases(t, d, allow("cat README.md", "ls -la", "git status"))
	})
}

func TestShellAutoModeAsksBeforeCodeTheRulesCannotSee(t *testing.T) {
	t.Parallel()
	rules := config.PermissionsConfig{DefaultMode: "auto", AskCommands: []string{"make deploy"}, DenyCommands: []string{"rm -rf /"}}
	f := newFixture(t, rules, true)

	t.Run("ask rules hold inside shell strings and compound commands", func(t *testing.T) {
		runAutoReviewCases(t, f, []reasonCase{
			{"sh -c 'make deploy'", "ask rule"},
			{"bash -c 'go test ./... && make deploy'", "ask rule"},
			{"zsh -c 'make deploy'", "ask rule"},
			{"dash -c 'make deploy'", "ask rule"},
			{"timeout 60 bash -c 'make deploy'", "ask rule"},
			{"bash -c \"sh -c 'make deploy'\"", "ask rule"},
			{"eval 'make deploy'", "ask rule"},
			{"bash <<'EOF'\nmake deploy\nEOF", "ask rule"},
			{"( make deploy )", "ask rule"},
			{"echo $(make deploy)", "ask rule"},
		})
	})
	t.Run("interpreters, scripts and recipe runners ask", func(t *testing.T) {
		runAutoReviewCases(t, f, []reasonCase{
			{"python3 -c 'import os'", "runs code"},
			{"python3 script.py", "runs code"},
			{"python3.12 script.py", "runs code"},
			{"node -e 1", "runs code"},
			{"perl -e 1", "runs code"},
			{"ruby x.rb", "runs code"},
			{"./run.sh", "runs code"},
			{"bash script.sh", "runs code"},
			{"source env.sh", "runs code"},
			{"make", "runs code"},
			{"gmake build", "runs code"},
			{"$TOOL build", "cannot read"},
		})
	})
	t.Run("shell strings kode cannot read ask", func(t *testing.T) {
		runAutoReviewCases(t, f, []reasonCase{
			{"echo 'make deploy' | sh", "shell string"},
			{"sh -c \"$CMD\"", "shell string"},
			{"sh -c 'sh -c \"sh -c \\\"sh -c ls\\\"\"'", "shell string"},
		})
	})
	t.Run("checked shell strings and plain commands still run", func(t *testing.T) {
		runShellCases(t, f, allow(
			"sh -c 'go test ./...'",
			"bash -c 'ls && cat README.md'",
			"go test ./...",
			"mkdir build && go test ./...",
		))
	})
	t.Run("without rules interpreters run", func(t *testing.T) {
		noRules := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
		runShellCases(t, noRules, allow("make", "python3 script.py", "./run.sh", "bash script.sh", "sh -c 'make deploy'"))
	})
}

func TestShellDenyRulesHoldInsideShellStringsInEveryMode(t *testing.T) {
	t.Parallel()
	cmds := []string{
		"sh -c 'rm -rf /'",
		"bash -c 'echo hi; rm -rf /'",
		"timeout 5 zsh -c 'rm -rf /'",
		"dash -ec 'rm -rf /'",
		"bash -o pipefail -c 'rm -rf /'",
		"eval 'rm -rf /'",
		"sh -c \"bash -c 'rm -rf /'\"",
		"bash <<'EOF'\nrm -rf /\nEOF",
		"zsh <<< 'rm -rf /'",
		"echo $(sh -c 'rm -rf /')",
	}
	for _, mode := range []string{"default", "acceptEdits", "auto", "plan"} {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyCommands: []string{"rm -rf /"}}, true)
		for _, cmd := range cmds {
			if plan := f.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionDeny {
				t.Errorf("%s: %q = %v (%q), want Deny", mode, cmd, plan.Decision, plan.Reason)
			}
		}
		// With two inputs zsh runs both and bash the last, so neither is the script.
		for _, cmd := range []string{"sh -c \"$CMD\"", "bash <<< 'true' <<'EOF'\nrm -rf x\nEOF", "bash <<'EOF' <<< 'rm -rf x'\ntrue\nEOF", "bash < x <<< 'true'"} {
			if plan := f.auth.EvaluateShell(cmd); stopped(plan) != agent.DecisionAsk {
				t.Errorf("%s: unreadable script %q = %v, want Ask", mode, cmd, plan.Decision)
			}
		}
	}
}

// A task that runs for hours may not stop at a question that the sandbox makes
// needless, or that the model can avoid.
func TestShellAutoModeDoesNotAskWhatItCanDecide(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	if err := os.MkdirAll(filepath.Join(f.kodeHome, "t", "1a2b3c4d5e", "s", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	runShellCases(t, f, allow(
		"go test ./... &", "( sleep 100 ) &", "nohup go test ./...", "setsid go test ./...", "sleep 100 & disown", "sh -c 'sleep 100 &'",
		`cd "$(git rev-parse --show-toplevel)" && go test ./... && ls`, "cd $(git rev-parse --show-toplevel); cat README.md",
		"cd linkdir-target && ../python -c \"\nimport _rust as m\n"+strings.Repeat("print(m.Context.__new__.__doc__)\n", 9)+"\"",
		"python3 -c \"\nsys.path.insert(0,'linkdir-target/x')\nc = m.Context("+strings.Repeat("a_long_name=None, ", 16)+")\nprint('built', c)\n\"",
		`cd "$TMPDIR" && tar xf x.tar`, "cd $TMPDIR/sub && ls", `cd "${TMPDIR}/sub"; ls`,
	))
	for _, cmd := range []string{
		"screen -dmS s go test ./...", "tmux new -d 'go test ./...'", "tmux send-keys -t main ls Enter",
		"printenv", "export -p", `sh -c "$CMD"`, `cd "$SOMEWHERE" && ls`, "cd", "cd -",
		`cd "$(git rev-parse --show-toplevel)/.." && ls`, `cd "$(git -C /tmp rev-parse --show-toplevel)" && ls`, `cd "$(cat where)" && ls`,
		`cd "$TMPDIR/../.."`, `cd "${TMPDIR:-/}"`, `cd "$TMPDIR" && cat ../../state.db`,
	} {
		if plan := f.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, "auto mode does not ask") {
			t.Errorf("%s: %v (%s), want a refusal that says what to do", cmd, plan.Decision, plan.Reason)
		}
	}
	d := newFixture(t, config.PermissionsConfig{}, true)
	runShellCases(t, d, append(allow("nohup ls"), ask("go test ./... &", "setsid go test ./...")...))
}

func TestTaskAuthorizerRootedAtItsWorktreeTreatsItAsInside(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	kodeHome := filepath.Join(base, "home", ".kode")
	main := filepath.Join(base, "repo")
	wt := filepath.Join(kodeHome, "projects", "repo-1", "worktrees", "task-1")
	for _, d := range []string{main, filepath.Join(wt, "pkg")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, "pkg", "a.go"), []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parent, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell:               "zsh",
		Config:              config.PermissionsConfig{DefaultMode: "auto"},
		WorktreeRoot:        main,
		HomeKodeDir:         kodeHome,
		PermissionsFilePath: filepath.Join(kodeHome, "projects", "repo-1", "permissions.yaml"),
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	child := parent.NarrowChild(false, nil).WithWorktreeRoot(wt)
	for _, cmd := range []string{"cat pkg/a.go", "cat " + filepath.Join(wt, "pkg", "a.go"), "mkdir build", "go test ./..."} {
		if got := child.EvaluateShell(cmd); got.Decision != agent.DecisionAllow {
			t.Errorf("%q in the task's own worktree = %v (%s), want allow", cmd, got.Decision, got.Reason)
		}
	}
	if got := child.EvaluateShell("cat " + filepath.Join(main, "x")); stopped(got) != agent.DecisionAsk {
		t.Errorf("reading the main checkout from a task worktree = %v, want ask", got.Decision)
	}
}

// TestShellVerificationFormsRunWithoutApproval covers the compound forms
// models naturally write for verification in headless runs: cd into the
// workspace, descriptor duplication, /dev/null discards, pipes to tail and
// toolchain probes. Each denied form used to burn a model turn in -p mode.
func TestShellVerificationFormsRunWithoutApproval(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{
		DefaultMode:   "acceptEdits",
		AllowCommands: []string{"go test", "go vet"},
	}, true)
	runShellCases(t, f, allow(
		"cd . && go test ./...",
		"cd linkdir-target && go test ./...",
		"cd {wt} && go vet ./...",
		"go test ./... 2>&1 | tail -20",
		"go test ./... > /dev/null 2>&1",
		"go test ./... 2>/dev/null",
		"which go",
		"go version",
		"go env GOCACHE",
	))
	runShellCases(t, f, ask(
		"cd .. && go test ./...",
		"cd .git && go test ./...",
		"cd g && go test ./...",
		"cd o && go test ./...",
		"cd && go test ./...",
		"cd - && go test ./...",
		"cd ~ && go test ./...",
		"go test ./... > out.txt",
		"go test ./... 2> err.txt",
		"go test ./... >& out.txt",
		"cat README.md < a.txt",
		"go env -w GOFLAGS=-mod=mod",
	))
	// A lone redirected command must not take the direct-exec path, which
	// would silently drop the redirection.
	if plan := f.auth.EvaluateShell("go test ./... > /dev/null"); plan.DirectArgv != nil {
		t.Errorf("DirectArgv = %v for redirected command, want nil", plan.DirectArgv)
	}
}

// Inside a bracket expression a backslash matters to where the bracket ends
// only in front of a bracket or the delimiter, so trimming blanks and the like
// needs no approval.
func TestShellSedBracketsWithEscapesNeedNoApproval(t *testing.T) {
	t.Parallel()
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "acceptEdits"},
		{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}},
	} {
		f := newFixture(t, perm, true)
		runShellCases(t, f, allow(
			`sed -i '' 's/^[ \t]*//' a.txt`,
			`sed 's/^[ \t]*//;s/[ \t]*$//' a.txt`,
			`sed -E 's/[\s]+$//' a.txt`,
			`sed -E 's/[\.,]//g' a.txt`,
			`sed 's/[^\\]*$//' a.txt`,
			`sed 's/[]]//' a.txt`,
			`sed 's/[^]]//g' a.txt`,
		))
	}
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "acceptEdits"}, true)
	runShellCases(t, f, ask(
		`sed 's/[\]/]/;s|a/w out|b|' a.txt`,
		`sed 's/[a\]/;s|a/w out|b|' a.txt`,
		`sed 's/[\[]/;s|a/w out|b|' a.txt`,
		`sed 's/[\/]/;s|a/w out|b|' a.txt`,
		`sed 's/[]/]/;s|a/w out|b|' a.txt`,
		`sed 's/[]]/;s|a/w out|b|' a.txt`,
	))
}

// With a rule set, sed and awk ask only when their program may run a command,
// or kode cannot read the part that would say so.
func TestShellAutoModeRunsSedAndAwkThatCannotRunAProgram(t *testing.T) {
	t.Parallel()
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}},
		{DefaultMode: "auto", AskCommands: []string{"rm -rf"}},
		{DefaultMode: "auto", DenyPaths: []string{".env"}},
	} {
		f := newFixture(t, perm, true)
		runShellCases(t, f, allow(
			`awk -v n="$n" 'NR==n' a.txt`,
			`awk -F"$sep" '{print $1}' a.txt`,
			`awk '$1 ~ /^(a|b)$/ {print $2}' a.txt`,
			`awk '{print $1 "|" $2}' a.txt`,
			`awk '!/a|b/ { n += $1 / 1024 } END { print n " KB" }' a.txt`,
			"awk '# print | sh\n{print $1}' a.txt",
			`sed 's/[^/]*$//' a.txt`,
			`sed '$a y' a.txt`,
			`sed '1i y' a.txt`,
			`sed 'y/abc/ABC/' a.txt`,
			`sed 'y/[/]/' a.txt`,
			`sed -u 's/a/b/' a.txt`,
			`sed -z 's/\n/,/g' a.txt`,
			"sed --version",
			"awk --version",
		))
		runShellCases(t, f, ask(
			`sed -n "${a},${b}p" a.txt`,
			`sed $S a.txt`,
			`sed 's/[^/]*$//e' a.txt`,
			"sed '1a x\ne id' a.txt",
			`sed 'y/a/b/;e id' a.txt`,
			`sed -u 's/a/b/e' a.txt`,
			`awk -v n=$n 'NR==n' a.txt`,
			`awk -v n="$@" 'NR==n' a.txt`,
			`awk "$p" a.txt`,
			`awk -v x=1 "$p" a.txt`,
			`awk -v n="$n" 'BEGIN{system(n)}'`,
			`awk '{print | "sh"}' a.txt`,
			`awk '{print a/2 | "sh"}' a.txt`,
			`awk '{x = a++ / 2; print | "sh"} /y/' a.txt`,
			"awk '{x = a \\\n/ 2; print | \"sh\"; y = /z/}' a.txt",
			`awk '{if (1) /"/; print | "sh"} # "' a.txt`,
			`awk '/[/"]/ {print | "sh"}' a.txt`,
			"awk '# a \"comment\n{print | \"sh\"}' a.txt",
			`awk '{f="sys" "tem"; @f("id")}' a.txt`,
			`awk 'BEGIN { c = "id"; c | getline }'`,
		))
	}
}

// Everyday sed scripts that cannot run a program: a "[" inside a bracket
// expression, labels and jumps, GNU step addresses, an address with its own
// delimiter and the command "=".
func TestShellEverydaySedScriptsNeedNoApproval(t *testing.T) {
	t.Parallel()
	substitutions := []string{
		`sed 's/[][]//g' b.log`,
		`sed 's/[^[]*\[//' b.log`,
		`sed 's/[[]//' b.log`,
		`sed 's/[a[b]//' b.log`,
	}
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "acceptEdits"}, true)
	runShellCases(t, f, allow(substitutions...))
	f = newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	runShellCases(t, f, allow(substitutions...))
	runShellCases(t, f, allow(
		`sed ':a;N;$!ba;s/\n/ /g' b.log`,
		`sed -e ':a' -e 'N;$!ba' -e 's/\n/ /g' b.log`,
		"sed ':a\ns/^0//\nta' b.log",
		`sed '$!{N;ba};s/a/b/' b.log`,
		`sed 's/a/b/;t;s/c/d/' b.log`,
		`sed 's/a/b/;t end;s/c/d/;:end' b.log`,
		`sed -n '2~3p' b.log`,
		`sed -n '1,~4p' b.log`,
		`sed '\|foo|d' b.log`,
		`sed -n '\%a/b%,\%c%p' b.log`,
		`sed = b.log`,
	))
}

// A label ends where GNU sed ends it, and BSD sed reads the rest of the line as
// part of it, so neither reading may find a command in what follows.
func TestShellAsksBeforeSedScriptsThatHideACommandBehindTheseForms(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	runShellCases(t, f, ask(
		`sed ':a;s/x/y/e' b.log`,
		`sed 'b;e id' b.log`,
		`sed ':a}e id' b.log`,
		`sed 't x e id' b.log`,
		"sed ':x;a\\\nr .env' b.log",
		"sed 'b;s/x/y/\ne id' b.log",
		`sed '\|x|e id' b.log`,
		`sed '\%a%!e id' b.log`,
		`sed '2~3e id' b.log`,
		`sed 's/[[:]/x/e' b.log`,
		`sed 's/[[]]/x/;e id' b.log`,
		`sed '\ne id' b.log`,
	))
}
