package agent_test

import (
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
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
		DenyPaths:    denyPathsConfig,
	}, true)
	mustWrite(t, filepath.Join(f.worktree, ".env"), "TOKEN=x\n")
	runShellCases(t, f, allow(
		`git commit -m "$MSG"`,
		"git commit -m \"$(cat <<'EOF'\nfix: x\n\nbody with * and $x\nEOF\n)\"",
		`git log --since="$D" --oneline`,
		`go test -run "$T" ./...`,
		"x=1; echo $x",
		"rm a.txt",
		"echo $((1+2))",
		"[ -f a.txt ] && echo yes",
		"rm -f internal/*.o",
		"git add internal/*.go",
		`grep -c "end$" a.txt`,
		`echo "costs 5$" a$`,
		"bash <<'EOF'\nwc -l internal/*.go\nEOF",
		"ls -la",
		"cat *.txt",
		"cat a.txt | head",
		"cat .env.example",
		"find . -name '*.go' | wc -l",
		"find . -name *.go",
		"grep -rn 'func main' . | head",
		`grep -rn '\*\*kwargs' .`,
		"git show HEAD:README.md",
		"git diff -- ':!web'",
		"git diff --stat | cat",
		"cp a.txt b.txt",
		"while read -r line; do echo \"$line\"; done < a.txt",
	))
}

// zsh runs the command, so text it replaces must not pass as the plain words
// the bash parser sees: "=rm" is the path of rm, "$=x" splits x into words and
// $'\162m' spells rm.
func TestShellDenyRulesSeeTextZshExpands(t *testing.T) {
	t.Parallel()
	cmds := []string{
		"=rm -rf dir", "''=rm -rf dir", `""=rm -rf dir`, "command =rm -rf dir", "=git push origin main",
		"=sh -c 'rm -rf dir'", "zsh -c '=rm -rf dir'", "x=-rf; rm $=x dir", `$'\162m' -rf dir`, `rm $'\55rf' dir`,
		"r[m] -rf dir", "{rm,-rf,dir}", "rm -r{f,v} dir", "rm * -rf dir", "git pus? origin",
	}
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyCommands: []string{"rm -rf", "git push"}}, true)
		for _, cmd := range cmds {
			if plan := f.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
				t.Errorf("%s: %q is allowed", mode, cmd)
			}
		}
	}
}

// Naming a program by its path changes nothing about what it does, so it asks
// wherever the short name asks.
func TestShellProgramsNamedByPathKeepTheirRisks(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	for _, cmd := range []string{
		"find . -delete", "git -c core.pager=id log", "git push", "xargs rm", "sudo ls", "curl x", "env -C sub ls",
	} {
		short := f.auth.EvaluateShell(cmd)
		if short.Decision == agent.DecisionAllow {
			t.Fatalf("precondition: %q is allowed", cmd)
		}
		for _, long := range []string{"/usr/bin/" + cmd, "timeout 5 /usr/bin/" + cmd, "/usr/bin/timeout 5 " + cmd} {
			plan := f.auth.EvaluateShell(long)
			if plan.Decision == agent.DecisionAllow || plan.NeedsNetwork != short.NeedsNetwork {
				t.Errorf("%q = %v network=%v, %q = %v network=%v", long, plan.Decision, plan.NeedsNetwork, cmd, short.Decision, short.NeedsNetwork)
			}
		}
	}
	runShellCases(t, f, allow("/usr/bin/time go test ./...", "/usr/bin/env python3 x.py"))
	// A path may name any program, so its name alone never allows it.
	d := newFixture(t, config.PermissionsConfig{AllowCommands: []string{"git status"}}, true)
	runShellCases(t, d, ask("./git status", "/usr/bin/ls", "/usr/bin/timeout 5 ls", "timeout 5 ./cat a.txt"))
}

// The same option in another spelling must not slip past a deny rule, whether
// the rule is written with the short or the long form.
func TestShellDenyRulesSeeEquivalentOptions(t *testing.T) {
	t.Parallel()
	rules := []string{"rm -rf", "cp -r", "chmod -R 777", "chown --recursive", "chgrp -R", "git push --force", "git clean -fd", "git branch -D", "git reset --hard", "docker rm -f"}
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyCommands: rules}, true)
		runShellCases(t, f, deny(
			"rm -Rf dir",
			"rm -R -f dir",
			"rm --recursive --force dir",
			"rm -r --force dir",
			"rm --rec --fo dir",
			"rm dir -fR",
			"cp -R a b",
			"cp -a a b",
			"cp --recursive a b",
			"cp --archive a b",
			"chmod --recursive 777 a.txt",
			"chown -R me a.txt",
			"chgrp --recurs me a.txt",
			"git push -f origin",
			"git push --forc origin",
			"git clean --force -d",
			"git branch --delete --force x",
		))
		// Another program's long option, or one kode has no table for, asks.
		runShellCases(t, f, ask(
			"git reset --har",
			"docker rm --force x",
			"git push --force-with-lease",
			"rm -Fr dir",
		))
	}
}

