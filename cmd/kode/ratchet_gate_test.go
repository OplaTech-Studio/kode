package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// Ratchet: the debt lists and budgets are files in the repository, so a change
// could raise its own limit and pass the gate that reads it. `make ratchet`
// compares them with the merge base: debt only shrinks, a raised budget states
// a new reason, linters stay on, and a new linter exclusion needs an allow
// entry.

const (
	ratchetSubcommand  = "ratchet"
	gatePackageDir     = "cmd/kode"
	deadcodeDebtPath   = "testdata/deadcode_baseline.txt"
	golangciConfigPath = ".golangci.yml"
	ruleLintExclusion  = "lint-exclusion"
)

func init() { testSubcommands[ratchetSubcommand] = runRatchet }

// ratchetState is every file that can loosen a gate, read from one tree.
type ratchetState struct {
	quality  qualityBaseline
	deadcode string
	budgets  resourceBudgets
	lint     lintConfig
}

type lintConfig struct {
	Linters struct {
		Enable     []string `yaml:"enable"`
		Disable    []string `yaml:"disable"`
		Exclusions struct {
			Paths   []string         `yaml:"paths"`
			Presets []string         `yaml:"presets"`
			Rules   []map[string]any `yaml:"rules"`
		} `yaml:"exclusions"`
	} `yaml:"linters"`
}

func readRatchetState(root string) (ratchetState, error) {
	var s ratchetState
	var err error
	if s.quality, err = parseQualityBaseline(filepath.Join(root, gatePackageDir, qualityBaselinePath)); err != nil {
		return s, err
	}
	if s.budgets, err = readResourceBudgets(filepath.Join(root, gatePackageDir, resourceBudgetsPath)); err != nil {
		return s, err
	}
	raw, err := os.ReadFile(filepath.Join(root, gatePackageDir, deadcodeDebtPath))
	if err != nil {
		return s, err
	}
	s.deadcode = string(raw)
	if raw, err = os.ReadFile(filepath.Join(root, golangciConfigPath)); err != nil {
		return s, err
	}
	if err := yaml.Unmarshal(raw, &s.lint); err != nil {
		return s, fmt.Errorf("parse %s: %w", golangciConfigPath, err)
	}
	return s, nil
}

// exclusionKeys names each linter exclusion rule by its content, so moving or
// re-indenting one is not a change.
func (c lintConfig) exclusionKeys() []string {
	keys := make([]string, 0, len(c.Linters.Exclusions.Rules))
	for _, r := range c.Linters.Exclusions.Rules {
		raw, err := json.Marshal(r) // sorts map keys
		if err != nil {
			raw = fmt.Append(nil, r)
		}
		keys = append(keys, string(raw))
	}
	return keys
}

func deadcodeDebt(text string) []string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[0] == "debt" {
			out = append(out, f[1]+" "+f[2])
		}
	}
	return out
}

// added returns the elements of head that base does not have.
func added(base, head []string) []string {
	var out []string
	for _, h := range head {
		if !slices.Contains(base, h) {
			out = append(out, h)
		}
	}
	return out
}

// judgeRatchet returns every way head is looser than base.
func judgeRatchet(base, head ratchetState) []string {
	out := slices.Concat(judgeDebtRatchet(base.quality.Debt, head.quality.Debt), judgeBudgetRatchet(base.budgets, head.budgets))
	for _, d := range added(deadcodeDebt(base.deadcode), deadcodeDebt(head.deadcode)) {
		out = append(out, "[deadcode] "+d+" was added as debt: delete the function")
	}
	return append(out, judgeLintRatchet(base.lint, head.lint, head.quality.Allow)...)
}

