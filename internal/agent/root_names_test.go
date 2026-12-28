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
		"[ -d out ] || mkdir -p out; echo x > a.txt":         {nil, {"a.txt"}},
		"mkdir -p out || cd /; echo x > a.txt":               {{"out"}, nil},
		"(cd sub && echo x > a.txt)":                         {},
		"echo 'unterminated":                                 {},
	} {
		dirs, files := agent.NamesInRoot(cmd, "/w/app")
		if !slices.Equal(dirs, want[0]) || !slices.Equal(files, want[1]) {
			t.Errorf("%s\n names %q and %q, want %q and %q", cmd, dirs, files, want[0], want[1])
		}
	}
}
