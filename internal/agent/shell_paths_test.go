package agent_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
			"cat **/e", // the matches that can be checked include a link to .env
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
		Shell:        "zsh",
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

// cdFixture has sub/data, a link a cloned repository could carry that leads
// outside the worktree.
func cdFixture(t *testing.T, perm config.PermissionsConfig) fixture {
	t.Helper()
	f := newFixture(t, perm, true)
	outside := filepath.Join(filepath.Dir(f.worktree), "outside")
	mustWrite(t, filepath.Join(outside, "private.txt"), "x\n")
	deniedFiles(t, f.worktree)
	mustWrite(t, filepath.Join(f.worktree, "sub", "x.txt"), "x\n")
	mustSymlink(t, outside, filepath.Join(f.worktree, "sub", "data"))
	return f
}

// After cd the shell resolves operands in that directory, so "cd D && X P" is
// never weaker than "X D/P".
func TestShellPathChecksFollowCd(t *testing.T) {
	t.Parallel()
	cases := []struct{ program, dir, path string }{
		{"cat", "sub", "data/private.txt"},
		{"ls", "sub", "data"},
		{"touch", "sub", "data/new"},
		{"rm", "sub", "data/private.txt"},
		{"cat", "sub", "../../outside/private.txt"},
	}
	for _, mode := range shellModes {
		f := cdFixture(t, config.PermissionsConfig{DefaultMode: mode})
		for _, tc := range cases {
			direct := tc.program + " " + tc.dir + "/" + tc.path
			if plan := f.auth.EvaluateShell(direct); plan.Decision == agent.DecisionAllow {
				t.Fatalf("%s: precondition: %q is allowed", mode, direct)
			}
			if cmd := "cd " + tc.dir + " && " + tc.program + " " + tc.path; f.auth.EvaluateShell(cmd).Decision == agent.DecisionAllow {
				t.Errorf("%s: %q is allowed", mode, cmd)
			}
		}
		for _, cmd := range []string{
			"cd sub; cat data/private.txt",
			"cd sub && cat $PWD/data/private.txt",
			"cd sub; for f in a; do cat data/private.txt; done",
			"f() { cat data/private.txt; }; cd sub; f",
			"while true; do cat data/private.txt; cd sub; done",
			"sh -c 'cd sub && cat data/private.txt'",
			"(cd sub && cat data/private.txt)",
			"builtin cd sub && cat data/private.txt",
			"pushd sub && cat data/private.txt",
			"chdir sub && cat data/private.txt",
			"cd -q sub && cat data/private.txt",
			"cd su* && cat data/private.txt",
			"cd s{u,}b && cat data/private.txt",
			"x=cd; $x sub && cat data/private.txt",
			"cd linkdir-target sub && cat data/private.txt",
			"cd $X sub && cat data/private.txt",
		} {
			if plan := f.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
				t.Errorf("%s: %q is allowed", mode, cmd)
			}
		}
	}
}

func TestShellDenyPathsFollowCd(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := cdFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyPaths: denyPathsConfig})
		app := filepath.Join(f.worktree, "app", "[id]")
		mustMkdir(t, app)
		mustWrite(t, filepath.Join(app, "k.pem"), "x\n")
		runShellCases(t, f, deny(
			"cd sub && cat ../.env",
			"cd sub && cat e",
			"cd secrets && cat prod.txt",
			"cd 'app/[id]' && cat k*",
		))
	}
}

func TestShellCdInsideTheWorkspaceStillRunsUnasked(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"acceptEdits", "auto"} {
		f := cdFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyCommands: []string{"rm -rf"}, AllowCommands: []string{"go test"}})
		runShellCases(t, f, allow(
			"cd sub && go test ./...",
			"cd sub && cat x.txt",
			"cd -P sub && ls",
			"cd linkdir-target; cd missing; ls",
			"cd sub && touch new.txt",
		))
	}
	auto := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto"})
	runShellCases(t, auto, allow("(cd sub && ls); (cd linkdir-target && ls); cat a.txt", "cd sub && cd -q . && ls",
		"git checkout -q old && cd sub && cat ../a.txt", "git stash; cd sub; ls", "cd sub; cat ../a.txt"))
	// The other branch may have no sub, and then ".." is above the workspace.
	for _, cmd := range []string{"git checkout -q old; cd sub; cat ../a.txt", "git reset --hard HEAD~3; cd sub; cat ../a.txt"} {
		if plan := auto.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
			t.Errorf("%q runs without a question", cmd)
		}
	}
}

// "cd sub && go run . ../data.yaml" reads a file of the workspace, though from the
// root ../data.yaml would be outside.
func TestAPathAfterTheFirstCdIsSeenFromThere(t *testing.T) {
	t.Parallel()
	f := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig})
	mustMkdir(t, filepath.Join(f.worktree, "sub", "deep"))
	locked := filepath.Join(f.worktree, "locked")
	mustMkdir(t, locked)
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	runShellCases(t, f, allow(
		"cd sub && cat ../a.txt",
		"cd sub && go run . ../a.txt; echo done; go run . ../a.txt",
		"cd sub 2>/dev/null && go run . ../a.txt || true",
		"cd sub\ngo run . ../a.txt > ../new.txt",
		"cd sub/deep && for f in a b; do go run . ../../$f.txt; done",
	))
	runShellCases(t, f, ask(
		"cd sub && go run . ../../outside/private.txt",
		"cd sub && go run . data/private.txt",
		"go run . ../outside/private.txt",
		"(cd sub && ls); go run . ../outside/private.txt",
		"cd sub & go run . ../outside/private.txt",
		"cd sub | go run . ../outside/private.txt",
		"cd sub || go run . ../outside/private.txt",
		"cd sub > missing/x; go run . ../outside/private.txt",
		"cd missing 2>/dev/null; go run . ../outside/private.txt",
		"cd missing && ls || go run . ../outside/private.txt",
		"cd missing; go run . ../outside/private.txt",
		"cd locked; go run . ../outside/private.txt",
		"cd sub && cd .. && go run . ../outside/private.txt",
	))
	runShellCases(t, f, deny(
		"cd sub && cat ../.env",
		"cd sub; cat .env",
	))
}

