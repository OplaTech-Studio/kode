package agent_test

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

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