func judgeDebtRatchet(base, head []qualityEntry) []string {
	debt := map[[2]string]int{}
	for _, e := range base {
		debt[[2]string{e.Rule, e.Key}] = e.Value
	}
	var out []string
	for _, e := range head {
		was, ok := debt[[2]string{e.Rule, e.Key}]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("[%s] %s was added to the debt list: fix it, or give it an allow entry with an architectural reason", e.Rule, e.Key))
		case e.Value > was:
			out = append(out, fmt.Sprintf("[%s] %s was raised from %d to %d in the debt list: debt may only shrink", e.Rule, e.Key, was, e.Value))
		}
	}
	return out
}

func judgeBudgetRatchet(base, head resourceBudgets) []string {
	var out []string
	for _, h := range head.Prompt {
		for _, b := range base.Prompt {
			if h.Mode == b.Mode && h.Reason == b.Reason &&
				(h.SystemBytes > b.SystemBytes || h.ToolSchemaBytes > b.ToolSchemaBytes || h.Tools > b.Tools) {
				out = append(out, fmt.Sprintf("[prompt-budget] %s was raised with the old reason: say why the prompt has to grow", h.Mode))
			}
		}
	}
	for _, h := range head.Binary {
		for _, b := range base.Binary {
			if h.Platform == b.Platform && h.Reason == b.Reason &&
				(h.StrippedBytes > b.StrippedBytes || h.MaxDriftPercent > b.MaxDriftPercent) {
				out = append(out, fmt.Sprintf("[binary-budget] %s was raised with the old reason: say why the binary has to grow", h.Platform))
			}
		}
	}
	return out
}

func judgeLintRatchet(base, head lintConfig, allow []qualityEntry) []string {
	var out []string
	bl, hl := base.Linters, head.Linters
	for _, l := range added(hl.Enable, bl.Enable) {
		out = append(out, fmt.Sprintf("[%s] linter %s is no longer enabled in %s", ruleLintExclusion, l, golangciConfigPath))
	}
	for _, l := range slices.Concat(added(bl.Disable, hl.Disable), added(bl.Exclusions.Paths, hl.Exclusions.Paths),
		added(bl.Exclusions.Presets, hl.Exclusions.Presets)) {
		out = append(out, fmt.Sprintf("[%s] %s is newly disabled or excluded in %s", ruleLintExclusion, l, golangciConfigPath))
	}
	for _, k := range added(base.exclusionKeys(), head.exclusionKeys()) {
		if !slices.ContainsFunc(allow, func(e qualityEntry) bool { return e.Rule == ruleLintExclusion && e.Key == k }) {
			out = append(out, fmt.Sprintf("[%s] new exclusion in %s needs an allow entry with this rule and the key %s", ruleLintExclusion, golangciConfigPath, k))
		}
	}
	return out
}

// runRatchet compares the working tree (the current directory) with the base
// files under the directory named by the argument. `make ratchet` runs it.
func runRatchet() {
	fail := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
		os.Exit(1)
	}
	if len(os.Args) != 3 {
		fail("usage: %s %s <directory with the base files>", os.Args[0], ratchetSubcommand)
	}
	base, err := readRatchetState(os.Args[2])
	if err != nil {
		fail("base: %v", err)
	}
	head, err := readRatchetState(".")
	if err != nil {
		fail("%v", err)
	}
	// A new exception and overdue debt pass, but never unseen.
	for _, e := range head.quality.Allow {
		if !slices.ContainsFunc(base.quality.Allow, func(b qualityEntry) bool { return b.Rule == e.Rule && b.Key == e.Key }) {
			fmt.Printf("::warning title=New quality exception::[%s] %s: %s (review by %s)\n", e.Rule, e.Key, e.Reason, e.ReviewBy)
		}
	}
	if n := overdue(head.quality.Debt, time.Now()); n > 0 {
		fmt.Printf("::warning title=Overdue quality debt::%d debt entries are past their review date\n", n)
	}
	if problems := judgeRatchet(base, head); len(problems) > 0 {
		fail("%s", strings.Join(problems, "\n"))
	}
	fmt.Printf("ratchet: %d debt entries (base %d), nothing loosened\n", len(head.quality.Debt), len(base.quality.Debt))
}