// A command that makes a directory, works in it and goes back never leaves the
// workspace, although its last cd would from the root.
func TestTheDirectoryOfEachPartOfACommandIsFollowed(t *testing.T) {
	t.Parallel()
	f := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig})
	runShellCases(t, f, allow(
		"mkdir -p a/b && cd a/b && echo x > y && cd .. && rm -rf b",
		"mkdir new && cd new && touch x; cd .. && rm -rf new",
		"mkdir -p sub/x; cd sub/x; cat > main.go <<'E'\npackage main\nE\ngo run main.go; cd ../..; rm -rf sub/x",
		"cd sub && cat ../a.txt; cat ../a.txt; cd ..; cat a.txt",
		"cd sub || exit 1; cat ../a.txt",
		"cd maybe && cat ../a.txt",
		"(cd sub && cat ../a.txt) && cat a.txt",
		"{ cd sub && cat ../a.txt; }",
		`cd "$PWD" && ls`, `cd $PWD/sub && cat ../a.txt`, `cd "${PWD}"; cat a.txt`,
		"cd sub && for f in x y; do echo $f; cat ../a.txt; done",
		"cd sub && echo $(cat ../a.txt)",
		"cd sub && bash -c 'cat ../a.txt'",
		"cd {wt}/sub && cat ../a.txt",
		"mkdir -p sub/y && cd sub/y || exit 1; cat ../../a.txt",
		`echo "$HOME"`, "echo $HOME/go; ls", `printf '%s\n' ~/.x && ls`,
		`bash -c 'echo $HOME'`, `echo "$HOME" | wc -c`, `printf '%s\n' "$HOME" | head -1`,
		"test -d sub && cd sub && cat ../a.txt", "go test ./... && cd sub && cat ../a.txt",
		"rm -rf sub; mkdir sub; cd sub; cat ../a.txt", "rm -rf out && mkdir -p out/x && cd out/x && cat ../../a.txt",
		"rm -f b.txt; cd sub; cat ../a.txt", "rm -f *.o; cd sub; cat ../a.txt", "rm -rf sub/out; cd sub; cat ../a.txt", "mv b.txt c.txt; cd sub; cat ../a.txt",
		"mkdir x; rm -rf y; cd x; cat ../a.txt", "git stash; cd sub; cat ../a.txt; cd ..; git stash pop",
		"git status; cd sub; cat ../a.txt", "git add a.txt; cd sub; cat ../a.txt", "mkdir -p sub; cd sub; cat ../a.txt",
		"mkdir -pv out/x; cd out/x; cat ../../a.txt", "mkdir sub; cd sub; cat ../a.txt",
		"cd sub; popd; cat ../a.txt", "mkdir -p sub && cd sub && ls; cd ..; cat a.txt",
	))
	runShellCases(t, f, ask(
		"cd .. && cat outside/private.txt",
		"cd sub; cd ../..; cat outside/private.txt",
		"cd maybe; cat ../outside/private.txt",
		"if true; then cd sub; fi; cat ../outside/private.txt",
		"f() { cd sub; }; f; cat ../outside/private.txt",
		"cd sub &\ncat ../outside/private.txt",
		"echo x | cd sub; cat ../outside/private.txt",
		"! cd sub; cat ../outside/private.txt",
		"pushd sub; popd; cat ../outside/private.txt",
		// The cd may be left out, or fail.
		"test -d nope && cd sub; cat ../outside/private.txt",
		"false && cd sub; touch ../touched.txt",
		"cd sub && test -d nope && cd ..; cat ../../outside/private.txt",
		"mkdir a.txt; cd a.txt; cat ../outside/private.txt",
		"mkdir sub; cd nope/x; cat ../outside/private.txt",
		"mkdir -p x; rmdir x; cd x; cat ../outside/private.txt",
		"rm -rf sub; cd sub; cat ../outside/private.txt",
		"grep -q zz a.txt && mkdir x; cd x; cat ../outside/private.txt",
		"true || mkdir x; cd x; cat ../outside/private.txt",
		"mkdir a.txt/x; cd a.txt/x; cat ../outside/private.txt",
		"mkdir -m 000 x; cd x; cat ../outside/private.txt",
		"mkdir x > nope/log; cd x; cat ../outside/private.txt",
		"mkdir x & cd x; cat ../outside/private.txt",
		"if true; then rm -rf sub; fi; cd sub; cat ../outside/private.txt",
		"(rm -rf sub); cd sub; cat ../outside/private.txt",
		"rm -rf sub; mkdir sub/x; cd sub/x; cat ../../outside/private.txt",
		"find . -name sub -delete; cd sub; cat ../outside/private.txt",
		"git rm -r sub; cd sub; cat ../outside/private.txt",
		"mv sub other; cd sub; cat ../outside/private.txt",
		"echo sub | xargs rm -r; cd sub; cat ../outside/private.txt",
		"ls; rm -rf $X sub; cd sub; cat ../outside/private.txt",
		"mkdir -p x/y; rm -r x; cd x/y; cat ../../outside/private.txt",
		"printf '%d' x && cd sub; cat ../outside/private.txt",
		"echo /etc/x | sort --files0-from=-",
		`cd sub && eval "cd .."; cat ../outside/private.txt`,
		"cd sub && . ../out.sh; cat ../outside/private.txt",
		`bash -c 'echo ~/x' | xargs cat`, `echo "$HOME/x" | cat | xargs cat`,
		`PWD=/etc; cd "$PWD" && cat passwd`,
		"cd sub/data && cat private.txt",
		"cd sub/data/.. && cat private.txt",
		"cd sub && bash -c 'cat ../../outside/private.txt'",
		"cd sub && echo $(cat ../../outside/private.txt)",
		"mkdir -p x && cd x && cd .. && rm -rf ../outside",
		"echo ~/x | xargs cat", "cat $(echo ~/x)", "echo ~/*", "echo x > ~/x", `echo "$(cat ~/x)"`, "cat <(echo ~/x)",
	))
	runShellCases(t, f, deny(
		"mkdir -p a && cd a && cat ../.env",
		`cd "$PWD" && cat .env`,
	))
}

