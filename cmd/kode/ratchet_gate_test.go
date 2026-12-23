package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Ratchet: the debt lists and budgets are files in the repository, so a change
// could raise its own limit and pass the gate that reads it. `make ratchet`
// compares them with the merge base: debt only shrinks, a raised budget states
// a new reason, checks stay, and any change of the linter config that could
// loosen it needs an allow entry. A rule the base does not have yet may bring
// its existing debt.

const (
	ratchetSubcommand  = "ratchet"
	gatePackageDir     = "cmd/kode"
	deadcodeDebtPath   = "testdata/deadcode_baseline.txt"
	golangciConfigPath = ".golangci.yml"
	ruleLintConfig     = "lint-config"
	ruleDeadcode       = "deadcode"
)

// ratchetState is every file that can loosen a gate, read from one tree.
type ratchetState struct {
	checks  []string        // the checks the error ledger names
	quality qualityBaseline // the dead code list included
	budgets resourceBudgets
	lint    lintLeaves
	gates   map[string]string // the files that hold the gates, by path
	tests   []string          // every Test and Fuzz function, by package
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
	ledger, err := readErrorLedger(filepath.Join(root, gatePackageDir, errorLedgerPath))
	if err != nil {
		return s, err
	}
	for _, e := range ledger.Entries {
		s.checks = append(s.checks, e.Checks...)
	}
	dead, err := readDeadcodeBaseline(filepath.Join(root, gatePackageDir, deadcodeDebtPath))
	if err != nil {
		return s, err
	}
	s.quality.Debt = append(s.quality.Debt, dead.Debt...)
	s.quality.Allow = append(s.quality.Allow, dead.Allow...)
	if s.gates, err = readGateFiles(root); err != nil {
		return s, err
	}
	if s.tests, err = readTestNames(root); err != nil {
		return s, err
	}
	raw, err := os.ReadFile(filepath.Join(root, golangciConfigPath))
	if err != nil {
		return s, err
	}
	if s.lint, err = readLintLeaves(raw); err != nil {
		return s, fmt.Errorf("parse %s: %w", golangciConfigPath, err)
	}
	return s, nil
}

// readDeadcodeBaseline reads the list `make deadcode` compares with as quality
// entries, so that its debt and its exceptions are ratcheted, dated and
// announced like the others.
func readDeadcodeBaseline(name string) (qualityBaseline, error) {
	var base qualityBaseline
	raw, err := os.ReadFile(name)
	if err != nil {
		return base, err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(line, "#") {
			continue
		}
		if len(f) < 5 || f[0] != "debt" && f[0] != "allow" {
			return base, fmt.Errorf("%s: each entry is: debt|allow package function review_by reason: %q", name, line)
		}
		e := qualityEntry{Rule: ruleDeadcode, Key: f[1] + " " + f[2], Reason: strings.Join(f[4:], " "), ReviewBy: f[3]}
		if _, err := time.Parse(time.DateOnly, e.ReviewBy); err != nil {
			return base, fmt.Errorf("%s: %s: review_by must be a date: %w", name, e.Key, err)
		}
		if f[0] == "debt" {
			base.Debt = append(base.Debt, e)
		} else {
			base.Allow = append(base.Allow, e)
		}
	}
	return base, nil
}

// ratchetFiles are the files a tree must have for the ratchet to read it.
var ratchetFiles = []string{
	golangciConfigPath, filepath.Join(gatePackageDir, qualityBaselinePath), filepath.Join(gatePackageDir, resourceBudgetsPath),
	filepath.Join(gatePackageDir, errorLedgerPath), filepath.Join(gatePackageDir, deadcodeDebtPath),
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
	out := slices.Concat(judgeDebtRatchet(base, head), judgeBudgetRatchet(base.budgets, head.budgets))
	for _, c := range added(head.checks, base.checks) {
		out = append(out, fmt.Sprintf("[%s] the check was removed from %s", c, errorLedgerPath))
	}
	return append(out, judgeLintRatchet(base.lint, head.lint, head.quality.Allow)...)
}

