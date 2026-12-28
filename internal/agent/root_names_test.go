package agent_test

import (
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

func TestNamesInRoot(t *testing.T) {
	t.Parallel()
	for cmd, want := range map[string][2][]string{
		"mkdir -p out .work && ffmpeg -i a.mp4 out/b.mp4":    {{"out", ".work"}, nil},
		"mkdir -p src/{a,b} 'my dir'/x $X/y":                 {{"src", "src", "my dir"}, nil},
		"cat > run.py <<'EOF'\nprint('> no.txt')\nEOF":       {nil, {"run.py"}},
		"set -e; for i in 1 2; do echo $i; done >> log.txt":  {nil, {"log.txt"}},
		"cd /w/app && mkdir -p out && ls 2> err.txt | wc -l": {{"out"}, {"err.txt"}},
		"echo x > /w/app/a.txt; { echo y; } &> \"b.txt\"":    {nil, {"a.txt", "b.txt"}},
		"echo x > out/a.txt":                                 {}, // the directory is there, or this fails
		"mkdir out":                                          {}, // which fails for one that is there
		"mkdir -p ../out /w/other . -m":                      {},
		"mkdir -p .git/hooks; echo x > .GIT":                 {},
		"echo x > $OUT; echo x > ~/a; mkdir -p $D *.x":       {},
		"cd sub && mkdir -p out; echo x > a.txt":             {},
		"eval \"$X\"; mkdir -p out":                          {},
		"if [ ! -e a.txt ]; then echo x > a.txt; fi":         {},
		"[ -d out ] || mkdir -p out; echo x > a.txt":         {},
		// What is there too early changes what a command does.
		"[ ! -f data.json ] && curl -s u > data.json":            {},
		"[ -f .env ] || cp .env.example .env; echo A=1 >> .env":  {},
		"go vet ./... && cat > util.go <<EOF\npackage x\nEOF":    {},
		"test -d dist && exit 0; mkdir -p dist && npm run build": {},
		"cat *.md > all.md":                                        {},
		"echo \"$(ls)\" > list.txt":                                {},
		"echo $(ls) x; echo y > a.txt":                             {},
		"set -C; echo x > a.txt":                                   {},
		"umask 077; echo x > key.pem":                              {},
		"python3 -m http.server > web.log & curl -s u > page.html": {nil, {"web.log"}},
		// Or it is left behind when the command does not come to it.
		"test -f go.mod && echo yes > flag.txt; echo done": {},
		"cat missing.txt && echo x > a.txt":                {},
		"sort < missing.txt > a.txt":                       {},
		"f() { echo x; } > a.txt":                          {},
		"echo x > nodir/a.txt && echo ok > flag.txt":       {},
		"echo x > nodir/a.txt > b.txt":                     {},
		"cat < missing.txt && echo ok > flag.txt":          {},
		"echo \"${API_KEY:?set it}\" > key.txt":            {},
		": \"${API_KEY:?}\"; echo x > key.txt":             {},
		"set -eu; echo \"$API_KEY\" > key.txt":             {},
		"printf '%d\\n' abc && echo ok > flag.txt":         {},
		"pwd -Z && echo ok > flag.txt":                     {},
		"cat *.md | sed s/a/b/ > all.md":                   {},
		"mkdir -p \"$OUT\" && echo ok > flag.txt":          {},
		"mkdir -p /dev/null/x && echo ok > flag.txt":       {},
		"echo $((total/count)) > avg.txt":                  {},
		"echo \"${name^^}\" > up.txt":                      {},
		"for f in *.md; do echo $f; done | sort > all.md":  {},
		// These stand in no way.
		"mkdir -p cmd/app && cat > cmd/app/main.go <<'E'\nx\nE\ncat > go.mod <<'E'\ny\nE":  {{"cmd"}, {"go.mod"}},
		"mkdir -p src/pkg && echo x > src/pkg/a.go && echo x > src/b.go && echo y > a.txt": {{"src"}, {"a.txt"}},
		"mkdir -p \"$TMPDIR/try\" && echo x > a.txt":                                       {nil, {"a.txt"}},
		"export CGO_ENABLED=0; mkdir -p bin && go build -o bin/app":                        {{"bin"}, nil},
		"mkdir -p out && echo x > out/a.txt && ls > /dev/null; echo y > b.txt":             {{"out"}, nil},
		"mkdir -p out && echo x > out/a.txt && echo y > b.txt":                             {{"out"}, {"b.txt"}},
		"echo $A > /dev/null 2>&1; echo \"$KEY\" > key.txt":                                {nil, {"key.txt"}},
		// A mode is for what mkdir makes itself.
		"mkdir -p -m 700 .secrets": {},
		"mkdir -pm 700 .secrets":   {},
		"cd /w/app && set -e && mkdir -p out && cat > a.py <<'EOF'\nx = '$(ls) *'\nEOF\npython3 a.py > a.log": {{"out"}, {"a.py", "a.log"}},
		"mkdir -p out || cd /; echo x > a.txt":       {{"out"}, nil},
		"grep x a | sort -u > b.txt; echo x > c.txt": {nil, {"b.txt"}},
		"(cd sub && echo x > a.txt)":                 {},
		"echo 'unterminated":                         {},
	} {
		dirs, files := agent.NamesInRoot(cmd, "/w/app")
		if !slices.Equal(dirs, want[0]) || !slices.Equal(files, want[1]) {
			t.Errorf("%s\n names %q and %q, want %q and %q", cmd, dirs, files, want[0], want[1])
		}
	}
}