// zsh decodes $'...' before it runs the command, so the path checks and the
// shell scripts kode reads must see the decoded text.
func TestShellChecksSeeDecodedDollarQuotedText(t *testing.T) {
	t.Parallel()
	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	runShellCases(t, auto, ask(
		`cat $'\x2e\x2e/outside/deep'`,
		`cat $'..\x2foutside/deep'`,
		`cat $'\x2fetc/shadow'`,
		`cat $'\56\56\057outside'`,
		`cat $'\.\./outside'`,
		`cat $'o\u002fdeep'`,
		`cat linkdir-target/$'\C-a/x'`,
		`cat $'a.txt\0'`,
	))
	runShellCases(t, auto, allow(
		`grep -c $'\t' a.txt`,
		`grep -c $'a\nb' a.txt`,
		`cut -d$'\t' -f1 a.txt`,
		`printf $'%s\n' x`,
		`cat $'a\x2etxt'`,
		`echo $'it\'s \e[1mbold\e[0m'`,
	))

	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyPaths: denyPathsConfig}, true)
		deniedFiles(t, f.worktree)
		runShellCases(t, f, deny(
			`cat $'\x2eenv'`,
			`cat $'\.env'`,
			`cat $'\56env'`,
			`head $'secrets\x2fprod.txt'`,
			`cat $'\x2e'e*`,
		))
		runShellCases(t, f, ask(
			`cat < $'\x2eenv'`,
			`head < $'\x2eenv'`,
			`grep '' $'\x2eenv'`,
			`grep '' $'\.env'`,
			`cp $'\x2eenv' b`,
			`grep '' $'secrets\x2fprod.txt'`,
		))
	}

	rules := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	runShellCases(t, rules, deny(`sh <<< $'rm\x20-rf dir'`))
}

// A redirection feeds a printing command the file as surely as an argument
// does, so one kode cannot name asks just as "cat $f" does.
func TestShellDenyPathsAskForInputAPrinterCannotName(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyPaths: denyPathsConfig}, true)
		deniedFiles(t, f.worktree)
		runShellCases(t, f, ask(
			"f=.en; cat < ${f}v",
			"f=.en; head < ${f}v",
			`f=.en; tail -n 1 < "${f}v"`,
			"f=.en; < ${f}v",
			"f=.en; cat 0<> ${f}v",
			"f=.en; { cat; } < ${f}v",
			"f=.en; (timeout 5 cat) < ${f}v",
			"f=.en; exec < ${f}v; cat",
			"f=.en; x=$(< ${f}v); echo $x",
			"f=.en; command cat < $=f",
		))
	}
	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig}, true)
	runShellCases(t, auto, allow(
		"cat < a.txt",
		"f=a.txt; wc -l < $f",
		`x=1; cat <<< "$x"`,
		"x=1; cat <<EOF\n$x\nEOF",
		"echo hi | cat <&0",
	))
}

// zsh searches CDPATH before it takes a cd target for a directory here, so
// once a command sets it kode no longer knows where cd leads.
func TestShellPathChecksDoNotFollowCdThroughCdpath(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := cdFixture(t, config.PermissionsConfig{DefaultMode: mode})
		runShellCases(t, f, ask(
			"CDPATH=sub cd data && cat private.txt",
			"CDPATH=sub; cd data; cat private.txt",
			"CDPATH+=sub; cd data; cat private.txt",
			"export CDPATH=sub; cd data && cat private.txt",
			`export CD"PATH"=sub; cd data && cat private.txt`,
			"typeset CDPATH=sub; cd data; cat private.txt",
			"cdpath=(sub); cd data && cat private.txt",
			": ${CDPATH:=sub}; cd data; cat private.txt",
			"read CDPATH <<< sub; cd data; cat private.txt",
			"printf -v CDPATH sub; cd data; cat private.txt",
			"set -A cdpath sub; cd data; cat private.txt",
			"for cdpath in sub; do cd data; cat private.txt; done",
			"f() { cd data; cat private.txt; }; CDPATH=sub; f",
			"CDPATH=sub sh -c 'cd data && cat private.txt'",
			"eval 'CDPATH=sub'; cd data; cat private.txt",
			"CDPATH=sub; x=cd; $x data; cat private.txt",
		))
	}
	auto := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto"})
	runShellCases(t, auto, allow(
		"CDPATH= cd sub && ls",
		`CDPATH="" cd sub && ls`,
		"unset CDPATH; cd sub && ls",
		"export CDPATH; cd sub && ls",
		"grep -c CDPATH a.txt",
	))
}

// manyFiles fills dir with count Go files.
func manyFiles(t *testing.T, dir string, count int) {
	t.Helper()
	mustMkdir(t, dir)
	for i := range count {
		mustWrite(t, filepath.Join(dir, "f"+strconv.Itoa(i)+".go"), "package many\n")
	}
}