func judgeDebtRatchet(base, head ratchetState) []string {
	debt := map[[2]string]int{}
	for _, e := range base.quality.Debt {
		debt[[2]string{e.Rule, e.Key}] = e.Value
	}
	var out []string
	for _, e := range head.quality.Debt {
		was, ok := debt[[2]string{e.Rule, e.Key}]
		switch {
		case !slices.Contains(base.checks, e.Rule): // a new rule records what it found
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

// runRatchet compares the working tree (the current directory) with the base
// files under the directory named by the argument. `make ratchet` runs it.
func runRatchet() {
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "usage: %s %s <directory with the base files>\n", os.Args[0], ratchetSubcommand)
		os.Exit(1)
	}
	if err := ratchet(os.Stdout, os.Args[2], ".", time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// ratchet writes what changed between two trees and returns what may not.
func ratchet(w io.Writer, baseDir, headDir string, now time.Time) error {
	base, err := readRatchetState(baseDir)
	if err != nil {
		return fmt.Errorf("base: %w", err)
	}
	head, err := readRatchetState(headDir)
	if err != nil {
		return err
	}
	// Looser limits and overdue debt may pass, but never unseen.
	for _, line := range ratchetNotices(base, head, now) {
		_, _ = fmt.Fprintln(w, line)
	}
	for _, c := range added(base.checks, head.checks) {
		n := 0
		for _, e := range head.quality.Debt {
			if e.Rule == c {
				n++
			}
		}
		_, _ = fmt.Fprintf(w, "::notice title=New quality check::%s, with %d existing violations recorded as debt\n", c, n)
	}
	if problems := judgeRatchet(base, head); len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	_, _ = fmt.Fprintf(w, "ratchet: %d debt entries (base %d), nothing loosened\n", len(head.quality.Debt), len(base.quality.Debt))
	return nil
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

// ratchetFixture is a small base state for the ratchet's judges.
func ratchetFixture() ratchetState {
	s := ratchetState{checks: []string{ruleFuncLines, ruleClone, "deadcode"}}
	s.quality.Debt = []qualityEntry{
		{ruleFuncLines, "internal/p:f", 200, "debt", "2027-01-01"},
		{"deadcode", "internal/p Old", 0, "existing", "2027-01-01"},
	}
	s.quality.Allow = []qualityEntry{{ruleLintSuppression, "internal/p/p.go:nolint:unconvert", 1, "platform type", "2027-01-01"}}
	s.budgets.Prompt = []promptBudget{{"print", 100, 1000, 10, "measured"}}
	s.budgets.Binary = []binaryBudget{{"p/a", 1000, 2, "measured"}}
	s.gates = map[string]string{"Makefile": "check:", "cmd/kode/a_gate_test.go": "package main"}
	s.tests = []string{"internal/p TestA"}
	return s
}

func TestRatchetRejectsLoosening(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*ratchetState)
		want   string // "" when the change is allowed
	}{
		{"unchanged", func(*ratchetState) {}, ""},
		{"debt paid", func(s *ratchetState) { s.quality.Debt = nil }, ""},
		{"debt lowered", func(s *ratchetState) { s.quality.Debt[0].Value = 160 }, ""},
		{"debt raised", func(s *ratchetState) { s.quality.Debt[0].Value = 201 }, "raised from 200 to 201"},
		{"debt added", func(s *ratchetState) {
			s.quality.Debt = append(s.quality.Debt, qualityEntry{ruleClone, "a ~ b", 0, "debt", "2027-01-01"})
		}, "[clone] a ~ b was added"},
		{"debt of a rule the base does not have", func(s *ratchetState) {
			s.checks = append(s.checks, "new-rule")
			s.quality.Debt = append(s.quality.Debt, qualityEntry{"new-rule", "internal/p:f", 0, "debt", "2027-01-01"})
		}, ""},
		{"check removed", func(s *ratchetState) { s.checks = s.checks[1:] }, "[func-lines] the check was removed"},
		{"dead function added as debt", func(s *ratchetState) {
			s.quality.Debt = append(s.quality.Debt, qualityEntry{"deadcode", "internal/p New", 0, "later", "2027-01-01"})
		}, "internal/p New was added"},
		{"prompt budget raised silently", func(s *ratchetState) { s.budgets.Prompt[0].Tools = 11 }, "print was raised with the old reason"},
		{"system prompt raised silently", func(s *ratchetState) { s.budgets.Prompt[0].SystemBytes++ }, "print was raised with the old reason"},
		{"tool schemas raised silently", func(s *ratchetState) { s.budgets.Prompt[0].ToolSchemaBytes++ }, "print was raised with the old reason"},
		{"binary budget raised silently", func(s *ratchetState) { s.budgets.Binary[0].StrippedBytes++ }, "p/a was raised"},
		{"prompt budget raised with a reason", func(s *ratchetState) {
			s.budgets.Prompt[0].Tools, s.budgets.Prompt[0].Reason = 11, "new tool"
		}, ""},
		{"binary drift widened silently", func(s *ratchetState) { s.budgets.Binary[0].MaxDriftPercent = 20 }, "p/a was raised"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			head := ratchetFixture()
			tc.change(&head)
			got := strings.Join(judgeRatchet(ratchetFixture(), head), "\n")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("judgeRatchet = %q, want %q", got, tc.want)
			}
		})
	}
}