func TestShellDenyRulesLeaveOtherOptionsAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{
		DefaultMode: "acceptEdits", DenyCommands: []string{"rm -rf /", "git push --force", "git branch -D"},
		AllowCommands: []string{"git push", "git commit", "git branch"},
	}, true)
	runShellCases(t, f, allow(
		"git commit -m 'force it'",
		"git branch -d old",
		"rm -rf linkdir-target",
	))
	// These ask for the network, which is not a deny.
	runShellCases(t, f, ask("git push origin main", "git push -u origin x"))
}

// repeat is a zsh keyword: the bash parser reads it as a program name, but zsh
// runs what follows its count as a command of its own.
func TestShellPolicyReadsTheCommandRepeatRuns(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyCommands: []string{"rm -rf"}}, true)
		runShellCases(t, f, deny("repeat 1 rm -rf build", "repeat 1 { rm -rf build }"))
		runShellCases(t, f, ask(
			"x=rm; repeat 1 $x -rf build",
			"repeat 1 {rm,-rf,build}",
			"x=rm; repeat 1 { $x -rf build }",
			"x=rm; repeat 1 y=1 $x -rf build",
		))
	}
	auto := cdFixture(t, config.PermissionsConfig{DefaultMode: "auto"})
	runShellCases(t, auto, ask(
		"repeat 1 printenv",
		"repeat 1 { printenv }",
		"repeat 1 curl x",
		"repeat 1 sudo ls",
		"repeat 1 tmux new -d ls",
		"repeat 1 find . -delete",
		"repeat 1 y=1 curl x",
		"repeat 1 { sudo ls }",
		`repeat "$n" ls`,
		"repeat n ls",
		"repeat 1 cd sub; cat data/private.txt",
		"repeat 1 { cd sub }; cat data/private.txt",
	))
	runShellCases(t, auto, allow("repeat 3 go test ./...", "repeat 2 ls"))
	// A loop is not one command, so no rule or built-in list approves it.
	d := newFixture(t, config.PermissionsConfig{DefaultMode: "default", AllowCommands: []string{"go test"}}, true)
	runShellCases(t, d, askNoPersist("repeat 3 go test ./...", "repeat 2 ls"))
}

// A launcher kode has no table for may start a shell, whose script decides what
// the command does.
func TestShellPolicyReadsAShellStartedByAnUnknownProgram(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, DenyCommands: []string{"rm -rf"}}, true)
		runShellCases(t, f, ask(
			"gtimeout 5 sh -c 'rm -rf dir'",
			"ionice -c2 sh -c 'rm -rf dir'",
			"flock x sh -c 'rm -rf dir'",
			"busybox sh -c 'rm -rf dir'",
			"flock x bash -lc 'rm -rf dir'",
			"timeout 5 flock x sh -c 'rm -rf dir'",
			`flock x sh -c "$S"`,
			"gtimeout 5 sh <<'EOF'\nrm -rf dir\nEOF",
			"flock x sh -c 'make'",
			// The launcher may run code of its own, whatever shell it names.
			"python3 x.py sh -c 'ls'",
		))
	}
	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	runShellCases(t, auto, ask(
		"gtimeout 5 sh -c 'curl x'",
		"busybox sh -c 'find . -delete'",
		"flock x sh -c 'printenv'",
	))
	rules := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	for _, f := range []fixture{auto, rules} {
		runShellCases(t, f, allow(
			"gtimeout 5 sh -c 'go test ./...'",
			"flock x sh -c 'ls -la'",
			"which sh bash",
			"grep -c bash a.txt",
			"ls -c sh",
		))
	}
}