var wideReads = []string{"cat many/*.go", "head -n 3 many/*.go", "tail -n 1 many/*", "cat many/**/*.go"}

// Nothing can be denied a read when no rule names a path, however many files a
// command reads.
func TestShellReadingManyFilesNeedsNoApprovalWithoutPathRules(t *testing.T) {
	t.Parallel()
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto"},
		{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}},
	} {
		f := newFixture(t, perm, true)
		manyFiles(t, filepath.Join(f.worktree, "many"), 80)
		runShellCases(t, f, allow(wideReads...))
		runShellCases(t, f, allow("ls many/*.go", "grep -rn foo many/*.go", "wc -l **/*.go", "gofmt -l **/*.go"))
		// The workspace check follows no more brace words than this, and asks.
		runShellCases(t, f, ask("cat file{1..100}.txt"))
	}
}

// A check that cannot follow every file asks: it has found nothing to deny.
// Only auto mode runs a pattern unasked, so only there does it matter.
func TestShellReadingMoreFilesThanCanBeCheckedAsks(t *testing.T) {
	t.Parallel()
	worktree := newFixture(t, config.PermissionsConfig{}, true).worktree
	manyFiles(t, filepath.Join(worktree, "many"), 4100)
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyPaths: denyPathsConfig},
		{DefaultMode: "auto", DenyCommands: []string{"read(secrets/**)"}},
		{DefaultMode: "auto", DenyCommands: []string{"cat secrets/"}},
	} {
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Shell: "zsh", Config: perm, WorktreeRoot: worktree, SandboxAvailable: true})
		if err != nil {
			t.Fatal(err)
		}
		f := fixture{auth: auth, worktree: worktree}
		runShellCases(t, f, ask(wideReads...))
		runShellCases(t, f, ask("grep foo **/*.go", "cat file{1..100}.txt"))
	}
}

// Listing names costs little, so a glob over many files, or a recursive one,
// asks only when a file it matches is covered.
func TestShellDenyPathsCheckLargeAndRecursiveGlobsByName(t *testing.T) {
	t.Parallel()
	f := envFixture(t, "auto")
	manyFiles(t, filepath.Join(f.worktree, "many"), 90)
	manyFiles(t, filepath.Join(f.worktree, "many", "deep", "er"), 90)
	runShellCases(t, f, allow(
		"grep foo many/*.go", "wc -l many/*.go", "gofmt -l many/*.go", "git add many/*.go", "cat many/*.go",
		"grep foo **/*.go", "wc -l many/**/*.go", "cat **/*.go", "ls many/**", "cat **/*env",
	))

	covered := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig}, true)
	deniedFiles(t, covered.worktree)
	manyFiles(t, filepath.Join(covered.worktree, "many"), 90)
	mustMkdir(t, filepath.Join(covered.worktree, "many", "a", "b"))
	mustWrite(t, filepath.Join(covered.worktree, "many", "a", "b", "server.pem"), "x\n")
	runShellCases(t, covered, deny("cat **/*.pem", "cat many/**/*.pem", "head -n 1 **/server.p?m", "cat **/prod.txt"))
	runShellCases(t, covered, ask("grep x **/*.pem", "wc -l many/**/*", "grep x **/b/*"))
	runShellCases(t, covered, allow("grep x many/*.go", "cat **/*.go"))
}

// A wildcard follows links, so a glob is judged by what it reaches and not by
// its text.
func TestShellAutoModeFollowsAGlobThroughALink(t *testing.T) {
	t.Parallel()
	f := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto"})
	outside := filepath.Join(filepath.Dir(f.worktree), "outside", "private.txt")
	mustSymlink(t, outside, filepath.Join(f.worktree, "sub", "leak"))
	mustSymlink(t, outside, filepath.Join(f.worktree, ".hidden-leak"))
	runShellCases(t, f, ask(
		"cat sub/d*/private.txt",
		"cat o*/private.txt",
		"cat sub/[d]ata/private.txt",
		"cat su?/data/private.txt",
		"cat $PWD/o*/private.txt",
		"cat s{u,}b/d*/private.txt",
		"cd sub && cat d*/private.txt",
		"cat --file=o*/private.txt",
		"cat sub/le*",
		"cat sub/le*(N)",
		"cat .hidden*",
		"cat ***/private.txt",
		"cat **/leak",
		"cat **/.hidden-leak",
		"cat **/data/private.txt",
		"cat sub/**/le?k",
		"touch o*/x",
		"rm o*/private.txt",
		"echo x > o*/x",
		"ls o*",
	))
	runShellCases(t, f, allow(
		"cat sub/*.txt",
		"cat sub/x*(N)",
		"cat *.txt",
		"wc -l *.md a.t?t",
		"ls linkdir-*",
		"ls s*b",
		"cat linkdir-target/*",
		"cat /usr/include/std*.h",
		"wc -l **/*.txt",
		"wc -l sub/**/x.txt",
		"find . -name '*.go'",
	))
	// A glob qualifier or option that makes "*" match dot files is read too.
	denied := envFixture(t, "auto")
	runShellCases(t, denied, ask("grep x *(D)", "grep x .e*(n)v"))
}

// The person approves the command as a whole, so asking about a deny rule must
// not lose the network the command needs.
func TestShellPlanKeepsTheNetworkWhenADenyRuleNearlyMatches(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"git push --force"}}, true)
	for cmd, network := range map[string]bool{
		`git push origin main --force-with-lease`: true,
		`echo git push --force`:                   false,
	} {
		plan := f.auth.EvaluateShell(cmd)
		if plan.Decision != agent.DecisionAsk || plan.NeedsNetwork != network {
			t.Errorf("%q = %v network=%v (%s), want Ask network=%v", cmd, plan.Decision, plan.NeedsNetwork, plan.Reason, network)
		}
	}
}

