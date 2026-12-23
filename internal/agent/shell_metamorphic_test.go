package agent_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// deniedCall is a call a deny rule blocks, with other spellings of its options.
type deniedCall struct {
	rule     string
	words    []string
	synonyms []string
}

var deniedCalls = []deniedCall{
	{"rm -rf", []string{"rm", "-rf", "build"}, []string{"rm -Rf build", "rm -r --force build", "rm --recursive --force build", "rm --rec --fo build", "rm build -fR"}},
	{"git push", []string{"git", "push", "origin", "main"}, []string{"git --no-pager push", "git -C . push", "git -c a=b push"}},
	{"git push --force", []string{"git", "push", "--force", "origin"}, []string{"git push -f origin", "git push --forc origin", "git push origin -f"}},
	{"git reset --hard", []string{"git", "reset", "--hard"}, []string{"git reset --har"}},
	{"git clean -fd", []string{"git", "clean", "-fd"}, []string{"git clean --force -d"}},
	{"chmod -R 777", []string{"chmod", "-R", "777", "a.txt"}, []string{"chmod --recursive 777 a.txt"}},
	{"docker rm -f", []string{"docker", "rm", "-f", "x"}, []string{"docker rm --force x"}},
}

// spellings returns other commands that make zsh, or a program that runs
// commands, make the same call.
func (c deniedCall) spellings() []string {
	base := strings.Join(c.words, " ")
	name, rest := c.words[0], strings.Join(c.words[1:], " ")
	out := slices.Concat(c.synonyms, []string{
		"=" + base,
		"''=" + base,
		"command =" + base,
		"/usr/bin/" + base,
		"cd linkdir-target && " + base,
		"cd linkdir-target; cd linkdir-target; " + base,
		`\` + base,
		fmt.Sprintf(`$'\x%02x'%s %s`, name[0], name[1:], rest),
		name[:1] + "[" + name[1:2] + "]" + name[2:] + " " + rest,
		"x=" + name + "; $x " + rest,
		"x=" + name + "; env $x " + rest,
		"x=" + name + "; timeout 5 $x " + rest,
		"sh -c '" + base + "'",
		"sh $E -c '" + base + "'",
		"=sh -c '" + base + "'",
		"eval '" + base + "'",
		"trap '" + base + "' EXIT",
		"emulate zsh -c '" + base + "'",
		"alias x='" + base + "'\nx",
		"f() { " + name + " $@; }; f " + rest,
		"zsh <<'EOF'\n" + base + "\nEOF",
		"echo $(" + base + ")",
		`awk 'BEGIN{system("` + base + `")}'`,
		`awk 'BEGIN{print "" | "` + base + `"}'`,
		`gawk -v n=1 'BEGIN{"` + base + `" |& getline}'`,
		`x='BEGIN{system("` + base + `")}'; awk "$x"`,
		"awk -f script.awk a.txt",
		"sed '1e " + base + "' a.txt",
		"x='1e " + base + `'; sed "$x" a.txt`,
	})
	for i := 1; i <= len(c.words); i++ {
		out = append(out,
			strings.Join(slices.Insert(slices.Clone(c.words), i, "$E"), " "),
			strings.Join(slices.Insert(slices.Clone(c.words), i, "$(true)"), " "))
	}
	for i := 1; i < len(c.words); i++ {
		with := func(word string) string {
			words := slices.Clone(c.words)
			words[i] = word
			return strings.Join(words, " ")
		}
		set := "x=" + c.words[i] + "; "
		out = append(out, set+with("$x"), set+with("$=x"), with(c.words[i]+"$E"))
	}
	return out
}

// However a denied call is spelled, it never runs unasked, in any mode and
// with an allow rule for the same program.
func TestShellDeniedCallsAreNeverAllowedInAnotherSpelling(t *testing.T) {
	t.Parallel()
	for _, mode := range shellModes {
		for _, c := range deniedCalls {
			f := newFixture(t, config.PermissionsConfig{
				DefaultMode: mode, DenyCommands: []string{c.rule}, AllowCommands: []string{"rm", "git", "chmod", "docker"},
			}, true)
			base := strings.Join(c.words, " ")
			if plan := f.auth.EvaluateShell(base); plan.Decision != agent.DecisionDeny {
				t.Fatalf("%s: precondition: %q = %v", mode, base, plan.Decision)
			}
			for _, cmd := range c.spellings() {
				if f.auth.EvaluateShell(cmd).Decision == agent.DecisionAllow {
					t.Errorf("%s, deny %q: %q is allowed", mode, c.rule, cmd)
				}
			}
		}
	}
}

// The policy must not pass the test above by asking about every script.
func TestShellAwkThatRunsNoCommandStaysUnasked(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"rm -rf"}}, true)
	runShellCases(t, f, allow(
		"awk '{print $1}' a.txt",
		"awk -F'|' '{print $2}' a.txt",
		"awk -F '|' '{print $2}' a.txt",
		"awk -v OFS='|' '{print $1,$2}' a.txt",
		"awk '$1 == \"a\" || $2 == \"b\"' a.txt",
		`for f in *.txt; do awk '{print $1}' "$f"; done`,
	))
}