// overdue counts the entries whose review date has passed; the review day
// itself is not late.
func overdue(entries []qualityEntry, now time.Time) int {
	n := 0
	for _, e := range entries {
		if e.ReviewBy < now.Format(time.DateOnly) {
			n++
		}
	}
	return n
}

func TestRatchetRejectsLoosening(t *testing.T) {
	t.Parallel()

	state := func() ratchetState {
		var s ratchetState
		s.quality.Debt = []qualityEntry{{ruleFuncLines, "internal/p:f", 200, "debt", "2027-01-01"}}
		s.deadcode = "# note\ndebt internal/p Old 2027-01-01 existing\n"
		s.budgets.Prompt = []promptBudget{{"print", 100, 1000, 10, "measured"}}
		s.budgets.Binary = []binaryBudget{{"p/a", 1000, 2, "measured"}}
		s.lint.Linters.Enable = []string{"unparam", "noctx"}
		s.lint.Linters.Exclusions.Rules = []map[string]any{{"path": "^cmd/", "linters": []any{"forbidigo"}}}
		return s
	}
	addRule := func(s *ratchetState) {
		s.lint.Linters.Exclusions.Rules = append(s.lint.Linters.Exclusions.Rules,
			map[string]any{"text": "x is unused", "linters": []any{"unparam"}})
	}
	for _, tc := range []struct {
		name   string
		change func(*ratchetState)
		want   string // "" when the change is allowed
	}{
		{"unchanged", func(*ratchetState) {}, ""},
		{"debt paid", func(s *ratchetState) { s.quality.Debt, s.deadcode = nil, "" }, ""},
		{"debt lowered", func(s *ratchetState) { s.quality.Debt[0].Value = 160 }, ""},
		{"debt raised", func(s *ratchetState) { s.quality.Debt[0].Value = 201 }, "raised from 200 to 201"},
		{"debt added", func(s *ratchetState) {
			s.quality.Debt = append(s.quality.Debt, qualityEntry{ruleClone, "a ~ b", 0, "debt", "2027-01-01"})
		}, "[clone] a ~ b was added"},
		{"dead function added as debt", func(s *ratchetState) { s.deadcode += "debt internal/p New 2027-01-01 later\n" }, "internal/p New was added"},
		{"prompt budget raised silently", func(s *ratchetState) { s.budgets.Prompt[0].Tools = 11 }, "print was raised with the old reason"},
		{"prompt budget raised with a reason", func(s *ratchetState) {
			s.budgets.Prompt[0].Tools, s.budgets.Prompt[0].Reason = 11, "new tool"
		}, ""},
		{"binary drift widened silently", func(s *ratchetState) { s.budgets.Binary[0].MaxDriftPercent = 20 }, "p/a was raised"},
		{"linter removed", func(s *ratchetState) { s.lint.Linters.Enable = []string{"noctx"} }, "linter unparam is no longer enabled"},
		{"default linter disabled", func(s *ratchetState) { s.lint.Linters.Disable = []string{"errcheck"} }, "errcheck is newly disabled"},
		{"path excluded", func(s *ratchetState) { s.lint.Linters.Exclusions.Paths = []string{"internal/ui"} }, "internal/ui is newly disabled or excluded"},
		{"exclusion rule added", addRule, "needs an allow entry"},
		{"exclusion rule added with an allow entry", func(s *ratchetState) {
			addRule(s)
			s.quality.Allow = []qualityEntry{{ruleLintExclusion, `{"linters":["unparam"],"text":"x is unused"}`, 0, "interface", "2027-01-01"}}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			head := state()
			tc.change(&head)
			got := strings.Join(judgeRatchet(state(), head), "\n")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("judgeRatchet = %q, want %q", got, tc.want)
			}
		})
	}
}