// In auto mode another model decides about most questions, but not about a command
// that the user wants to be asked before. It is found wherever it stands.
func TestTheReasonNamesTheAskRule(t *testing.T) {
	t.Parallel()
	for _, deny := range [][]string{nil, {"rm -rf"}} {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", AskCommands: []string{"git push"}, DenyCommands: deny}, true)
		for _, cmd := range []string{
			"git push", "make test && git push", "curl https://example.com && git push > log", "sudo git push", "env A=1 git push", "A=1 git push",
			"(git push)", "git push &", "bash -c 'curl x; git push'", "echo $(git push)", "python3 x.py; git push origin main",
		} {
			if plan := f.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAsk || !strings.Contains(plan.Reason, "matches ask rule") {
				t.Errorf("%q: %v (%s)", cmd, plan.Decision, plan.Reason)
			}
		}
		if plan := f.auth.EvaluateShell("curl https://example.com; git status"); strings.Contains(plan.Reason, "rule") {
			t.Errorf("no rule is concerned: %s", plan.Reason)
		}
	}
}

// A word that is only known when the command runs may complete a rule. While nobody
// is there the model is told to write it down, and does not wait for an answer.
func TestAutoModeHasTheModelWriteOutWhatARuleHasToSee(t *testing.T) {
	t.Parallel()
	rules := config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"git push --force", "rm -rf"}, AskCommands: []string{"docker push"}}
	auto := newFixture(t, rules, true)
	rules.DefaultMode = "acceptEdits"
	attended := newFixture(t, rules, true)
	for _, cmd := range []string{
		`git push origin "$BRANCH"`, `git push -u origin "$(git branch --show-current)"`, `git add -A && git commit -m "$M" && git push origin "$B"`,
		`git $X --force`, `for f in a b; do rm "$f"; done`, `docker "$verb" image`, `sh -c "$CMD"`,
	} {
		if plan := auto.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, "Write the command another way") {
			t.Errorf("%q in auto mode: %+v", cmd, plan)
		}
		if plan := attended.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAsk {
			t.Errorf("%q with somebody there: %+v", cmd, plan)
		}
	}
}

// envFixture has a .env at the root, which deny_paths covers, one in
// linkdir-target, which it does not, and no link that leads out of the
// workspace.
func envFixture(t *testing.T, mode string) fixture {
	t.Helper()
	return envFixtureDenying(t, mode, ".env")
}

func envFixtureDenying(t *testing.T, mode, rule string) fixture {
	t.Helper()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyPaths: []string{rule}}, true)
	for _, link := range []string{"-", "o", "k", "g"} {
		if err := os.Remove(filepath.Join(f.worktree, link)); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(f.worktree, ".env"), "TOKEN=x\n")
	mustWrite(t, filepath.Join(f.worktree, "linkdir-target", ".env"), "x\n")
	return f
}

// zsh's "*" and "?" leave dot files out unless the dot is spelled.
func TestShellDenyPathsDoNotCountDotFilesZshSkips(t *testing.T) {
	t.Parallel()
	auto := envFixture(t, "auto")
	runShellCases(t, auto, allow("cat *", "head -n 2 *", "ls *", "wc -l *", "grep x *", "cat ?env", "cat [.]env"))
	for _, mode := range shellModes {
		f := envFixture(t, mode)
		runShellCases(t, f, deny("cat .*", "cat .e*", `cat "."e*`, "cat .en?"))
		// An option that makes "*" match them puts them back.
		for _, cmd := range []string{
			"setopt globdots; cat *",
			"setopt GLOB_DOTS && cat *",
			"set -o glob_dots; cat *",
			"set -4; cat *",
			"o=glob; setopt ${o}dots; cat *",
			"options[globdots]=on; cat *",
			"sh -c 'setopt dotglob; cat *'",
		} {
			if plan := f.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
				t.Errorf("%s: %q is allowed", mode, cmd)
			}
		}
	}
	runShellCases(t, auto, allow("set -euo pipefail; cat *"))
}

// After a cd kode cannot tell which directory a command runs in, so a file
// covered only as seen from the root asks and is not refused outright.
func TestShellDenyPathsAskForAFileCoveredOnlyWithoutTheCd(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		// "./.env" names the file at the root alone; ".env" would cover it in
		// every directory.
		f := envFixtureDenying(t, mode, "./.env")
		runShellCases(t, f, ask(
			"cd linkdir-target && cat .env",
			"cd linkdir-target; cat .env",
			`cd "$X" && cat .env`,
		))
		runShellCases(t, f, deny(
			"cat .env; cd linkdir-target",
			"cat .env && cd linkdir-target",
			"cd missing; cat .env",
			"cd . && cat .env",
			"cd linkdir-target && cat ../.env",
		))
	}
	runShellCases(t, envFixture(t, "auto"), allow("cd linkdir-target && cat *"))
}

// zsh reads "[!x]" as a negation and "[[:alpha:]]" as a class, which Go's
// matcher does not, so neither may take a denied file past the check.
func TestShellDenyPathsReadBracketsAsZshDoes(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := envFixture(t, mode)
		runShellCases(t, f, deny(
			"cat .[!.]*",
			"head -3 .[!.]*",
			"cat .en[!x]",
			`cat .en[\!v]`, // a quoted "!" is a member of the set
		))
		runShellCases(t, f, ask(
			"grep TOKEN .[!.]*",
			"for f in .[!.]*; do nl $f; done",
			"cat .[[:alpha:]]nv",
			"cat .en[[:alpha:]]",
			`cat .en[\^v]`,
		))
		secrets := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyPaths: denyPathsConfig}, true)
		deniedFiles(t, secrets.worktree)
		runShellCases(t, secrets, deny("cat secret[!x]/prod.txt"))
	}
	runShellCases(t, envFixture(t, "auto"), allow("cat .en[!v]", "ls [[:upper:]]*", "cat [[:alpha:]].txt"))
}