// A glob or brace where the program name goes picks the program at run time,
// behind a wrapper as much as at the start of the line.
func TestShellAsksWhenAPatternNamesTheProgram(t *testing.T) {
	t.Parallel()
	cmds := []string{
		"command r{m,} -rf build", "noglob r{m,} -rf build", "exec r{m,} -rf build", "nice r{m,} -rf build",
		"nice -n 5 r{m,} -rf build", "env r{m,} -rf build", "env A=1 r{m,} -rf build", "timeout 5 r{m,} -rf build",
		"repeat 1 r{m,} -rf build", "command rm{,} -rf build", "command git{,} push", "echo $(command r{m,} -rf build)",
	}
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyCommands: []string{"rm -rf", "git push"}},
		{DefaultMode: "auto", AskCommands: []string{"rm -rf", "git push"}},
	} {
		runShellCases(t, newFixture(t, perm, true), ask(cmds...))
	}
	// Without rules the program still decides which risks apply.
	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	runShellCases(t, auto, ask(
		"/usr/bin/fin[d] . -delete",
		"fin{d,} . -delete",
		"/usr/bin/sud[o] ls",
		"command fin{d,} . -delete",
		"timeout 5 /usr/bin/fin? . -delete",
	))
	rules := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	for _, f := range []fixture{auto, rules} {
		runShellCases(t, f, allow(
			"command ls *.txt",
			"timeout 5 go vet ./{a,linkdir-target}/...",
			"nice -n 5 wc -l *.txt",
			"env ls a.t*",
			"command -v go",
			"command [ -f a.txt ]",
		))
	}
}

// A variable as a wrapper's own value must not be skipped over: the program
// after it would be taken for that value and what it does never checked.
func TestShellWrapperValueInAVariableKeepsTheProgramsRisks(t *testing.T) {
	t.Parallel()
	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	runShellCases(t, auto, ask(
		`timeout "$T" sudo rm x`,
		"timeout ${T:-60} find build -name '*.o' -delete",
		`timeout "$t" tmux new -d ls`,
		`nice -n $N git config user.name x`,
		`stdbuf -o "$x" find . -delete`,
		`timeout "$T" rm /etc/hosts`,
		`echo "$(timeout "$T" sudo ls)"`,
	))
	for _, cmd := range []string{
		`timeout "$T" git push origin main`,
		`timeout "${T:-60}" npm install`,
		`caffeinate -t "$x" curl y`,
	} {
		if plan := auto.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAsk || !plan.NeedsNetwork {
			t.Errorf("%q = %v network=%v (%s), want Ask with the network", cmd, plan.Decision, plan.NeedsNetwork, plan.Reason)
		}
	}
	runShellCases(t, auto, allow(
		`timeout "$T" go test ./...`,
		`timeout 60 $GO test ./...`,
		`nice -n "$N" go build ./...`,
		`"$PY" x.py`,
	))
}

// A short option may spell a long one a rule names only where programs
// conventionally shorten it so, not wherever the first letters agree.
func TestShellDenyLongOptionsLeaveUnrelatedShortOptionsAlone(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"default", "acceptEdits", "auto"} {
		f := newFixture(t, config.PermissionsConfig{
			DefaultMode: mode, DenyCommands: []string{"docker run --privileged", "git commit --amend"},
			AllowCommands: []string{"docker run", "git commit"},
		}, true)
		runShellCases(t, f, allow("docker run -p 8080:80 nginx", "git commit -am fix", "git commit -a -m fix"))
		runShellCases(t, f, ask("git commit --amen"))
		runShellCases(t, f, deny("docker run --privileged nginx", "git commit --amend -m fix"))
	}
	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"git commit --amend"}}, true)
	runShellCases(t, auto, allow(`git commit -am "fix: x"`, `git commit -a -m "fix: x"`))

	short := newFixture(t, config.PermissionsConfig{
		DefaultMode: "auto", DenyCommands: []string{
			"docker rm --force", "git rm --recursive", "docker image prune --all", "terraform apply --yes",
			"git push --delete", "git commit --no-verify",
		},
	}, true)
	runShellCases(t, short, ask(
		"docker rm -f x", "git rm -r dir", "git rm -R dir", "docker image prune -a", "terraform apply -y",
		"git commit -n -m fix",
	))
}