// A list that reads as empty has nothing to lose, so the ratchet would pass
// without comparing anything.
func TestRatchetReadsEveryFileItCompares(t *testing.T) {
	t.Parallel()

	root := repoRootDir(t)
	s, err := readRatchetState(root)
	if err != nil {
		t.Fatal(err)
	}
	leaves := func(prefix string) int {
		n := 0
		for leaf := range s.lint {
			if strings.HasPrefix(leaf, prefix) {
				n++
			}
		}
		return n
	}
	for name, n := range map[string]int{
		"debt": len(s.quality.Debt), "allow": len(s.quality.Allow), "checks": len(s.checks),
		"prompt budgets": len(s.budgets.Prompt), "binary budgets": len(s.budgets.Binary),
		"linters": leaves("linters.enable[]="), "exclusions": leaves(lintExclusionRules),
		"gate files": len(s.gates), "tests": len(s.tests),
	} {
		if n == 0 {
			t.Errorf("no %s read from the repository", name)
		}
	}
	// Any test file of the gates' package shares their variables.
	if _, ok := s.gates["cmd/kode/app_test.go"]; !ok {
		t.Error("the other test files of cmd/kode are not among the gate files")
	}
	// go.mod decides what ./... matches, so a change to it is announced.
	if _, ok := s.gates["go.mod"]; !ok {
		t.Error("go.mod is not among the gate files")
	}
	// The dead code debt may reach zero, so it is counted against its file.
	lines, dead := 0, 0
	for line := range strings.SplitSeq(readRepoFile(t, filepath.Join(gatePackageDir, deadcodeDebtPath)), "\n") {
		if strings.HasPrefix(line, "debt ") || strings.HasPrefix(line, "allow ") {
			lines++
		}
	}
	for _, e := range slices.Concat(s.quality.Debt, s.quality.Allow) {
		if e.Rule == ruleDeadcode {
			dead++
		}
	}
	if dead != lines {
		t.Errorf("read %d dead code entries of %d", dead, lines)
	}
}

// The judges are only worth what the run calls: a loosened linter and a new
// exception must both come out of a comparison of two trees.
func TestRatchetRunJudgesAndAnnounces(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tree := func(edit func(name, content string) string) string {
		dir := t.TempDir()
		for _, f := range ratchetFiles {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), []byte(edit(f, readRepoFile(t, f))), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	base := tree(func(_, content string) string { return content })
	head := tree(func(name, content string) string {
		switch name {
		case golangciConfigPath:
			return strings.Replace(content, "    - noctx\n", "", 1)
		case filepath.Join(gatePackageDir, deadcodeDebtPath):
			return content + "allow internal/p Later 2027-01-01 used by the next change\n"
		}
		return content
	})

	var out strings.Builder
	if err := ratchet(&out, base, base, now); err != nil || !strings.Contains(out.String(), "nothing loosened") {
		t.Fatalf("a tree against itself: %v\n%s", err, out.String())
	}
	out.Reset()
	err := ratchet(&out, base, head, now)
	if err == nil || !strings.Contains(err.Error(), "[lint-config] - linters.enable[]=\"noctx\"") {
		t.Errorf("a linter switched off: %v", err)
	}
	if !strings.Contains(out.String(), "Changed quality exceptions") || !strings.Contains(out.String(), "internal/p Later") {
		t.Errorf("a new exception is not announced:\n%s", out.String())
	}
}

// Any test file of this package can write the table of helper programs, so
// the gates' own commands are not looked up in it.
func TestATestFileCannotReplaceAGateCommand(t *testing.T) {
	// Not parallel: it writes the table that other tests read.
	for name, want := range map[string]func(){ratchetSubcommand: runRatchet, binaryBudgetSubcommand: runBinaryBudget} {
		was, had := testSubcommands[name]
		testSubcommands[name] = func() {}
		got := subcommand(name)
		if had {
			testSubcommands[name] = was
		} else {
			delete(testSubcommands, name)
		}
		if got == nil || reflect.ValueOf(got).Pointer() != reflect.ValueOf(want).Pointer() {
			t.Errorf("%s: a write to the table replaced the gate", name)
		}
	}
}

// Nothing to read is an error, not an empty list.
func TestRatchetNeedsEveryFileItCompares(t *testing.T) {
	t.Parallel()

	for _, missing := range ratchetFiles {
		dir := t.TempDir()
		for _, f := range ratchetFiles {
			if f == missing {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), []byte(readRepoFile(t, f)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := readRatchetState(dir); err == nil {
			t.Errorf("%s is missing, but the ratchet reads on", missing)
		}
	}
}