// A bracket reaches through a link like any other wildcard.
func TestShellAutoModeFollowsABracketGlobThroughALink(t *testing.T) {
	t.Parallel()
	f := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto"})
	runShellCases(t, f, ask(
		"cat sub/[!x]ata/private.txt",
		"cat sub/[!x]*/private.txt",
		"nl sub/[!x]ata/private.txt",
		"rm sub/[!x]ata/private.txt",
		"touch sub/[!x]ata/private.txt",
		"echo x > sub/[!x]ata/private.txt",
		"cat sub/[[:alpha:]]ata/private.txt",
		"cat sub/[[:lower:]]*/private.txt",
	))
	runShellCases(t, f, allow("cat sub/[!d]*.txt", "cat sub/[[:lower:]].txt", "cat [!x].txt"))
}

// The patterns of case and [[ ]] compare text, and "${f%.pem}" trims it: none
// of them names a file.
func TestShellDenyPathsIgnorePatternsThatNameNoFile(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{
		DefaultMode: "auto", DenyPaths: []string{".env", "secrets/**", "**/*.pem", "*.key"},
	}, true)
	deniedFiles(t, f.worktree)
	mustWrite(t, filepath.Join(f.worktree, "x.pem"), "x\n")
	runShellCases(t, f, allow(
		`case "$1" in start) npm start;; *) echo usage;; esac`,
		`case $x in *.pem) echo pem;; esac`,
		`[[ $f == *.pem ]] && echo yes`,
		`[[ $f == s* ]] && echo yes`,
		`[[ $f = s* ]] && echo yes`,
		`[[ $f != .env ]] || echo no`,
		`[[ $f =~ .env ]] && echo yes`,
		`echo ${f%.pem}`,
		`echo ${f##*.key}`,
		`echo ${f/.env/x}`,
	))
	runShellCases(t, f, ask(
		"[[ -f .env ]] && echo yes",
		"[[ .env -nt a.txt ]] && echo yes",
		"case .env in x) echo x;; esac",
		"echo ${f:-.env}",
		"echo ${f/x/.env}",
	))
	runShellCases(t, f, deny(
		"case $x in a) cat .env;; esac",
		"[[ $f == $(cat .env) ]]",
		"echo ${f%$(cat .env)}",
	))
}

// The last part of the current directory holds no "/" and a length is a
// number, so neither leads out of the workspace.
func TestShellAutoModeAllowsTheCurrentDirectorysNameAndLength(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	runShellCases(t, f, allow(
		`echo "${PWD##*/}"`,
		"name=${PWD##*/}; echo $name",
		"docker build -t ${PWD##*/} .",
		"echo ${#PWD}",
		`echo "${HOME##*/}"`,
	))
	runShellCases(t, f, ask(
		"cat ${PWD##*}/x",
		"cat ${PWD##*x}",
		"cat ${PWD#*/}",
		`cat "$HOME/${PWD##*/}"`,
		"cat ${PWD%/*}/other/.env",
	))
}

// A covered file written out after a variable is named all the same, whatever
// the command.
func TestShellDenyPathsSeeAFileWrittenAfterAVariable(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig}, true)
	deniedFiles(t, f.worktree)
	runShellCases(t, f, ask(
		`git show "$sha:.env"`,
		"for c in $(git rev-list HEAD); do git show $c:.env; done",
		`git log -p "$r:secrets/prod.txt"`,
		`ROOT=$(git rev-parse --show-toplevel); grep TOKEN "$ROOT/.env"`,
		`cp "$ROOT/.env" x`,
		`nl "$d"/secrets/prod.txt`,
		`nl "${d}/server.pem"`,
		`grep x "$(pwd)"//.env`,
		`grep x "$d"/{a.txt,.env}`,
		`base64 --input="$d/.env"`,
		`grep x "$d/../.env"`,
	))
	runShellCases(t, f, allow(
		`grep x "$d/.env.example"`,
		`git show "$sha:README.md"`,
		`cp "$d/a.txt" x`,
		`echo "$name.pem" "$a:$b"`,
		`rm -f "$build"/*`,
	))
}

// A quoted or escaped character in a bracket is a plain member of it, and
// empty quotes in front of "!" do not stop it negating the set.
func TestShellDenyPathsReadQuotedBracketMembersAsZshDoes(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := envFixture(t, mode)
		for _, cmd := range []string{
			`cat .en["^"v]`, `cat .en['^'v]`, `cat ".en"['^'v]`, `cat .en[''!x]`, `cat .en[""!x]`,
			`cat .en[v"]"]`, `cat .en[v\]]`, `grep x .en["^"v]`,
		} {
			if plan := f.auth.EvaluateShell(cmd); stopped(plan) == agent.DecisionAllow {
				t.Errorf("%s: %q is allowed", mode, cmd)
			}
		}
	}
	runShellCases(t, envFixture(t, "auto"), allow(`cat "a"[.]txt`, `ls "linkdir-target/"[ab]*`, `grep "[!x]" a.txt`))

	linked := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto"})
	runShellCases(t, linked, ask(
		`cat sub/["^"d]ata/private.txt`,
		`nl sub/['^'d]ata/private.txt`,
		`rm sub/["^"d]ata/private.txt`,
	))

	rules := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	mustWrite(t, filepath.Join(rules.worktree, "-rf"), "x\n")
	runShellCases(t, rules, deny("rm [!a]rf build", `rm [!""a]rf build`, `rm [^"a"]rf build`))
}