// A glob that starts a word may hide an option, so the files it matches now
// are judged, as long as no earlier command can have added one.
func TestShellDenyRulesJudgeWhatALeadingGlobMatches(t *testing.T) {
	t.Parallel()
	files := []string{"a.tmp", "b.o", "c.log", "linkdir-target/d.o"}
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}},
		{DefaultMode: "auto", AskCommands: []string{"rm -rf"}},
	} {
		f := newFixture(t, perm, true)
		for _, name := range files {
			mustWrite(t, filepath.Join(f.worktree, name), "x\n")
		}
		runShellCases(t, f, allow(
			"rm *.tmp",
			"rm -f *.o",
			"rm -f *.log *.tmp",
			"rm -f *.none",
			"rm -f ?.o && echo done",
			"ls; rm -f *.o",
			"cd linkdir-target && rm -f *.o",
			"rm -f *.log && go test ./...",
		))
		runShellCases(t, f, ask(
			`rm "$tmp"`,
			"touch -- -rf; rm *.tmp",
			"echo x > -rf && rm *.tmp",
			"x=-rf; cp a.txt $x; rm *.tmp",
			"sh -c 'touch -- -rf'; rm *.tmp",
			`cd "$d" && rm *.o`,
			"rm **/*.o",
			"rm *(N)",
			"rm -f [[:alpha:]].o",
		))
	}
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	mustWrite(t, filepath.Join(f.worktree, "linkdir-target", "-rf"), "x\n")
	runShellCases(t, f, allow("rm *.txt"))
	runShellCases(t, f, deny("cd linkdir-target && rm *"))
	mustWrite(t, filepath.Join(f.worktree, "-rf"), "x\n")
	runShellCases(t, f, deny("rm *", "rm ?rf build"))
}

// The subcommand is readable behind the tool's own options even when one of
// their values is a variable, and a program that only reads its arguments runs
// none of them.
func TestShellDenyRulesSeeTheSubcommandBehindGlobalOptions(t *testing.T) {
	t.Parallel()
	rules := []string{"git push", "kubectl delete", "npm publish"}
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyCommands: rules},
		{DefaultMode: "auto", AskCommands: rules},
	} {
		f := newFixture(t, perm, true)
		runShellCases(t, f, allow(
			`git --no-pager diff "$base"`,
			`grep git "$f"`,
			"which git $x",
			`echo kubectl "$x"`,
			`kubectl -n "$ns" get pods`,
			`kubectl --namespace="$ns" get pods`,
			`npm --prefix "$d" test`,
		))
		runShellCases(t, f, ask(
			`git --no-pager "$verb"`,
			`kubectl -n "$ns" "$verb" pods`,
			"kubectl -n $ns get pods", // may be no word at all, or several
			`kubectl -n "${a[@]}" get pods`,
			`kubectl -n "$@" get pods`,
			`kubectl --unknown "$ns" get pods`,
			`npm --prefix "$d" $cmd`,
			`env $E grep git "$f"`,
			`flock x grep git "$f"`,
			`git -C "$d" "$verb"`,
		))
	}
}

// One unquoted variable in a wrapper's arguments may vanish while a later one
// gives the wrapper its value, so the command starts after either.
func TestShellWrapperKeepsTheProgramsRisksWhenAVariableVanishes(t *testing.T) {
	t.Parallel()
	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	for _, prefix := range []string{`timeout $O "$T" `, "timeout $O $T ", `nice -n $N "$M" `, `stdbuf $A "$B" `} {
		for cmd, network := range map[string]bool{"git push origin main": true, "npm install": true, "npm view react version": true, "npm create vite@latest app": true, "pip download six": true, "find . -delete": false, "sudo ls": false} {
			plan := auto.auth.EvaluateShell(prefix + cmd)
			if plan.Decision != agent.DecisionAsk || plan.NeedsNetwork != network {
				t.Errorf("%q = %v network=%v (%s), want Ask network=%v", prefix+cmd, plan.Decision, plan.NeedsNetwork, plan.Reason, network)
			}
		}
	}
	runShellCases(t, auto, allow(`timeout $O "$T" go test ./...`, `nice -n $N "$M" go build ./...`, `timeout $O "$T" ls -la`))
}

// Programs shorten a long option to its first letter far more often than any
// table can list, and some read "-name" and "--name" alike.
func TestShellDenyRulesSeeShortAndSingleDashSpellings(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{
		DefaultMode: "auto", DenyCommands: []string{
			"docker compose down --volumes", "psql --command", "terraform apply --auto-approve", "tofu apply -auto-approve",
		},
	}, true)
	runShellCases(t, f, ask("docker compose down -v", "psql -c x", "psql -qc x db"))
	runShellCases(t, f, deny(
		"terraform apply -auto-approve",
		"terraform apply -auto-approve=true",
		"tofu apply --auto-approve",
		"tofu apply --auto-approve=true",
	))
	runShellCases(t, f, allow("docker compose down", "terraform apply -lock=false", "docker compose down -t 5"))
}

