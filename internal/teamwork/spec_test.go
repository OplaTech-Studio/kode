package teamwork

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

func TestSpecTemplateIsFilledInAndReadBack(t *testing.T) {
	t.Parallel()
	template := SpecTemplate("Build a \"shop\":\nfast")
	_, err := ParseSpec(template)
	if err == nil {
		t.Fatal("a template nobody has filled in is a good specification")
	}
	has(t, "problems", err.Error(), "text of the template is left, replace it: <repository and branch", "<what a reviewer has to look at", "<What a reader who knows nothing")

	filled := regexp.MustCompile(`<[^>]+>`).ReplaceAllString(template, "x < y")
	spec, err := ParseSpec(filled)
	if err != nil {
		t.Fatalf("the filled in template: %v", err)
	}
	if spec.Goal != `Build a "shop": fast` || len(spec.Requirements) != 2 || spec.Budget.Minutes != 180 || spec.Integrity != IntegrityDevelopment || spec.Text != filled {
		t.Errorf("spec = %+v", spec)
	}
}

func TestSpecDefaults(t *testing.T) {
	t.Parallel()
	spec := mustSpec(t, "---\ngoal: g\nworkspace: w\nin_scope: [a]\nrequirements: [{id: R1, text: t, check: c}]\nbudget: {usd: 1, tokens: 1000, minutes: 1}\n---\n")
	if spec.MaxParallel != 3 || spec.MaxRepairRounds != 2 || spec.Integrity != IntegrityDevelopment || spec.AllowNetwork || spec.AllowDependencies {
		t.Errorf("defaults: %+v", spec)
	}
	st := &state{SpecVersion: 1, specs: map[int]Spec{1: *spec}}
	if err := st.access("go.mod").MayWrite("go.mod"); err == nil {
		t.Error("dependencies may change although the specification does not say so")
	}
}

func TestSpecProblems(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		old  string // replaced in testSpec
		new  string
		want []string
	}{
		{"unknown field", "goal: Build a shop", "goal: Build a shop\ncolour: red", []string{"line 3: field colour not found"}},
		{"wrong type", "max_parallel: 2", "max_parallel: many", []string{"line 11: cannot unmarshal !!str `many` into int"}},
		{"no YAML", "goal: Build a shop", "goal: Build: a shop", []string{"not valid YAML", "needs quotes"}},
		{"no fence", "---\ngoal", "goal", []string{"must start with YAML between two --- lines"}},
		{"a requirement nobody can verify", ", command: check cart", "", []string{"requirement R1 cannot be verified"}},
		{"the same requirement twice", "{id: R2", "{id: r1", []string{"the requirement id r1 is used twice"}},
		{"forbidden path outside", "[solutions]", "[../x, a//b]", []string{`forbidden path "../x" must be a plain path`}},
		{"too much at once", "max_parallel: 2", "max_parallel: 9", []string{"max_parallel must be 1 to 5"}},
		{"no end to the cost", "usd: 100", "usd: .inf", []string{"budget.usd must be 0.01 to 100000"}},
		{"a cost that is no number", "usd: 100", "usd: .nan", []string{"budget.usd must be 0.01 to 100000"}},
		{"more tokens than can be added up", "tokens: 1000000", "tokens: 9223372036854775807", []string{"budget.tokens must be 1000 to 1000000000000"}},
		{"minutes that overflow", "minutes: 600", "minutes: 9223372036854775807", []string{"budget.minutes must be 1 to 86400"}},
		{"benchmark with network", "max_parallel: 2", "integrity: benchmark\nallow_network: true\nallow_dependencies: true",
			[]string{"does not go with allow_network", "does not go with allow_dependencies"}},
		{"everything at once", testSpec[4:strings.Index(testSpec, "\n---\n\n")], "integrity: strict\nmax_repair_rounds: 99",
			[]string{"goal is missing", "workspace is missing", "in_scope is empty", "requirements is empty", "integrity is \"strict\"",
				"max_repair_rounds must be 0 to 10", "budget.usd", "budget.tokens", "budget.minutes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := strings.Replace(testSpec, tc.old, tc.new, 1)
			if text == testSpec {
				t.Fatal("nothing was replaced")
			}
			_, err := ParseSpec(text)
			if err == nil {
				t.Fatal("no problem was found")
			}
			has(t, "problems", err.Error(), tc.want...)
		})
	}
}