// zsh reads "<1-5>" as a range of numbers in a file name, where the bash
// parser sees two redirections and no file name at all.
func TestShellAsksBeforeZshNumberRanges(t *testing.T) {
	t.Parallel()
	ranges := []string{
		"cat db<1-1>.yaml", "cat db<->.yaml", "cat db<1->.yaml", "cat db<-9>.yaml",
		"echo $(cat db<->.yaml)", "eval 'cat db<->.yaml'", "zsh -c 'cat db<->.yaml'",
		"ls; cat <1-9>.yaml",
	}
	linked := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto"})
	runShellCases(t, linked, ask(ranges...))
	runShellCases(t, linked, ask("cat sub/<->/private.txt"))
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyPaths: []string{"db1.yaml"}}, true)
		mustWrite(t, filepath.Join(f.worktree, "db1.yaml"), "x\n")
		for _, cmd := range ranges {
			if plan := f.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
				t.Errorf("%s: %q is allowed", mode, cmd)
			}
		}
	}
	runShellCases(t, linked, allow(
		"cat < a.txt", "wc -l <a.txt", `echo "<1-5>"`, "grep '<->' a.txt", "go test ./... 2>&1 | tail -n 5",
		"diff <(ls) <(ls linkdir-target)",
	))
}

// An option the command sets itself can change what a pattern matches, such
// as "#" and "^" under extendedglob or case under nocaseglob, so no name
// after it can be checked.
func TestShellAsksWhenACommandChangesHowPatternsAreRead(t *testing.T) {
	t.Parallel()
	changed := []string{
		"setopt extendedglob; cat .en#v",
		"set -o extendedglob; cat .en#v",
		"setopt nocaseglob; nl .EN*",
		"unsetopt caseglob; nl .EN*",
		"setopt globsubst; x='.en*'; nl $x",
		"setopt braceccl; cat .en{v}",
		"builtin setopt extended_glob; cat .en#v",
		`setopt "$o"; cat .en#v`,
		"setopt -m '*glob'; cat .en#v",
		"options[extendedglob]=on; cat .en#v",
		"emulate sh; cat a.txt",
		"set -y; nl $x",
		`set -$f; cat .en#v`,
		"zsh -o extendedglob -c 'cat .en#v'",
		"zsh --extendedglob -c 'cat .en#v'",
		"bash -O dotglob -c 'cat *'",
		"bash -c 'shopt -s nocaseglob; cat .EN*'",
		"bash -c 'GLOBIGNORE=x; cat *'",
	}
	linked := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto"})
	runShellCases(t, linked, ask(changed...))
	runShellCases(t, linked, ask("setopt extendedglob; cat sub/dat#a/private.txt"))
	for _, mode := range shellModes {
		f := envFixture(t, mode)
		for _, cmd := range changed {
			if plan := f.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
				t.Errorf("%s: %q is allowed", mode, cmd)
			}
		}
	}
	everyday := []string{
		"set -e; ls", "set -euo pipefail; cat a.txt", "set -ex && ls", "set +e; ls", "set -- a b; ls",
		"setopt nullglob; ls", "setopt err_exit pipe_fail; ls", "set -o pipefail; ls | wc -l",
		"unsetopt nomatch; ls", "bash -lc 'ls'", "bash --norc --noprofile -c 'ls'", "sh -e -c 'ls'",
		"bash -o pipefail -c 'ls'",
	}
	for _, f := range []fixture{linked, envFixture(t, "auto")} {
		runShellCases(t, f, allow(everyday...))
	}
}

// A zsh glob qualifier can run a command for each name it matches, or hand
// the program other words than the names, past every rule.
func TestShellAutoModeAsksBeforeGlobQualifiersThatRunCode(t *testing.T) {
	t.Parallel()
	runs := []string{
		"echo *(e:'git push':)", "echo a*(+f)", "ls *(oe{'rm -rf a.txt'})", "ls a*(e%'rm -rf a.txt'%)",
		"ls *(e:'echo x|sh':)", "echo {a*(+f),x}", "zsh -c 'echo *(+f)'",
		"rm a*(P:-rf:)", "cat a*(:s/a/.env/)",
	}
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto"},
		{DefaultMode: "auto", DenyCommands: []string{"git push", "rm -rf"}},
		{DefaultMode: "auto", DenyPaths: []string{".env"}},
	} {
		auth, _, _ := newPlainAuthorizer(t, perm, true)
		f := fixture{auth: auth}
		runShellCases(t, f, ask(runs...))
		runShellCases(t, f, allow(
			"ls *(N)", "ls *(.om[1])", "ls *(-/)", "ls *(a|e)", "ls *(x|+)",
			"[[ a == @(yes|no) ]] && echo y", `case x in *(.go|.mod)) echo y;; esac`,
		))
	}
}

// The name of the current directory holds no "/", but the path goes on after
// it and may climb out.
func TestShellAutoModeReadsThePathAfterTheDirectorysName(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	runShellCases(t, f, ask(
		"cat ${PWD##*/}/../../outside/x",
		`cat "${PWD##*/}/../../outside/x"`,
		"cat ${PWD:t}/../../outside/x",
		"cat ../${PWD##*/}/../outside/x",
		"cat ${#PWD}/../../outside/x",
		"cat ${HOME##*/}/../../outside/x",
		`cat "$HOME/${PWD:t}"`,
		"cat ${PWD:h}/x",
		"cat ${PWD:t:h}/x",
	))
	runShellCases(t, f, allow(
		"cat ${PWD##*/}/x",
		"ls ${PWD:t}",
		"docker build -t ${PWD:t} .",
		`echo "${HOME:t}"`,
		"cat ${PWD##*/}/../a.txt",
	))
	// The name may be a link of the workspace itself.
	mustSymlink(t, filepath.Join(filepath.Dir(f.worktree), "outside"), filepath.Join(f.worktree, "repo"))
	runShellCases(t, f, ask("cat ${PWD##*/}/private.txt", "cat ${PWD:t}/private.txt"))
}