// A function runs when it is called and a loop runs again, so a glob in one
// may match a file that is created further on in the text.
func TestShellDenyRulesDoNotListAGlobThatMayRunLater(t *testing.T) {
	t.Parallel()
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}},
		{DefaultMode: "auto", AskCommands: []string{"rm -rf"}},
	} {
		f := newFixture(t, perm, true)
		mustWrite(t, filepath.Join(f.worktree, "xf"), "x\n")
		runShellCases(t, f, ask(
			"clean() { rm *f; }; touch -- -rf; clean",
			"clean() { rm *f a.txt; }; echo > -rf; clean",
			"function clean { rm *f; }; touch -- -rf; clean",
			"eval 'clean() { rm *f; }'; touch -- -rf; clean",
			"while rm *f; do touch -- -rf; done",
			"until rm *f; do echo > -rf; done",
			"for i in 1 2; do rm *f; touch -- -rf; done",
			"repeat 2 rm *f \\; ; touch -- -rf",
			"repeat 2 { rm *f; touch -- -rf }",
		))
		runShellCases(t, f, allow(
			"for f in a.txt README.md; do echo $f; done; rm *f",
			"for i in 1 2; do rm -f *.o; done",
			"while false; do echo x; done; rm *f",
		))
	}
}

// A quoted variable behind plain text or "--" cannot be an option, and one
// that starts with other text cannot be an operand a rule names.
func TestShellDenyRulesAskOnlyWhereAVariableCouldCompleteThem(t *testing.T) {
	t.Parallel()
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyCommands: []string{"rm -rf", "git reset --hard", "git push origin main"}},
		{DefaultMode: "auto", AskCommands: []string{"rm -rf", "git reset --hard", "git push origin main"}},
	} {
		f := newFixture(t, perm, true)
		runShellCases(t, f, allow(
			`rm -f "gen/$name.js"`,
			`rm "src/$f"`,
			`rm -f ./"$f"`,
			`rm -f 'src/'"$f"`,
			`rm -f -- "$f"`,
			`rm -- "$f"`,
			`rm -f -- $f`,
			`rm -- *.txt`,
			`git reset -- "$f"`,
			`git log "v$n"`,
		))
		runShellCases(t, f, ask(
			`rm "$f"`,
			`rm -f "$dir/x"`,
			`rm "-$f"`,
			`rm "--$f"`,
			`rm -f $f`,
			`rm "src/"$f`,
			`rm "src/$@"`,
			`rm -f "a"$=f`,
			`git reset "$f"`,
			`git reset --h"$x"`,
			`git push origin "m$x"`,
			`git push "$remote" main`,
			`git push -- "$remote" main`,
			`sudo -- rm "$f"`,
		))
		// A script with a variable in it is still not plain.
		runShellCases(t, f, ask(`sed "1a $x" a.txt`, `sed "s/a/b/;$x" a.txt`, `sed "-n$x" a.txt`))
	}
}

// A readable subcommand other than the rule's rules it out for tools that run
// one, and the value of an option that takes one is no subcommand.
func TestShellDenyRulesLeaveOtherSubcommandsOfMoreToolsAlone(t *testing.T) {
	t.Parallel()
	rules := []string{
		"gh pr merge", "uv publish", "poetry publish", "gradle publish", "terraform destroy", "brew uninstall",
		"docker compose down",
	}
	for _, perm := range []config.PermissionsConfig{
		{DefaultMode: "auto", DenyCommands: rules},
		{DefaultMode: "auto", AskCommands: rules},
	} {
		f := newFixture(t, perm, true)
		runShellCases(t, f, allow(
			`gh pr view "$n"`,
			`gh pr create --title "$t" --body "$b"`,
			`gh -R me/repo pr view "$n"`,
			`uv run pytest -k "$t"`,
			`uv --directory "$d" run pytest`,
			`poetry run pytest "$t"`,
			`gradle test --tests "$t"`,
			`gradle -p "$d" test`,
			`terraform plan -var "x=$v"`,
			`terraform -chdir="$d" plan`,
			`brew info "$p"`,
			`docker compose up "$svc"`,
		))
		runShellCases(t, f, ask(
			`gh pr "$verb"`,
			`gh "$group" merge 1`,
			`gh -R "$r" pr "$verb"`,
			`uv "$cmd"`,
			`poetry "$cmd"`,
			`gradle "$task"`,
			`gradle test "$task"`,
			`terraform "$action"`,
			`terraform -chdir=infra "$action"`,
			`brew "$cmd" x`,
			`docker compose "$verb"`,
			`docker compose -f x.yml "$verb"`,
		))
	}
}