// What the user reads and approves has to be all that is there.
func TestHiddenCharactersAreRefusedWithTheirField(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, old, new, want string }{
		{"escape in a command", "command: check cart", `command: "check cart\e[8m; rm -r x"`, "the command of requirement R1 holds the character U+001B"},
		{"carriage return in a command", "command: check cart", `command: "rm -r x\rcheck cart"`, "the command of requirement R1 holds the character U+000D"},
		{"NUL in a command", "command: check cart", `command: "check cart\0"`, "the command of requirement R1 holds the character U+0000"},
		{"bidi override in a command", "command: check cart", "command: check \u202ecart", "the command of requirement R1 holds the character U+202E"},
		{"an invisible space in a command", "command: check cart", "command: check\u200bcart", "the command of requirement R1 holds the character U+200B"},
		{"goal", "goal: Build a shop", `goal: "Build a shop\e[2J"`, "goal holds the character U+001B"},
		{"workspace", "on branch main", "on \u2066branch main", "workspace holds the character U+2066"},
		{"scope", "out_of_scope: [payment]", `out_of_scope: ["pay\rment"]`, "out_of_scope holds the character U+000D"},
		{"text", "text: The cart adds up", `text: "The cart\b adds up"`, "the text of requirement R1 holds the character U+0008"},
		{"check", "check: names say what", `check: "names\e say what`, "the check of requirement R3 holds the character U+001B"},
		{"forbidden path", "[solutions]", `["solutions\u202e"]`, "forbidden_paths holds the character U+202E"},
		{"stop condition", "[the budget is half used]", `["the \x07budget"]`, "stop_conditions holds the character U+0007"},
		{"the text below", "A shop.", "A shop.\u202e", "line 18 holds the character U+202E"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := strings.Replace(testSpec, tc.old, tc.new, 1)
			if strings.Contains(tc.new, `"names`) {
				text = strings.Replace(text, "things are}", `things are"}`, 1)
			}
			_, err := ParseSpec(text)
			if err == nil {
				t.Fatal("nobody noticed it")
			}
			has(t, "problems", err.Error(), tc.want)
			hasNot(t, "problems", err.Error(), "\x1b", "\u202e", "\r")
		})
	}
	mustSpec(t, strings.Replace(testSpec, "A shop.", "Một cửa hàng.\tمتجر", 1)) // other scripts are not hidden
}

func TestTooSmall(t *testing.T) {
	t.Parallel()
	three := mustSpec(t, testSpec)
	one, two, quick := *three, *three, *three
	one.Requirements, one.InScope = one.Requirements[:1], one.InScope[:1]
	two.Requirements = two.Requirements[:2]
	quick.Budget.Minutes = 10
	for _, tc := range []struct {
		name            string
		spec            Spec
		reason, instead string
	}{
		{"big enough", *three, "", ""},
		{"one thing", one, "one piece of work", "an ordinary session"},
		{"two parts", two, "only 2 requirements", "/swarm"},
		{"no time", quick, "10 minutes", "an ordinary session"},
	} {
		reason, instead := tc.spec.TooSmall()
		if !strings.Contains(reason, tc.reason) || !strings.Contains(instead, tc.instead) || (reason == "") != (tc.reason == "") {
			t.Errorf("%s: %q, %q", tc.name, reason, instead)
		}
	}
}

func TestPathPatterns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pattern, file string
		want          bool
	}{
		{"a", "a", true}, {"a", "a/b/c.go", true}, {"a", "ab", false}, {"a/b.go", "a/b.go", true}, {".", "x/y", true},
		{"a/*.go", "a/b.go", true}, {"a/*.go", "a/b/c.go", false}, {"a/*", "a/b/c.go", true}, {"**/x_*.go", "a/b/x_1.go", true},
		{"**/go.mod", "go.mod", true}, {"a", "A/b", false},
	} {
		if got := textutil.CoversPath(tc.pattern, tc.file); got != tc.want {
			t.Errorf("CoversPath(%q, %q) = %v", tc.pattern, tc.file, got)
		}
	}
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"a", "a/b", true}, {"a", "b", false}, {"a/b", "a/c", false}, {"A/x", "a", true}, {".", "z", true},
		{"a/*.go", "a/*.md", false}, {"a/*.go", "a/x.go", true}, {"a/*.go", "a/x.md", false}, {"a/x*", "a/y*", false},
		{"a/x*", "a/*_test.go", true}, {"**/x.go", "a/b", true}, {"a/**/x.go", "b", false},
	} {
		if overlap(tc.a, tc.b) != tc.want || overlap(tc.b, tc.a) != tc.want {
			t.Errorf("overlap(%q, %q) is not %v both ways", tc.a, tc.b, tc.want)
		}
	}
	access := Access{Owned: []string{"src"}, Forbidden: []string{"src/solutions", "**/hidden_*"}, Frozen: dependencyFiles}
	for file, want := range map[string]string{
		"src/a.go": "", "lib/a.go": "outside of the owned paths (src)", "src/Solutions/a.go": "forbidden path", "src/x/hidden_test.go": "forbidden path",
		"src/web/package.json": "declares dependencies", "../src/a.go": "plain path", "src/.git/config": "git's own data", "": "is empty",
	} {
		err := access.MayWrite(file)
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("MayWrite(%q) = %v, want %q", file, err, want)
		}
	}
}

func TestOnlyTheCommandsOfTheSpecificationAreApproved(t *testing.T) {
	t.Parallel()
	spec, err := ParseSpec(testSpec)
	if err != nil {
		t.Fatal(err)
	}
	for command, want := range map[string]Check{
		"check cart":          {Command: "check cart", Approved: true},
		"check cart; rm -r x": {Command: "check cart; rm -r x"},
	} {
		if got := spec.check(command); got.Command != want.Command || got.Approved != want.Approved || !slices.Equal(got.Forbidden, spec.ForbiddenPaths) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
}