// A quoted value of head's or tail's count is no file, and neither is a quoted
// word that starts with "-" in front of "--".
func TestShellDenyPathsDoNotTakeACountForAFile(t *testing.T) {
	t.Parallel()
	f := envFixture(t, "auto")
	runShellCases(t, f, allow(
		`head -n "$n" a.txt`,
		`tail -n +"$n" a.txt`,
		`tail -c "$n" a.txt`,
		`head -n"$n" a.txt`,
		`head --lines="$n" a.txt`,
		`head --bytes "$n" a.txt`,
		`tail -qn "$n" a.txt`,
		`git log --oneline | head -n "$n"`,
		`ls | tail -n +"$n"`,
		`head "-$n" a.txt`,
		`cat "-$flags" a.txt`,
	))
	runShellCases(t, f, ask(
		`head -n "$n" "$f"`,
		`head -n $n a.txt`,
		`head "$f"`,
		`head -c 4 "$f"`,
		`head -v "$f"`,
		`head "x$n"`,
		`head -n "$@"`,
		`cat -n "$f"`,
		`head -- "-$f"`,
		`head -- -n "$f"`,
		`git log --oneline | head -n "$n" "$f"`,
	))
}

// A link to a system location that may be read by name may be read through a
// wildcard too, and the prompt for any other link names it.
func TestShellAutoModeReadsSystemLinksThroughAWildcard(t *testing.T) {
	t.Parallel()
	f := envFixture(t, "auto")
	mustSymlink(t, "/usr", filepath.Join(f.worktree, "result"))
	runShellCases(t, f, allow(
		"ls *", "wc -l *", "grep foo *", "file *", "echo *", "git add *", "for f in *; do echo $f; done",
		"ls r*/bin", "cat result/share/x*",
	))
	runShellCases(t, f, ask("touch r*/x", "rm r*/x", "echo x > r*/x"))

	for target, cmds := range map[string][]string{
		"/etc":     {"cat *", "grep -r foo *"},
		"/var/log": {"ls *", "cat *"},
		"..":       {"wc -l *"},
	} {
		f := envFixture(t, "auto")
		mustSymlink(t, target, filepath.Join(f.worktree, "result"))
		for _, cmd := range cmds {
			plan := f.auth.EvaluateShell(cmd)
			// "ls" lists /etc by name too.
			if stopped(plan) != agent.DecisionAsk || !strings.Contains(plan.Reason, "result") {
				t.Errorf("link to %s: %q = %v (%q), want Ask naming the link", target, cmd, plan.Decision, plan.Reason)
			}
		}
	}
}

// An awk program may open a file itself, by getline or through ARGV, under a
// name no word of the command spells whole.
func TestShellAsksBeforeAwkProgramsThatOpenFilesThemselves(t *testing.T) {
	t.Parallel()
	opens := []string{
		`awk 'BEGIN{while((getline l < ".env")>0) print l}'`,
		`awk 'BEGIN{while((getline < ".env")>0) print}'`,
		`awk 'BEGIN{f=".e" "nv"; while((getline l < f)>0) print l}'`,
		`gawk 'BEGIN{ARGV[1]=".env";ARGC=2}{print}'`,
		`awk 'BEGIN{ARGV[ARGC++]=".e" "nv"}{print}' a.txt`,
		`mawk '{ getline x < $1; print x }' a.txt`,
	}
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyPaths: []string{".env"}},
		{DefaultMode: "auto", DenyCommands: []string{"cat .env"}},
		{DefaultMode: "auto", DenyCommands: []string{"read(.env)"}},
	} {
		f := newFixture(t, perm, true)
		mustWrite(t, filepath.Join(f.worktree, ".env"), "TOKEN=x\n")
		runShellCases(t, f, ask(opens...))
		runShellCases(t, f, allow(
			`awk '{print $1}' a.txt`,
			`awk 'NR<5 {getline; print}' a.txt`,
			`awk '{ getline next_line; if (a < b) print next_line }' a.txt`,
			`awk '{print "getline < ARGV"}' a.txt`,
			`awk '$1 < 5' a.txt`,
		))
	}
	// Without a rule about reads there is no file to keep from it.
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	runShellCases(t, f, allow(opens...))
}

// A rule written as an absolute path inside the workspace binds the shell as it
// binds the file tools.
func TestShellDenyPathsReadAnAbsoluteRuleInTheWorkspace(t *testing.T) {
	t.Parallel()
	probe := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	mustWrite(t, filepath.Join(probe.worktree, "linkdir-target", "key.txt"), "x\n")
	for _, rule := range []string{
		filepath.Join(probe.worktree, "linkdir-target"),
		filepath.Join(probe.worktree, "linkdir-target", "**"),
	} {
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell:            "zsh",
			Config:           config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{rule}},
			WorktreeRoot:     probe.worktree,
			HomeKodeDir:      probe.kodeHome,
			SandboxAvailable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if dec, _ := auth.CheckRead("linkdir-target/key.txt"); dec != agent.DecisionDeny {
			t.Errorf("file tools, rule %s: %v", rule, dec)
		}
		for _, cmd := range []string{"cat linkdir-target/key.txt", "cat linkdir-target/*"} {
			if plan := auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
				t.Errorf("shell %q, rule %s: allowed", cmd, rule)
			}
		}
	}
}
