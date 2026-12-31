package agent_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A file outside stays one however the options in front of it are put together, and a pattern
// that looks like a path stays a pattern.
func TestOptionsThatStandTogetherHideNoFile(t *testing.T) {
	t.Parallel()
	auth, worktree, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	outside := filepath.Join(filepath.Dir(worktree), "other", "f.txt")
	if err := os.MkdirAll(filepath.Dir(outside), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("OUTSIDE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{
		"sed -ne1p OUT", "sed -Ene 1p OUT", "sed --expression=1p OUT", "sed --expr=1p OUT", "sed -nf x OUT", "sed --file=x OUT", "sed -i.before 1d OUT",
		"grep -ie. OUT", "grep -rie . OUT", "grep --regexp=. OUT", "grep --reg=. OUT", "grep -fx OUT", "grep -vfx OUT", "grep --file=x OUT", "grep -m1 . OUT", "grep -im 1 . OUT",
		"rg -ie. OUT", "rg --regexp=. OUT", "awk -vx=1 1 OUT", "awk -fx OUT", "sort -t, OUT", "cut -d, -f1 OUT", "cut -f1 -d , OUT",
		"cat <<EOF | xargs cat\nOUT\nEOF", "xargs -n1 cat <<EOF\nx OUT\nEOF", "while read -r f; do cat \"$f\"; done <<EOF\nOUT\nEOF",
		"cat <<'EOF' | while read -r f; do cat \"$f\"; done\nx\nOUT\nEOF", "mapfile -t all <<EOF\nOUT\nEOF\ncat \"${all[@]}\"",
		"xargs cat <<EOF\n\"OUT\"\nEOF", "while IFS=, read -r a b; do cat \"$b\"; done <<EOF\nx,OUT\nEOF", "sh -c 'xargs cat' <<EOF\nOUT\nEOF", "cat <<EOF | sh -c 'xargs cat'\nOUT\nEOF", `echo "x OUT" | xargs cat`, `xargs cat <<< "x OUT"`,
		"grep OUT -e .", "grep -r OUT -ie .", "sed OUT -ne p", "sed -n OUT -e 1p", "rg OUT -e .", "sort -ok OUT", "sort -Tk OUT", "gawk -dv 1 OUT", "rg -Ekoi8-r . OUT", "grep -vfOUT x", "sed -nfOUT x",
		"sed 'r OUT' x", "sed -ne 'r OUT' x", "sed --expression='1r OUT' x", "sed '/a/rOUT' x",
		"sed '/i/Ir OUT' x", "sed '/i/Mr OUT' x", `sed '\#i#r OUT' x`, "sed 'r ./../other/f.txt' x", "sed 'r x/../../other/f.txt' x",
		"while read -r n; do cat \"$n.txt\"; done <<EOF\nDIR/f\nEOF", "xargs -I{} cat {}.txt <<< DIR/f", "while IFS='|' read -r a b; do cat \"$b\"; done <<EOF\nx|OUT\nEOF",
		"awk '{print $1}' <<EOF | xargs cat\nOUT\nEOF", "cat > list <<EOF\nOUT\nEOF\nxargs cat < list", "echo OUT > list; cat list | xargs cat", "read -r f <<EOF\nOUT\nEOF\ncat \"$f\"",
		"while read -r f; do while read -r l; do echo \"$l\"; done < \"$f\"; done <<EOF\nOUT\nEOF", "while read -r f; do echo \"$(<\"$f\")\"; done <<EOF\nOUT\nEOF", "while read -r f; do files+=(\"$f\"); done <<EOF\nOUT\nEOF\ncat \"${files[@]}\"",
		"while read -r d; do cat \"$d/other/f.txt\"; done <<EOF\n..\nEOF", "parallel cat <<EOF\nOUT\nEOF", "while read -r f; do echo \"$f\"; done <<EOF | xargs cat\nOUT\nEOF", "{ read -r f; } <<EOF\nOUT\nEOF\ncat \"$f\"",
		"cat > ./list <<EOF\nOUT\nEOF\necho x >> list; xargs cat < list", "while IFS='#' read -r a b; do cat \"$b\"; done <<EOF\nx#OUT\nEOF", "sed '" + strings.Repeat("s/r/r/;", 80) + "r OUT' x", "while read -r p; do grep x \"$p\"; done <<EOF\nOUT\nEOF",
	} {
		if plan := auth.EvaluateShell(strings.NewReplacer("OUT", outside, "DIR", filepath.Dir(outside)).Replace(cmd)); plan.Decision == agent.DecisionAllow {
			t.Errorf("%q reads a file outside unasked", cmd)
		}
	}
	for _, cmd := range []string{
		"grep -rie /api/v1 .", "grep -rne '/start' x", "grep --regexp=/api/v1 x", "grep -r /api/v1 .", "rg -ie /api/v1 .", "rg -g '*.go' -e /api .", "grep -A3 /api x", "grep -nA 3 /api x",
		"sed -ne '/start/,/end/p' x", "sed -n '/start/,/end/p' x", "sed --expression='/a/d' x", "sed -E -e '/a/d' -e '/b/d' x", "sed -i.before '/a/d' x", "awk -F: '/root/ {print $1}' x", "sort -t/ -k2 x", "cut -d/ -f1 x",
		"cat <<EOF > notes\n/etc/passwd\nEOF", "python3 - <<EOF\nprint('/etc/passwd')\nEOF", "cat <<EOF | xargs cat\nx\nEOF",
		"cat > main.go <<'EOF'\npackage main // x\n\nvar a = 1 / 2 /* y */\n// see /etc/passwd\nEOF\nfind . -name '*.go' | xargs gofmt -l", "cat > Dockerfile <<'EOF'\nWORKDIR /usr\nCOPY . /etc\nEOF\nwhile read -r l; do echo \"$l\"; done < Dockerfile",
		"while read -r at; do echo \"$at\"; done <<EOF\n/api/v1/users\nEOF", "sed 's/ r /abc/' x", "sed -E 's#(a) r #/etc/#' x", "grep -r 'x' . --include '*.go' -A 3", "sort x -k 2 -t /",
		"sed '/a/,/r/{s/x/y/}' x", "sed 's/, r/, R/;/x/d' x", `sed -i '5a\    r /tmp/x' x`, "sed -i 's/for /for r /; /tmp/d' x", "xargs echo <<< '1 / 2'", "echo 'a / b' | xargs echo", `read -r a b <<< "1 / 2"; echo "$a"`,
		"while read -r path code; do echo \"$path -> $code\"; done <<EOF\n/ 200\n/etc 404\nEOF", `printf 'GET /\nGET /health\n' | while read -r m p; do grep -c "$p" x; done`,
		"while read -r p; do grep -c \"$p\" x; done <<EOF\n/ 1\n/health 2\n// a comment\n- see ../docs\nEOF", "cat <<EOF | while read -r l; do echo \"$l\" >> x; done\nlocation / {\nroot /srv/none/x;\nEOF",
		"sed -i '/^FROM/a WORKDIR /tmp' x", "sed -i '$a TMPDIR /var/tmp' x", "while read -r l; do grep -qxF \"$l\" x || echo \"$l\" >> x; done <<EOF\n/tmp\n/home\nEOF",
		"tee a.go <<'EOF' | xargs echo\npackage a // x\nEOF", "while read -r from to; do sed -i \"s#$from#$to#g\" x; done <<EOF\n../old ../new\nEOF",
	} {
		if plan := auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow {
			t.Errorf("%q = %v (%s), want it allowed", cmd, plan.Decision, plan.Reason)
		}
	}
}

// ps prints the environment of a program, with its keys, for a letter or a variable. What a
// command sees of the machine, it sees by plain viewers alone.
func TestPsKeepsTheKeysOfOthers(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]struct{ runs, views bool }{
		"ps aux": {true, true}, "ps -ef": {true, true}, "ps -o pid,etime,command -p 12": {true, true}, "ps aux | grep node | grep -v grep | head -5": {true, true},
		"ps -p $$": {true, true}, "ps -p $pid": {true, true}, "ps -p $PID -o etime=": {true, true}, "ps -p $pid -o pid,etime,command": {true, true}, "ps -p $(pgrep x) -o etime": {true, true}, "ps -p $(pgrep x | head -1)": {true, true},
		"ps axo pid,user,%cpu,%mem,command": {true, true}, "ps -C node": {true, true}, "ps -ef -p 12": {true, true}, "ps -eo pid,comm --no-headers": {true, true}, "ps -eZ": {true, true}, "LC_ALL=C ps aux": {true, true}, "COLUMNS=200 ps aux": {true, true}, "ps p 12": {true, true},
		"ps aux; echo $?": {true, true}, "ps aux | grep \"$name\"": {true, true}, "ps aux | awk '{print $2}' | xargs kill": {true, true}, "/bin/ps aux": {true, true}, "ls -l src; ps aux > list; grep x list": {true, true},
		"./ps aux": {true, false}, "ps aux | ./grep x": {true, false}, "ps aux; tmp/head -1": {true, false}, "path=(bin $path); ps aux | grep x": {true, false}, "functions[ps]='/bin/ps eww'; ps": {true, false},
		"for PATH in bin; do ps aux; done": {true, false}, "for COMMAND_MODE in legacy; do ps -e; done": {true, false}, "for i in 'path[$(/bin/ps eww)]'; do ps aux; done": {true, false},
		"[[ 'path[$(x)]' -eq 0 ]]; ps aux": {true, false}, "printf %d 'path[$(x)]'; ps aux": {true, false}, "x='path[$(x)]'; ps -p \"$((x))\"": {}, "((x)); ps aux": {true, false}, "let x; ps aux": {true, false}, `ps -p "${pid@P}"`: {},
		"ps $$": {true, true}, "ps -o ppid= $$": {true, true}, "ps -o rss= $PID": {true, true}, "ps -p$PID": {true, true}, "ps -p$pid -o etime": {true, true},
		"kill $pid; sleep 1; ps -p $pid": {true, true}, "if ps -p $pid > /dev/null; then echo up; fi": {true, true}, "while ps -p $pid > /dev/null; do sleep 1; done": {true, true}, "PID=$(pgrep -f vite); ps -p $PID": {true, true},
		"ps -u \"$USER\"": {true, true}, "ps -p \"$(cat .pid)\"": {true, true}, "ps aux | rg node": {true, true}, "ps aux | column -t": {true, true}, "printf 'x\\n'; ps aux": {true, true}, "df -h; ps aux": {true, true}, "time ps aux": {true, true},
		"cd sub && ps aux | grep x": {true, true}, "[ -n \"$pid\" ] && ps -p \"$pid\"": {true, true}, "server_pid=$(pgrep x); ps -p $server_pid": {true, true},
		"ps -p $(pgrep -d, -f vite) -o pid,command": {true, true}, "ps -fp $(pgrep -d, node)": {true, true}, "ps -u $(whoami)": {true, true}, "ps -u $(id -un)": {true, true}, "ps -t $(tty)": {true, true}, "ps -o pid,args $(pgrep go)": {true, true},
		"for i in $(seq 1 5); do ps aux | wc -l; done": {true, true}, "for i in {1..5}; do ps aux | wc -l; done": {true, true}, "n=5; ps aux | head -n $n": {true, true}, "pat='x'; ps aux | grep -E \"$pat\"": {true, true}, "pkill -f x; pgrep -fl x": {true, true},
		"pid=auxE; ps $pid": {}, "for p in auxE; do ps $p; done": {}, "p=\"$(echo auxE)\"; ps $p": {}, "pid=12; pid=eww; ps $pid": {}, "read -r pid <<< eww; ps $pid": {}, "name=auxE; ps $name": {}, "printf -v PATH %s bin; ps aux | grep x": {true, false}, "printf -v pid eww; ps $pid": {},
		"./server & sleep 1; lsof -i :8080": {true, false}, "ps -p $(cat .pid)": {}, "p=auxE; ps $=p": {}, "x=eww; ps -P \"$x\"": {}, "ps -p $(pgrep -d ' e ' sh)": {}, "[ 'path[$(x)]' -eq 0 ]; ps aux": {true, false}, "printf %d 'x[1]'; ps aux": {true, false},
		"ps ???": {}, "ps *": {}, "ps -N e": {}, "ps -N eww": {}, "ps axo pid,environ": {}, "ps axoe": {true, true}, "ps -o pid axe": {}, "ps $x": {}, "PS_FORMAT=env ps aux": {}, "pid=$(echo 1 eww); ps -p $pid": {true, false}, "ps aux &": {true, false},
		"ps aux | sort --compress-program=./x": {true, false}, "ps aux | xargs ./x": {true, false}, "ps aux | sed 's/a/b/e'": {true, false}, "ps -p $$ -o e": {true, true},
		`ps -o rss= -p "$pid"`: {true, true}, `pid=$(pgrep -f vite) && ps -p "$pid"`: {true, true}, "ps -ax -o pid,command | awk '{print $1}'": {true, true},
		"for i in 1 2 3; do ps aux | wc -l; sleep 1; done": {true, true}, "lsof -nP -iTCP:3000": {true, true}, "top -l 1 | head -20": {true, true},
		"ps eww -p 12": {}, "ps e": {}, "ps auxe": {}, "ps axEww": {}, "ps -E": {}, "ps -A -o command -E": {}, "ps aux e": {}, "ps -o pid,env": {}, "ps -ef e": {}, "ps --deselect e": {},
		"COMMAND_MODE=legacy ps -e": {}, "env COMMAND_MODE=legacy ps -e": {}, "ls; ps eww": {}, "sh -c 'ps eww'": {}, "ps eww | grep KEY": {},
		"ps -p 1; python3 x.py": {true, false}, "echo ps; python3 x.py": {true, false}, "python3 x.py; ps aux": {true, false}, "ps aux; make": {true, false}, "x=eww; ps $x": {},
		"pgrep x | xargs ps -p": {true, false}, "ps aux | awk '{system(\"ps eww\")}'": {true, false}, "export COMMAND_MODE=legacy; ps -e": {true, false}, "COMMAND_MODE=legacy; ps -e": {true, false},
		"p() { ps aux; }; p": {true, false}, "eval 'ps aux'": {true, false}, "ls": {true, false}, "cat x": {true, false},
	} {
		auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
		if plan := auth.EvaluateShell(command); (plan.Decision == agent.DecisionAllow) != want.runs {
			t.Errorf("%q = %v (%s), want it to run unasked: %v", command, plan.Decision, plan.Reason, want.runs)
		}
		if got := agent.ViewsProcesses(command); got != want.views {
			t.Errorf("%q only views processes: %v, want %v", command, got, want.views)
		}
	}
}

