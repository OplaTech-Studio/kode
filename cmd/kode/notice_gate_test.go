package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// What the ratchet lets pass but must not let pass unseen, and how long an
// exception may last.

// maxReviewDays keeps an exception from being dated past the next year.
const maxReviewDays = 366

// datesOutOfRange lists the entries whose date makes them invalid: an exception
// past its review date (debt past it only warns), and any entry put further
// ahead than a review can be.
func datesOutOfRange(debt, allow []qualityEntry, now time.Time) []string {
	today := now.Format(time.DateOnly)
	latest := now.AddDate(0, 0, maxReviewDays).Format(time.DateOnly)
	var out []string
	for _, e := range allow {
		if e.ReviewBy < today {
			out = append(out, fmt.Sprintf("[%s] the exception for %s was due %s: remove it, or renew its reason and date", e.Rule, e.Key, e.ReviewBy))
		}
	}
	for _, e := range slices.Concat(debt, allow) {
		if e.ReviewBy > latest {
			out = append(out, fmt.Sprintf("[%s] %s is to be reviewed %s, more than %d days ahead", e.Rule, e.Key, e.ReviewBy, maxReviewDays))
		}
	}
	return out
}

// dateProblems applies the review dates to the quality baseline and to the dead
// code one.
func dateProblems(base qualityBaseline, deadcodeBaseline string, now time.Time) ([]string, error) {
	dead, err := readDeadcodeBaseline(deadcodeBaseline)
	if err != nil {
		return nil, err
	}
	return datesOutOfRange(slices.Concat(base.Debt, dead.Debt), slices.Concat(base.Allow, dead.Allow), now), nil
}

func TestReviewDatesAreAppliedToBothBaselines(t *testing.T) {
	t.Parallel()

	dead := filepath.Join(t.TempDir(), "dead.txt")
	const lines = "allow internal/p Old 2000-01-01 long ago\ndebt internal/p Far 9999-01-01 never\n"
	if err := os.WriteFile(dead, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	base := qualityBaseline{
		Allow: []qualityEntry{{ruleClone, "a ~ b", 0, "r", "2000-01-01"}},
		Debt:  []qualityEntry{{ruleClone, "c ~ d", 0, "r", "9999-01-01"}},
	}
	got, err := dateProblems(base, dead, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"a ~ b", "c ~ d", "internal/p Old", "internal/p Far"} {
		if !slices.ContainsFunc(got, func(line string) bool { return strings.Contains(line, key) }) {
			t.Errorf("%s: its date passes, got %q", key, got)
		}
	}
}

// annotationEscaper keeps text from the repository inside one GitHub
// annotation: an unescaped newline would start another command.
var annotationEscaper = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")

// changedExceptions lists the allow entries that are new or differ in any way.
func changedExceptions(base, head []qualityEntry) []string {
	was := map[[2]string]qualityEntry{}
	for _, e := range base {
		was[[2]string{e.Rule, e.Key}] = e
	}
	var out []string
	for _, e := range head {
		if slices.Contains(base, e) {
			continue
		}
		line := fmt.Sprintf("[%s] %s: value %d, review by %s, %s", e.Rule, e.Key, e.Value, e.ReviewBy, e.Reason)
		if old, ok := was[[2]string{e.Rule, e.Key}]; ok {
			line += fmt.Sprintf(" (was value %d, review by %s, %s)", old.Value, old.ReviewBy, old.Reason)
		}
		out = append(out, line)
	}
	return out
}

// maxPostponedListed is how many postponed entries one annotation names.
const maxPostponedListed = 10

// postponedDebt lists the debt entries whose review date moved later or whose
// reason was rewritten, which is how overdue debt goes quiet for another year.
func postponedDebt(base, head []qualityEntry) []string {
	was := map[[2]string]qualityEntry{}
	for _, e := range base {
		was[[2]string{e.Rule, e.Key}] = e
	}
	var out []string
	for _, e := range head {
		if old, ok := was[[2]string{e.Rule, e.Key}]; ok && (e.ReviewBy > old.ReviewBy || e.Reason != old.Reason) {
			out = append(out, fmt.Sprintf("[%s] %s: review by %s, %s (was %s, %s)", e.Rule, e.Key, e.ReviewBy, e.Reason, old.ReviewBy, old.Reason))
		}
	}
	if more := len(out) - maxPostponedListed; more > 0 {
		out = append(out[:maxPostponedListed], fmt.Sprintf("and %d more", more))
	}
	return out
}

// raisedBudgets lists every number of a budget that went up, with the reason
// now recorded for it.
func raisedBudgets(base, head resourceBudgets) []string {
	var out []string
	raised := func(budget, field, reason string, was, now int64) {
		if now > was {
			out = append(out, fmt.Sprintf("%s %s %d -> %d: %s", budget, field, was, now, reason))
		}
	}
	for _, h := range head.Prompt {
		for _, b := range base.Prompt {
			if h.Mode == b.Mode {
				raised(h.Mode, "system_bytes", h.Reason, int64(b.SystemBytes), int64(h.SystemBytes))
				raised(h.Mode, "tool_schema_bytes", h.Reason, int64(b.ToolSchemaBytes), int64(h.ToolSchemaBytes))
				raised(h.Mode, "tools", h.Reason, int64(b.Tools), int64(h.Tools))
			}
		}
	}
	for _, h := range head.Binary {
		for _, b := range base.Binary {
			if h.Platform == b.Platform {
				raised(h.Platform, "stripped_bytes", h.Reason, b.StrippedBytes, h.StrippedBytes)
				raised(h.Platform, "max_drift_percent", h.Reason, int64(b.MaxDriftPercent), int64(h.MaxDriftPercent))
			}
		}
	}
	return out
}

// gateFilePatterns are the files whose Go code, recipes or config decide what
// the gates check. Every test file of the gates' package is one: it shares
// their variables.
var gateFilePatterns = []string{"Makefile", "go.mod", golangciConfigPath, ".github/workflows/*", gatePackageDir + "/*_test.go"}

func readGateFiles(root string) (map[string]string, error) {
	tree := os.DirFS(root)
	files := map[string]string{}
	for _, pattern := range gateFilePatterns {
		names, err := fs.Glob(tree, pattern)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			raw, err := fs.ReadFile(tree, name)
			if err != nil {
				return nil, err
			}
			files[name] = string(raw)
		}
	}
	return files, nil
}

