package agent_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// Looking around needs no question in any mode: it stays in the workspace, and
// the sandbox holds it as any other command.
func TestReadingCommandsRunWithoutAQuestion(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "default"}, true)
	for name, text := range map[string]string{"b.txt": "b", "main.go": "package main", "sub/c.go": "package sub", "o/secret.txt": "x"} {
		p := filepath.Join(f.worktree, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runShellCases(t, f, allow(
		`grep -rn "mul" --include="*.go" . | head -50`, `grep -rn 'a.*b' sub`, `grep -E "^func (a|b)$" main.go`, `grep -c "" a.txt`, `grep -ne /etc a.txt`,
		`grep -n "foo\|bar" *.go`, `grep "say \"hi\"" a.txt`, `ls *.go`, "ls sub/*.go", "wc -l *.txt", "cat ?.txt",
		`rg -n "a|b" -g '*.go'`, "rg --files", "rg -tgo func", `find . -name "*.go" -not -path './sub/*' -type f`, `find sub \( -name '*.go' -o -name '*.md' \) -mtime -7`, "find . -size +10k",
		"sort a.txt | uniq -c | sort -rn", "cut -d: -f1 a.txt", "cat a.txt | tr a-z A-Z", "nl -ba a.txt", "jq '.a[] | .b' a.txt", "diff -u a.txt b.txt", "cmp a.txt b.txt",
		"sed -n '1,20p' main.go", "sed -n 5p main.go", "sed -n '/^func a/,/^}/p' main.go", "sed 's/a/b/g' a.txt", "sed -n -e 1p -e '$p' a.txt", `sed -n '/[a-z]\/x/p;3q' a.txt`,
		`echo "hi there"`, "echo ---; ls", `printf '%s\n' hi`, "test -f a.txt && echo yes", "[ -d sub ] && ls sub", "[ ! -f a.txt ]", "du -sh .", "stat a.txt", "file a.txt", "tree -L 2", "id", "date +%s",
		"basename sub/c.go .go", "dirname /etc/x", "realpath .", "readlink -f a.txt", "node --version", "python3 --version", "go list ./...", "go list -m -json all", "go doc -all fmt.Println",
		"top -l 1 -o mem -n 12 -stats pid,command,cpu,mem,power 2>&1 | head -40", "top -b -n1 | head", "pmset -g batt; pmset -g assertions 2>/dev/null | head -30", "ps aux", "ps -ef", "ps -eLf", "ps -axo pid,etime,command -r", "ps auxww | grep -i node | grep -v grep",
		"ps -eo pid,ppid,%mem,etime,comm --sort=-%mem | head", "ps -Ao pid,%cpu,rss,comm -m", "ps -o etime= -p 12", "pgrep -fl gopls", "lsof -nP -iTCP -sTCP:LISTEN", "lsof -ti:3000", "lsof -i :8080", "df -h /", "free -m", "vm_stat | head -8; sysctl vm.swapusage",
		"sysctl -n hw.memsize", "uptime", "sw_vers", "nproc", "sw_vers --productVersion",
		`ps -Ao rss,comm | awk '/Brave|gopls/{s+=$1} END{printf "%.1f GB\n", s/1024/1024}'`, `awk -F: '$3 > 80 && NR>1 {print $1, $NF}' a.txt`, `awk 'NR==2' a.txt b.txt`, `awk '{print "a > b | c"}' a.txt`,
		"git grep -n x", "git blame -L 1,5 a.txt", "git remote -v", "git tag -l", "git describe --tags --always", "git ls-tree -r HEAD --name-only",
	))
	runShellCases(t, f, ask(
		// They write.
		"sort -o a.txt b.txt", "sort --outp=a.txt b.txt", "sort -T sub a.txt", "uniq a.txt b.txt", "uniq *.txt", "sed -n 'w out' a.txt", "sed 's/a/b/w out' a.txt", "sed -i s/a/b/ a.txt", "sed -n '1,3p;w out' a.txt",
		"tree -o out", "file -C -m a.txt", "find . -fprint out", "git tag v1", "git remote add x y", `printf -v x hi`, "echo hi > a.txt", "date 0101",
		"sed s/a/b/ a.txt -i", "sed s/a/b/ a.txt --in-place", "sed -n 1p a.txt -e 'w out'",
		"go list -mod=mod ./...",
		// They start a program.
		"rg --pre ./x.sh a", "rg --hostname-bin=./x a", "sort --compress-program=./x a.txt", "sort --comp ./x a.txt", "find . -exec id +", "diff -l a.txt b.txt", "git grep -Oless x", "sed '1e id' a.txt", "sed -n 1p a.txt -e '1e id'", "go list -toolexec=x ./...", "go vet ./...",
		"yarn --version", "cargo --version", "node --version x",
		"awk 'BEGIN{system(1)}' a.txt",
		"pmset sleepnow", "pmset -a sleep 0", "sysctl -w vm.x=1", "sysctl vm.x=1", "hostname box", "ps aux | awk '{print > \"out\"}'", `awk '{print $1 >> "out"}' a.txt`, `awk '{print | "sh"}' a.txt`, "awk '{print $1,\n$2 > \"out\"}' a.txt", "gawk -i inplace '{print}' a.txt",
		"top", "lsof -r 1 -i",
		// They show the keys of other programs, or files anywhere.
		"ps auxe", "ps -auxe", "ps -eaux", "ps -ef -u x", "ps -ef e", "ps -eO up", "ps eww 12", "ps -E", "ps axo pid,environ", "ps -o pid,environ", "COMMAND_MODE=legacy ps -e", "lsof", "lsof -D b -i", "awk 'BEGIN{print ENVIRON[\"KEY\"]}'", `awk 'BEGIN{while((getline l < "/etc/x")>0) n++}'`, "awk '1' o/secret.txt", "awk -f a.txt b.txt", `awk 'BEGIN{ARGV[1]="/etc/x";ARGC=2} 1'`,
		// They read elsewhere.
		"grep x o/secret.txt", "grep -rn x ~", "grep -f a.txt b.txt", "grep -R x .", "grep -e x o/secret.txt", "grep --regexp=x o/secret.txt", "rg x {wt}/o", "rg --files {wt}/o", `jq -n 'import "s" as $s {search: "/etc"}; $s'`, `jq 'include "s" {search:"/etc"}; .' a.txt`, "diff sub .", "cd sub; diff ../o ../sub", "rg -L x", "find {wt}/o", "find -L .", "find . -newer a.txt",
		"find . -files0-from a.txt", "sort --files0-from=a.txt", "diff a.txt o/secret.txt", "diff -r sub linkdir-target", "jq . o/secret.txt", "jq -f a.txt b.txt", "sed -n p o/secret.txt", "sed -n 'r x' a.txt", "test -f ~/.ssh/id_rsa",
		"wc -l ../*", "cat */../secret.txt", "cat s?b/..", "git diff -U {wt}/o/secret.txt a.txt", "git diff --unified {wt}/o/secret.txt a.txt", "ls -LR .", "jq -n env", "jq -n '$ENV'", "cat o/*.txt", "git blame o/secret.txt", "git grep x -- {wt}/o",
		// kode cannot tell what they are.
		"grep $x a.txt", `grep "$x" a.txt`, `grep "a${b}" a.txt`, "grep \"`id`\" a.txt", `grep "a$b" a.txt`, "cat a.txt | xargs rm", "cat {a,b}.txt", "ls **/*.go", "cat ~+/a.txt", "ls *(e:id:)", "$x a.txt", "l* a.txt", "./grep x a.txt",
	))
	t.Run("a file that is named like an option", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(f.worktree, "--files0-from=a.md"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		runShellCases(t, f, ask("wc -l *.md", "wc -l *"))
	})
	t.Run("a link that leads out", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(f.worktree, "o", "secret.txt"), filepath.Join(f.worktree, "way.out")); err != nil {
			t.Fatal(err)
		}
		runShellCases(t, f, ask("cat *.out", "cat way.out", "grep x *.out"))
	})
}