// The source of a package is read without a question while go.mod and go.work stay in the
// workspace.
func TestGoDocPrintsNoSourceFromOutside(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		files map[string]string
		runs  bool
	}{
		"nothing":               {nil, true},
		"modules of others":     {map[string]string{"repo/go.mod": "module x.test/a // from ../b\n\nrequire y.test/b v1.0.0\n\nreplace y.test/b => z.test/b v1.0.1\n"}, true},
		"a directory inside":    {map[string]string{"repo/go.mod": "module a\n\nreplace y.test/b => ./b\n", "repo/b/go.mod": "module y.test/b\n"}, true},
		"a directory outside":   {map[string]string{"repo/go.mod": "module a\n\nreplace y.test/b => ../b\n"}, false},
		"in a block":            {map[string]string{"repo/go.mod": "module a\n\nreplace (\n\ty.test/b v1.0.0 => /srv/b\n)\n"}, false},
		"a workspace of Go":     {map[string]string{"repo/go.work": "go 1.27\n\nuse (\n\t.\n\t\"../b\"\n)\n"}, false},
		"above the worktree":    {map[string]string{"go.work": "go 1.27\n\nuse ./repo\nuse ./b\n"}, false},
		"in quotes":             {map[string]string{"repo/go.mod": "module a\n\nreplace y.test/b => \"\\x2e\\x2e/b\"\n"}, false},
		"with two slashes":      {map[string]string{"repo/go.mod": "module a\n\nreplace y.test/b => .//../b\n"}, false},
		"above, but only of it": {map[string]string{"go.work": "go 1.27\n\nuse ./repo\n"}, true},
	} {
		for _, mode := range []string{"default", "auto"} {
			auth, worktree, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: mode}, true)
			files := map[string]string{"repo/sub/go.mod": "module sub\n\nreplace y.test/b => ../../b\n", "repo/pkg/a.go": "package pkg\n", "b/b.go": "package b\n"}
			maps.Copy(files, tc.files)
			for file, text := range files {
				file = filepath.Join(filepath.Dir(worktree), file)
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(filepath.Join(filepath.Dir(worktree), "b"), filepath.Join(worktree, "out")); err != nil {
				t.Fatal(err)
			}
			commands := map[string]bool{"go doc -src y.test/b.F": tc.runs, "go doc -u --src y.test/b F": tc.runs, "go doc y.test/b.F": true, "go doc -C sub -src y.test/b F": false, "go -C sub doc -src y.test/b F": false, "GOWORK=$PWD/my.work go doc -src y.test/b.F": false, "export GOWORK=$PWD/my.work; go doc -src y.test/b.F": false, "cp x go.mod; go doc -src y.test/b.F": false,
				"sh -c 'cp x go.mod; go doc -src y.test/b F'": false, "cp -r alt/. . && go doc -src y.test/b F": false, "go doc fmt; cp x go.mod; go doc -src y.test/b F": false, "go run ./gen && go doc -src y.test/b F": false, "sed -i s/a/b/ go.mod; go doc -src y.test/b F": false,
				"cat go.mod; go doc -src fmt Println": tc.runs, "find . -name '*.go' | head; go doc -src fmt Println": tc.runs, "sed -n 1,20p x; go doc -src fmt Println": tc.runs, "which go; go doc -src fmt Println": tc.runs, "git diff go.mod; go doc -src fmt Println": tc.runs, "go doc -src a/out F": false, "go doc -src a/out.F": false}
			if mode == "auto" { // the other mode asks about them anyway
				maps.Copy(commands, map[string]bool{"GOOS=linux go doc -src syscall Kill": tc.runs, "go doc -C pkg -src . G": tc.runs, "go -C pkg doc -src fmt Println": tc.runs})
			}
			for cmd, runs := range commands {
				if plan := auth.EvaluateShell(cmd); (plan.Decision == agent.DecisionAllow) != runs {
					t.Errorf("%s, %s mode: %q = %v (%s), want it to run unasked: %v", name, mode, cmd, plan.Decision, plan.Reason, runs)
				}
			}
		}
	}
}