// changedFiles lists the paths that differ, appeared or are gone.
func changedFiles(base, head map[string]string) []string {
	var out []string
	for name, content := range head {
		switch was, ok := base[name]; {
		case !ok:
			out = append(out, name+" added")
		case was != content:
			out = append(out, name+" changed")
		}
	}
	for name := range base {
		if _, ok := head[name]; !ok {
			out = append(out, name+" removed")
		}
	}
	slices.Sort(out)
	return out
}

// ratchetNotices are the changes that pass but must not pass unseen, one
// annotation per kind because only a few are shown for a step.
func ratchetNotices(base, head ratchetState, now time.Time) []string {
	var out []string
	warn := func(title string, lines []string) {
		if len(lines) > 0 {
			out = append(out, "::warning title="+title+"::"+annotationEscaper.Replace(strings.Join(lines, "\n")))
		}
	}
	warn("Changed quality exceptions", changedExceptions(base.quality.Allow, head.quality.Allow))
	warn("Postponed quality debt", postponedDebt(base.quality.Debt, head.quality.Debt))
	warn("Raised resource budgets", raisedBudgets(base.budgets, head.budgets))
	warn("Changed gate files", changedFiles(base.gates, head.gates))
	warn("Removed tests", added(head.tests, base.tests))
	if n := overdue(head.quality.Debt, now); n > 0 {
		warn("Overdue quality debt", []string{fmt.Sprintf("%d debt entries are past their review date", n)})
	}
	return out
}

func TestRatchetAnnouncesEveryLooserLimit(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		change func(*ratchetState)
		want   []string // parts of the one annotation, none for silence
	}{
		{"unchanged", func(*ratchetState) {}, nil},
		{"lowered", func(s *ratchetState) {
			s.budgets.Prompt[0].SystemBytes, s.budgets.Binary[0].StrippedBytes = 90, 900
			s.quality.Allow, s.quality.Debt = nil, nil
		}, nil},
		{"allowance raised", func(s *ratchetState) { s.quality.Allow[0].Value = 40 }, []string{"Changed quality exceptions", "value 40", "was value 1"}},
		{"review date moved", func(s *ratchetState) { s.quality.Allow[0].ReviewBy = "2027-12-01" }, []string{"review by 2027-12-01", "review by 2027-01-01"}},
		{"reason changed", func(s *ratchetState) { s.quality.Allow[0].Reason = "later" }, []string{"later", "platform type"}},
		{"new dead code exception", func(s *ratchetState) {
			s.quality.Allow = append(s.quality.Allow, qualityEntry{"deadcode", "internal/p New", 0, "used later", "2027-01-01"})
		}, []string{"[deadcode] internal/p New", "used later"}},
		{"system prompt budget", func(s *ratchetState) { s.budgets.Prompt[0].SystemBytes, s.budgets.Prompt[0].Reason = 5100, "filler" },
			[]string{"Raised resource budgets", "print system_bytes 100 -> 5100", "filler"}},
		{"tool schema budget", func(s *ratchetState) { s.budgets.Prompt[0].ToolSchemaBytes = 2000 }, []string{"print tool_schema_bytes 1000 -> 2000"}},
		{"tool count budget", func(s *ratchetState) { s.budgets.Prompt[0].Tools = 11 }, []string{"print tools 10 -> 11"}},
		{"binary size budget", func(s *ratchetState) { s.budgets.Binary[0].StrippedBytes = 2000 }, []string{"p/a stripped_bytes 1000 -> 2000"}},
		{"binary drift", func(s *ratchetState) { s.budgets.Binary[0].MaxDriftPercent = 400 }, []string{"p/a max_drift_percent 2 -> 400"}},
		{"gate file changed", func(s *ratchetState) { s.gates["Makefile"] = "check: nothing" }, []string{"Changed gate files", "Makefile"}},
		{"gate file removed", func(s *ratchetState) { delete(s.gates, "cmd/kode/a_gate_test.go") }, []string{"cmd/kode/a_gate_test.go removed"}},
		{"gate file added", func(s *ratchetState) { s.gates[".github/workflows/b.yml"] = "on:" }, []string{".github/workflows/b.yml added"}},
		{"a reason cannot start a command of its own", func(s *ratchetState) { s.quality.Allow[0].Reason = "100%\r\n::error::gone" },
			[]string{"100%25%0D%0A::error::gone"}},
		{"deleted test", func(s *ratchetState) { s.tests = nil }, []string{"Removed tests", "internal/p TestA"}},
		{"debt postponed", func(s *ratchetState) { s.quality.Debt[0].ReviewBy = "2027-11-30" },
			[]string{"Postponed quality debt", "[func-lines] internal/p:f", "review by 2027-11-30", "was 2027-01-01"}},
		{"debt reason rewritten", func(s *ratchetState) { s.quality.Debt[0].Reason = "later" },
			[]string{"Postponed quality debt", "later (was 2027-01-01, debt)"}},
		{"debt brought forward", func(s *ratchetState) { s.quality.Debt[0].ReviewBy = "2026-12-31" }, nil},
		{"new test", func(s *ratchetState) { s.tests = append(s.tests, "internal/p TestB") }, nil},
		{"overdue debt", func(s *ratchetState) { s.quality.Debt[0].ReviewBy = "2026-11-30" }, []string{"1 debt entries are past"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			head := ratchetFixture()
			tc.change(&head)
			got := ratchetNotices(ratchetFixture(), head, now)
			if len(tc.want) == 0 {
				if len(got) != 0 {
					t.Fatalf("announced %q", got)
				}
				return
			}
			if len(got) != 1 || !strings.HasPrefix(got[0], "::warning title=") || strings.ContainsAny(got[0], "\r\n") {
				t.Fatalf("want one single-line warning, got %q", got)
			}
			for _, w := range tc.want {
				if !strings.Contains(got[0], w) {
					t.Errorf("%q does not say %q", got[0], w)
				}
			}
		})
	}
}

