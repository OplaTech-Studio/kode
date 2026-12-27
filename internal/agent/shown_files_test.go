package agent_test

import (
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

func TestShownFiles(t *testing.T) {
	for command, want := range map[string][]string{
		`sed -n '10,40p' a.go`:                         {"10,40p", "a.go"},
		`cat "my file.go" b.go`:                        {"b.go", "my file.go"},
		`cat -n a.go | sed -n '10,40p'`:                {"10,40p", "a.go"},
		`cd internal/ui && head -50 a.go; go test ./x`: {"-50", "a.go", "internal/ui/-50", "internal/ui/a.go"},
		`cd /work && cat /etc/hosts`:                   {"/etc/hosts"},
		`grep -n func a.go 2>/dev/null || echo none`:   {"-n", "a.go", "func"},
		`grep -c func a.go`:                            nil,
		`rg -l func a.go`:                              nil,
		`cat a.go | wc -l`:                             nil,
		`cat a.go > b.go`:                              nil,
		`cat a.go &> b.go`:                             nil,
		`sed -i '' 's/a/b/' a.go`:                      nil,
		`gofmt -w a.go && go vet a.go`:                 nil,
		`for f in *.go; do cat "$f"; done`:             nil,
		`cat 'a.go`:                                    nil,
	} {
		got := slices.DeleteFunc(agent.ShownFiles(command), func(name string) bool { return !slices.Contains(want, name) })
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", command, agent.ShownFiles(command), want)
		}
		if want == nil && len(agent.ShownFiles(command)) > 0 {
			t.Errorf("%s: %q, want none", command, agent.ShownFiles(command))
		}
	}
}