// One annotation holds what GitHub shows of it, so a sweeping change of dates
// is counted rather than listed in full.
func TestPostponedDebtIsCounted(t *testing.T) {
	t.Parallel()

	base, head := ratchetFixture(), ratchetFixture()
	base.quality.Debt, head.quality.Debt = nil, nil
	for i := range 25 {
		e := qualityEntry{ruleClone, fmt.Sprintf("pair %02d", i), 0, "debt", "2027-01-01"}
		base.quality.Debt = append(base.quality.Debt, e)
		e.ReviewBy = "2027-12-01"
		head.quality.Debt = append(head.quality.Debt, e)
	}
	got := ratchetNotices(base, head, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if len(got) != 1 || !strings.Contains(got[0], "pair 09") || strings.Contains(got[0], "pair 10") || !strings.Contains(got[0], "and 15 more") {
		t.Fatalf("notices = %q", got)
	}
}

func TestExceptionsHaveACeilingAndADate(t *testing.T) {
	t.Parallel()

	judge := func(f qualityFinding, allowed int) qualityVerdict {
		return judgeQuality([]qualityFinding{f}, qualityBaseline{Allow: []qualityEntry{{f.Rule, f.Key, allowed, "r", "2027-01-01"}}})
	}
	long := qualityFinding{ruleFuncLines, "internal/p:table", 404, "p.go:1"}
	if v := judge(long, 0); len(v.failures) != 1 {
		t.Errorf("an entry without a value allowed %d lines: %q", long.Value, v.failures)
	}
	if v := judge(qualityFinding{ruleClone, "a ~ b", 0, "a.go:1"}, 0); len(v.failures)+len(v.stale) != 0 {
		t.Errorf("a clone pair needs no value: %q %q", v.failures, v.stale)
	}
	if v := judge(long, 500); len(v.stale) != 1 || len(v.updated.Allow) != 1 || v.updated.Allow[0].Value != 404 {
		t.Errorf("an allowance above the measurement must be lowered: %q %+v", v.stale, v.updated.Allow)
	}

	now := time.Date(2027, 3, 31, 12, 0, 0, 0, time.UTC)
	for date, wantAllow := range map[string]int{"2027-03-30": 1, "2027-03-31": 0, "2028-03-31": 0, "2028-04-01": 1, "9999-12-31": 1} {
		entry := []qualityEntry{{ReviewBy: date}}
		if got := datesOutOfRange(nil, entry, now); len(got) != wantAllow {
			t.Errorf("allow entry dated %s: %q", date, got)
		}
		// Overdue debt only warns; a date too far ahead fails it as well.
		wantDebt := 0
		if date > "2028-03-31" {
			wantDebt = 1
		}
		if got := datesOutOfRange(entry, nil, now); len(got) != wantDebt {
			t.Errorf("debt entry dated %s: %q", date, got)
		}
	}
}
