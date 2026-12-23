package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"hash/fnv"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fzipp/gocyclo"
	"github.com/uudashr/gocognit"
)

// Quality gates: repo-wide rules that apply to every package, present and
// future. Each rule traces to an error class in the agent error ledger
// (testdata/agent_error_ledger.json); TestQualityRulesTraceToLedger enforces it.
// Existing violations live in the debt baseline and may only shrink; a new
// violation, or a baselined one that grows, fails the test.

// Ceilings. File and function lines follow the debt definition the
// maintainers set for the first slop audit; the complexity ceilings are the
// golangci-lint defaults for gocyclo and gocognit.
const (
	maxFileLines  = 1500
	maxFuncLines  = 150
	maxCyclomatic = 30
	maxCognitive  = 30

	// A clone is a pair of functions whose token 5-gram sets overlap by at
	// least this much after local identifiers are renamed. Measured on main:
	// at 0.8 every reported pair was copied logic; 0.7 starts to admit
	// parallel handlers that share a shape but not a body.
	cloneSimilarity = 0.8
	cloneMinTokens  = 30
	cloneShingle    = 5
)

// Owning packages for logic that keeps being rewritten elsewhere.
const (
	pathContainmentOwner = "internal/pathguard"
	utf8TruncationOwner  = "internal/textutil"
)

const (
	ruleFileLines       = "file-lines"
	ruleFuncLines       = "func-lines"
	ruleCyclomatic      = "cyclomatic"
	ruleCognitive       = "cognitive"
	ruleClone           = "clone"
	rulePathByString    = "path-containment-by-string"
	ruleUTF8BackoffLoop = "utf8-backoff-loop"
	ruleLintSuppression = "lint-suppression"
)

const (
	qualityBaselinePath = "testdata/quality_baseline.json"
	errorLedgerPath     = "testdata/agent_error_ledger.json"
)

var (
	updateQualityBaseline = flag.Bool("update-quality-baseline", false,
		"lower recorded debt to the measured values and drop paid entries; never adds or raises an entry")
	bootstrapQualityBaseline = flag.String("bootstrap-quality-baseline", "",
		"review date (YYYY-MM-DD) for a first baseline of every current violation; refused when the baseline exists")
)

// qualityEntry is one baselined violation or allowed exception. Value is the
// measured size, complexity or occurrence count; clone pairs record none.
type qualityEntry struct {
	Rule     string `json:"rule"`
	Key      string `json:"key"`
	Value    int    `json:"value,omitempty"`
	Reason   string `json:"reason"`
	ReviewBy string `json:"review_by"`
}

type qualityBaseline struct {
	// Debt holds violations that existed when the gate was added. An entry
	// may only shrink; paying it down means lowering or removing it.
	Debt []qualityEntry `json:"debt"`
	// Allow holds accepted exceptions, each with an architectural reason.
	Allow []qualityEntry `json:"allow"`
}

// qualityFinding is one measured violation, keyed independently of line
// numbers so unrelated edits do not churn the baseline.
type qualityFinding struct {
	Rule  string
	Key   string
	Value int
	Where string
}

type qualitySource struct {
	rel  string // slash-separated path from the repository root
	src  []byte
	file *ast.File
}

func (s qualitySource) dir() string { return path.Dir(s.rel) }

func (s qualitySource) isTest() bool { return strings.HasSuffix(s.rel, "_test.go") }

// funcKey names a function by package directory and receiver, not by file,
// so moving it between files of one package keeps its baseline entry.
func funcKey(dir string, fd *ast.FuncDecl) string {
	name := fd.Name.Name
	if fd.Recv != nil && len(fd.Recv.List) > 0 {
		t := fd.Recv.List[0].Type
		if star, ok := t.(*ast.StarExpr); ok {
			t = star.X
		}
		switch g := t.(type) {
		case *ast.IndexExpr:
			t = g.X
		case *ast.IndexListExpr:
			t = g.X
		}
		if id, ok := t.(*ast.Ident); ok {
			name = id.Name + "." + name
		}
	}
	return dir + ":" + name
}

// checkQualitySizes measures file lines, function lines and both complexity
// scores against the ceilings.
func checkQualitySizes(fset *token.FileSet, s qualitySource) []qualityFinding {
	var out []qualityFinding
	if n := strings.Count(string(s.src), "\n"); n > maxFileLines {
		out = append(out, qualityFinding{ruleFileLines, s.rel, n, s.rel})
	}
	cyclo := map[int]int{}
	for _, st := range gocyclo.AnalyzeASTFile(s.file, fset, nil) {
		cyclo[st.Pos.Offset] = st.Complexity
	}
	cognit := map[int]int{}
	for _, st := range gocognit.ComplexityStats(s.file, fset, nil) {
		cognit[st.Pos.Offset] = st.Complexity
	}
	for _, d := range s.file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		key := funcKey(s.dir(), fd)
		start := fset.Position(fd.Pos())
		where := fmt.Sprintf("%s:%d", s.rel, start.Line)
		if n := fset.Position(fd.End()).Line - start.Line + 1; n > maxFuncLines {
			out = append(out, qualityFinding{ruleFuncLines, key, n, where})
		}
		if c := cyclo[start.Offset]; c > maxCyclomatic {
			out = append(out, qualityFinding{ruleCyclomatic, key, c, where})
		}
		if c := cognit[start.Offset]; c > maxCognitive {
			out = append(out, qualityFinding{ruleCognitive, key, c, where})
		}
	}
	return out
}

// isDotDotLiteral reports a string literal that starts with "..", the
// spelling of a parent-directory escape.
func isDotDotLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING && strings.HasPrefix(strings.Trim(lit.Value, "\"`"), "..")
}

// startsWithDotDot reports ".." or an expression built from it, such as
// ".." + string(filepath.Separator).
func startsWithDotDot(e ast.Expr) bool {
	if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.ADD {
		return startsWithDotDot(b.X)
	}
	return isDotDotLiteral(e)
}

// checkQualityOwnership finds logic that has an owning package written
// somewhere else: deciding whether a path escapes a directory by comparing
// its spelling with "..", and the loop that moves a byte offset to a rune
// start to cut a string without splitting a UTF-8 sequence.
func checkQualityOwnership(fset *token.FileSet, s qualitySource) []qualityFinding {
	if s.isTest() {
		return nil
	}
	byName, _ := fileImports(s.file)
	counts := map[[2]string]int{}
	where := map[[2]string]string{}
	note := func(rule, key string, pos token.Pos) {
		k := [2]string{rule, key}
		if counts[k] == 0 {
			where[k] = fmt.Sprintf("%s:%d", s.rel, fset.Position(pos).Line)
		}
		counts[k]++
	}
	scan := func(key string, root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BinaryExpr:
				if (n.Op == token.EQL || n.Op == token.NEQ) && (isDotDotLiteral(n.X) || isDotDotLiteral(n.Y)) &&
					s.dir() != pathContainmentOwner {
					note(rulePathByString, key, n.Pos())
				}
			case *ast.CallExpr:
				if pkg, name, ok := importedRef(n.Fun, byName); ok && pkg == "strings" &&
					(name == "HasPrefix" || name == "CutPrefix") && len(n.Args) == 2 && startsWithDotDot(n.Args[1]) &&
					s.dir() != pathContainmentOwner {
					note(rulePathByString, key, n.Pos())
				}
			case *ast.ForStmt:
				if isRuneStartBackoff(n.Cond, byName) && s.dir() != utf8TruncationOwner {
					note(ruleUTF8BackoffLoop, key, n.Pos())
				}
			}
			return true
		})
	}
	for _, d := range s.file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			scan(funcKey(s.dir(), fd), fd)
			continue
		}
		scan(s.dir()+":(package scope)", d)
	}
	var out []qualityFinding
	for k, n := range counts {
		out = append(out, qualityFinding{k[0], k[1], n, where[k]})
	}
	return out
}

// checkQualitySuppressions counts the comments that switch a linter off, in
// tests too. Each file that has one needs an allow entry with a reason.
func checkQualitySuppressions(fset *token.FileSet, s qualitySource) []qualityFinding {
	n, where := 0, ""
	for _, g := range s.file.Comments {
		for _, c := range g.List {
			// golangci-lint accepts "//nolint" and "// nolint" alike.
			if !strings.HasPrefix(strings.TrimLeft(c.Text, "/ "), "nolint") {
				continue
			}
			if n++; n == 1 {
				where = fmt.Sprintf("%s:%d", s.rel, fset.Position(c.Pos()).Line)
			}
		}
	}
	if n == 0 {
		return nil
	}
	return []qualityFinding{{ruleLintSuppression, s.rel, n, where}}
}

// isRuneStartBackoff matches a loop condition that moves a byte offset until
// it reaches a rune start, "i > 0 && !utf8.RuneStart(...)" to cut a head or
// "i < len(s) && !utf8.RuneStart(...)" to cut a tail, in either operand order.
func isRuneStartBackoff(cond ast.Expr, byName map[string]string) bool {
	and, ok := cond.(*ast.BinaryExpr)
	if !ok || and.Op != token.LAND {
		return false
	}
	isNotRuneStart := func(e ast.Expr) bool {
		u, ok := e.(*ast.UnaryExpr)
		if !ok || u.Op != token.NOT {
			return false
		}
		call, ok := u.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		pkg, name, ok := importedRef(call.Fun, byName)
		return ok && pkg == "unicode/utf8" && name == "RuneStart"
	}
	return isNotRuneStart(and.X) || isNotRuneStart(and.Y)
}

// cloneFunc is one function prepared for clone comparison.
type cloneFunc struct {
	key      string
	where    string
	tokens   int
	shingles []uint64 // sorted, unique
}

// cloneTokens renders a function's signature and body as tokens with local
// identifiers (receiver, parameters, results and names declared inside)
// replaced by one placeholder. Field, method, package and called-function
// names and literals stay, so two functions match when one is the other with
// its locals renamed. Functions without a branch or loop are left out: a
// getter or a spec literal repeated across packages is shape, not logic.
func cloneTokens(fset *token.FileSet, src []byte, fd *ast.FuncDecl) []string {
	locals := map[string]bool{}
	branches := false
	ast.Inspect(fd, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field:
			for _, id := range n.Names {
				locals[id.Name] = true
			}
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				for _, e := range n.Lhs {
					if id, ok := e.(*ast.Ident); ok {
						locals[id.Name] = true
					}
				}
			}
		case *ast.ValueSpec:
			for _, id := range n.Names {
				locals[id.Name] = true
			}
		case *ast.RangeStmt:
			branches = true
			if n.Tok == token.DEFINE {
				for _, e := range []ast.Expr{n.Key, n.Value} {
					if id, ok := e.(*ast.Ident); ok {
						locals[id.Name] = true
					}
				}
			}
		case *ast.IfStmt, *ast.ForStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			branches = true
		}
		return true
	})
	if !branches {
		return nil
	}
	from := fset.Position(fd.Type.Params.Pos()).Offset
	to := fset.Position(fd.End()).Offset
	body := src[from:to]
	var sc scanner.Scanner
	tf := token.NewFileSet().AddFile("", -1, len(body))
	sc.Init(tf, body, nil, 0)
	var toks []string
	prev := token.ILLEGAL
	for {
		_, tok, lit := sc.Scan()
		if tok == token.EOF {
			return toks
		}
		switch {
		case tok == token.SEMICOLON && lit == "\n":
			continue
		case tok == token.IDENT && prev != token.PERIOD && locals[lit]:
			toks = append(toks, "_")
		case tok == token.IDENT || tok.IsLiteral():
			toks = append(toks, lit)
		default:
			toks = append(toks, tok.String())
		}
		prev = tok
	}
}

func newCloneFunc(key, where string, toks []string) cloneFunc {
	seen := map[uint64]bool{}
	var sh []uint64
	for i := 0; i+cloneShingle <= len(toks); i++ {
		h := fnv.New64a()
		for _, t := range toks[i : i+cloneShingle] {
			_, _ = h.Write([]byte(t))
			_, _ = h.Write([]byte{0})
		}
		if v := h.Sum64(); !seen[v] {
			seen[v] = true
			sh = append(sh, v)
		}
	}
	slices.Sort(sh)
	return cloneFunc{key: key, where: where, tokens: len(toks), shingles: sh}
}

// cloneJaccard is the overlap of two sorted shingle sets.
func cloneJaccard(a, b []uint64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter, i, j := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			inter++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

func collectCloneFuncs(fset *token.FileSet, s qualitySource) []cloneFunc {
	if s.isTest() {
		return nil
	}
	var out []cloneFunc
	for _, d := range s.file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		toks := cloneTokens(fset, s.src, fd)
		if len(toks) < cloneMinTokens {
			continue
		}
		where := fmt.Sprintf("%s:%d", s.rel, fset.Position(fd.Pos()).Line)
		out = append(out, newCloneFunc(funcKey(s.dir(), fd), where, toks))
	}
	return out
}

// findClones compares every pair once. Pairs whose shingle counts differ by
// more than the similarity allows cannot reach it and are skipped unscored.
func findClones(funcs []cloneFunc) []qualityFinding {
	slices.SortFunc(funcs, func(a, b cloneFunc) int { return cmp.Compare(len(a.shingles), len(b.shingles)) })
	var out []qualityFinding
	for i := range funcs {
		for j := i + 1; j < len(funcs); j++ {
			a, b := funcs[i], funcs[j]
			if float64(len(a.shingles)) < cloneSimilarity*float64(len(b.shingles)) {
				break
			}
			if a.key == b.key || cloneJaccard(a.shingles, b.shingles) < cloneSimilarity {
				continue
			}
			x, y := a, b
			if y.key < x.key {
				x, y = y, x
			}
			out = append(out, qualityFinding{ruleClone, x.key + " ~ " + y.key, 0, x.where + " ~ " + y.where})
		}
	}
	return out
}

// measureQuality runs every quality rule over the given sources.
func measureQuality(fset *token.FileSet, sources []qualitySource) []qualityFinding {
	var out []qualityFinding
	var clones []cloneFunc
	for _, s := range sources {
		out = append(out, checkQualitySizes(fset, s)...)
		out = append(out, checkQualityOwnership(fset, s)...)
		out = append(out, checkQualitySuppressions(fset, s)...)
		clones = append(clones, collectCloneFuncs(fset, s)...)
	}
	out = append(out, findClones(clones)...)
	return mergeQualityFindings(out)
}

// mergeQualityFindings keeps one finding per rule and key: build-tagged
// variants of a function share a key, and the largest value stands for it.
func mergeQualityFindings(in []qualityFinding) []qualityFinding {
	best := map[[2]string]qualityFinding{}
	for _, f := range in {
		k := [2]string{f.Rule, f.Key}
		if old, ok := best[k]; !ok || f.Value > old.Value {
			best[k] = f
		}
	}
	out := make([]qualityFinding, 0, len(best))
	for _, f := range best {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b qualityFinding) int {
		return cmp.Or(cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.Key, b.Key))
	})
	return out
}

// qualityVerdict compares findings with the baseline. failures are new or
// grown violations; stale are entries the code has paid down, which must be
// lowered or removed so the paid part cannot grow back.
type qualityVerdict struct {
	failures []string
	stale    []string
	updated  qualityBaseline
}

func judgeQuality(findings []qualityFinding, base qualityBaseline) qualityVerdict {
	allowed := map[[2]string]qualityEntry{}
	for _, e := range base.Allow {
		allowed[[2]string{e.Rule, e.Key}] = e
	}
	debt := map[[2]string]qualityEntry{}
	for _, e := range base.Debt {
		debt[[2]string{e.Rule, e.Key}] = e
	}
	var v qualityVerdict
	measured := map[[2]string]int{}
	used := map[[2]string]bool{}
	for _, f := range findings {
		k := [2]string{f.Rule, f.Key}
		if e, ok := allowed[k]; ok {
			used[k] = true
			if e.Value > 0 && f.Value > e.Value {
				v.failures = append(v.failures, fmt.Sprintf("[%s] allowed exception %s grew from %d to %d (%s)", f.Rule, f.Key, e.Value, f.Value, f.Where))
			}
			continue
		}
		measured[k] = f.Value
		e, ok := debt[k]
		switch {
		case !ok:
			v.failures = append(v.failures, fmt.Sprintf("[%s] new violation %s (%s)%s", f.Rule, f.Key, f.Where, valueNote(f)))
		case f.Value > e.Value:
			v.failures = append(v.failures, fmt.Sprintf("[%s] %s grew from %d to %d (%s); baselined debt may only shrink",
				f.Rule, f.Key, e.Value, f.Value, f.Where))
		case f.Value < e.Value:
			v.stale = append(v.stale, fmt.Sprintf("[%s] %s shrank from %d to %d: lower the baseline", f.Rule, f.Key, e.Value, f.Value))
		}
	}
	for _, e := range base.Debt {
		k := [2]string{e.Rule, e.Key}
		cur, ok := measured[k]
		switch {
		case !ok:
			v.stale = append(v.stale, fmt.Sprintf("[%s] %s is paid: remove it from the baseline", e.Rule, e.Key))
		case cur < e.Value:
			e.Value = cur
			v.updated.Debt = append(v.updated.Debt, e)
		default:
			v.updated.Debt = append(v.updated.Debt, e)
		}
	}
	for _, e := range base.Allow {
		// Linter exclusions live in .golangci.yml; make ratchet checks them.
		if !used[[2]string{e.Rule, e.Key}] && e.Rule != ruleLintExclusion {
			v.stale = append(v.stale, fmt.Sprintf("[%s] the exception for %s matches nothing: remove it", e.Rule, e.Key))
			continue
		}
		v.updated.Allow = append(v.updated.Allow, e)
	}
	return v
}

func valueNote(f qualityFinding) string {
	limits := map[string]int{ruleFileLines: maxFileLines, ruleFuncLines: maxFuncLines, ruleCyclomatic: maxCyclomatic, ruleCognitive: maxCognitive}
	if limit, ok := limits[f.Rule]; ok {
		return fmt.Sprintf(": %d, ceiling %d", f.Value, limit)
	}
	if f.Value > 0 {
		return fmt.Sprintf(": %d occurrence(s)", f.Value)
	}
	return ""
}

func loadQualitySources(t *testing.T, root string, fset *token.FileSet) []qualitySource {
	t.Helper()
	var out []qualitySource
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipRepoDir(root, p) {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(p) != ".go" {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, p, src, parser.ParseComments)
		if err != nil {
			return err
		}
		out = append(out, qualitySource{rel: filepath.ToSlash(rel), src: src, file: f})
		return nil
	})
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}
	return out
}

func readQualityBaseline(t *testing.T) qualityBaseline {
	t.Helper()
	base, err := parseQualityBaseline(qualityBaselinePath)
	if err != nil {
		t.Fatal(err)
	}
	return base
}

func parseQualityBaseline(name string) (qualityBaseline, error) {
	var base qualityBaseline
	raw, err := os.ReadFile(name)
	if err != nil {
		return base, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&base); err != nil {
		return base, fmt.Errorf("parse %s: %w", name, err)
	}
	for _, e := range slices.Concat(base.Debt, base.Allow) {
		if e.Rule == "" || e.Key == "" || e.Reason == "" {
			return base, fmt.Errorf("%s: every entry needs rule, key, reason and review_by: %+v", name, e)
		}
		if _, err := time.Parse(time.DateOnly, e.ReviewBy); err != nil {
			return base, fmt.Errorf("%s: [%s] %s: review_by must be a date: %w", name, e.Rule, e.Key, err)
		}
	}
	return base, nil
}

func writeQualityBaseline(t *testing.T, base qualityBaseline) {
	t.Helper()
	sortEntries := func(es []qualityEntry) {
		slices.SortFunc(es, func(a, b qualityEntry) int { return cmp.Or(cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.Key, b.Key)) })
	}
	sortEntries(base.Debt)
	sortEntries(base.Allow)
	raw, err := json.MarshalIndent(base, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(qualityBaselinePath, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestQualityGatesOnRepository(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	findings := measureQuality(fset, loadQualitySources(t, repoRootDir(t), fset))
	if *bootstrapQualityBaseline != "" {
		if _, err := os.Stat(qualityBaselinePath); err == nil {
			t.Fatalf("%s exists: bootstrapping would launder new violations into debt", qualityBaselinePath)
		}
		var base qualityBaseline
		for _, f := range findings {
			base.Debt = append(base.Debt, qualityEntry{f.Rule, f.Key, f.Value,
				"existing debt when the quality gates were added", *bootstrapQualityBaseline})
		}
		writeQualityBaseline(t, base)
		t.Logf("wrote %d debt entries to %s", len(base.Debt), qualityBaselinePath)
		return
	}
	base := readQualityBaseline(t)
	v := judgeQuality(findings, base)
	if n := overdue(base.Allow, time.Now()); n > 0 {
		t.Errorf("%d allow entries in %s are past review_by: remove each exception, or renew its reason and date", n, qualityBaselinePath)
	}

	if *updateQualityBaseline && len(v.stale) > 0 {
		writeQualityBaseline(t, v.updated)
		t.Logf("lowered or removed %d paid baseline entries in %s", len(v.stale), qualityBaselinePath)
		v.stale = nil
	}
	for _, f := range v.failures {
		t.Error(f)
	}
	for _, s := range v.stale {
		t.Errorf("%s (go test ./cmd/kode -run TestQualityGatesOnRepository -update-quality-baseline)", s)
	}
	if len(v.failures) > 0 {
		t.Log("fix the violation, or reuse the owning helper; a new exception goes in the allow list " +
			"of " + qualityBaselinePath + " with an architectural reason and a review date, never in debt")
	}
}

var errNoViolation = errors.New("gate reported nothing")

// TestQualityGatesRejectViolations proves each rule fires on a synthetic
// violation and stays quiet on the compliant form.
func TestQualityGatesRejectViolations(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, files map[string]string) []qualityFinding {
		t.Helper()
		fset := token.NewFileSet()
		var sources []qualitySource
		for rel, src := range files {
			f, err := parser.ParseFile(fset, rel, src, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			sources = append(sources, qualitySource{rel: rel, src: []byte(src), file: f})
		}
		return measureQuality(fset, sources)
	}
	has := func(fs []qualityFinding, rule, key string) error {
		for _, f := range fs {
			if f.Rule == rule && (key == "" || f.Key == key) {
				return nil
			}
		}
		return fmt.Errorf("%w: want [%s] %s in %v", errNoViolation, rule, key, fs)
	}
	lacks := func(fs []qualityFinding, rule string) error {
		for _, f := range fs {
			if f.Rule == rule {
				return fmt.Errorf("unexpected %v", f)
			}
		}
		return nil
	}

	ifChain := func(n int) string {
		var b strings.Builder
		b.WriteString("package p\n\nfunc f(x int) int {\n")
		for i := range n {
			fmt.Fprintf(&b, "\tif x == %d {\n\t\treturn %d\n\t}\n", i, i)
		}
		b.WriteString("\treturn 0\n}\n")
		return b.String()
	}
	nested := func(depth int) string {
		var b strings.Builder
		b.WriteString("package p\n\nfunc g(x int) int {\n")
		for range depth {
			b.WriteString("if x > 0 {\n")
		}
		b.WriteString("return x\n")
		for range depth {
			b.WriteString("}\n")
		}
		b.WriteString("return 0\n}\n")
		return b.String()
	}

	const clip = `(s string, n int) string {
	var b strings.Builder
	for _, r := range s {
		if r == '\n' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if runes := []rune(out); len(runes) > n {
		return string(runes[:n-1]) + "..."
	}
	return out
}
`
	cases := []struct {
		name  string
		files map[string]string
		check func([]qualityFinding) error
	}{
		{"file over the line ceiling", map[string]string{"internal/p/big.go": "package p\n" + strings.Repeat("\n", maxFileLines)},
			func(fs []qualityFinding) error { return has(fs, ruleFileLines, "internal/p/big.go") }},
		{"function over the line ceiling", map[string]string{"internal/p/long.go": "package p\n\nfunc long() {\n" + strings.Repeat("\t_ = 0\n", maxFuncLines) + "}\n"},
			func(fs []qualityFinding) error { return has(fs, ruleFuncLines, "internal/p:long") }},
		{"cyclomatic complexity over the ceiling", map[string]string{"internal/p/c.go": ifChain(maxCyclomatic)},
			func(fs []qualityFinding) error { return has(fs, ruleCyclomatic, "internal/p:f") }},
		{"cognitive complexity over the ceiling", map[string]string{"internal/p/n.go": nested(8)},
			func(fs []qualityFinding) error { return has(fs, ruleCognitive, "internal/p:g") }},
		{"small simple code passes the size rules", map[string]string{"internal/p/ok.go": ifChain(3)},
			func(fs []qualityFinding) error {
				return errors.Join(lacks(fs, ruleFileLines), lacks(fs, ruleFuncLines), lacks(fs, ruleCyclomatic), lacks(fs, ruleCognitive))
			}},
		{"clone across packages with renamed locals", map[string]string{
			"internal/a/a.go": "package a\n\nimport \"strings\"\n\nfunc clip" + clip,
			"internal/b/b.go": "package b\n\nimport \"strings\"\n\nfunc cut" + strings.NewReplacer("b.", "sb.", "var b", "var sb", "out", "res", "runes", "rs").Replace(clip),
		}, func(fs []qualityFinding) error { return has(fs, ruleClone, "internal/a:clip ~ internal/b:cut") }},
		{"repeated shape without a branch is not a clone", map[string]string{
			"internal/a/a.go": "package a\n\ntype T struct{ mu interface{ Lock(); Unlock() }; xs []int }\n\nfunc (t *T) All() []int {\n\tt.mu.Lock()\n\tdefer t.mu.Unlock()\n\tout := make([]int, len(t.xs))\n\tcopy(out, t.xs)\n\treturn out\n}\n",
			"internal/b/b.go": "package b\n\ntype T struct{ mu interface{ Lock(); Unlock() }; xs []int }\n\nfunc (t *T) All() []int {\n\tt.mu.Lock()\n\tdefer t.mu.Unlock()\n\tout := make([]int, len(t.xs))\n\tcopy(out, t.xs)\n\treturn out\n}\n",
		}, func(fs []qualityFinding) error { return lacks(fs, ruleClone) }},
		{"path containment by string outside pathguard", map[string]string{
			"internal/p/p.go": "package p\n\nimport (\n\t\"path/filepath\"\n\t\"strings\"\n)\n\nfunc inside(dir, p string) bool {\n\trel, err := filepath.Rel(dir, p)\n\treturn err == nil && rel != \"..\" && !strings.HasPrefix(rel, \"..\"+string(filepath.Separator))\n}\n",
		}, func(fs []qualityFinding) error { return has(fs, rulePathByString, "internal/p:inside") }},
		{"path containment inside pathguard is its home", map[string]string{
			"internal/pathguard/g.go": "package pathguard\n\nimport \"strings\"\n\nfunc in(rel string) bool { return rel != \"..\" && !strings.HasPrefix(rel, \"../\") }\n",
		}, func(fs []qualityFinding) error { return lacks(fs, rulePathByString) }},
		{"utf8 back-off loop outside textutil", map[string]string{
			"internal/p/t.go": "package p\n\nimport \"unicode/utf8\"\n\nfunc trunc(s string, n int) string {\n\tfor n > 0 && !utf8.RuneStart(s[n]) {\n\t\tn--\n\t}\n\treturn s[:n]\n}\n",
		}, func(fs []qualityFinding) error { return has(fs, ruleUTF8BackoffLoop, "internal/p:trunc") }},
		{"utf8 forward tail-cut loop outside textutil", map[string]string{
			"internal/p/t.go": "package p\n\nimport \"unicode/utf8\"\n\nfunc tail(s string, n int) string {\n\tstart := len(s) - n\n\tfor start < len(s) && !utf8.RuneStart(s[start]) {\n\t\tstart++\n\t}\n\treturn s[start:]\n}\n",
		}, func(fs []qualityFinding) error { return has(fs, ruleUTF8BackoffLoop, "internal/p:tail") }},
		{"utf8 back-off loop inside textutil is its home", map[string]string{
			"internal/textutil/t.go": "package textutil\n\nimport \"unicode/utf8\"\n\nfunc Trunc(s string, n int) string {\n\tfor n > 0 && !utf8.RuneStart(s[n]) {\n\t\tn--\n\t}\n\treturn s[:n]\n}\n",
		}, func(fs []qualityFinding) error { return lacks(fs, ruleUTF8BackoffLoop) }},
		{"linter switched off in a comment", map[string]string{
			"internal/p/p_test.go": "package p\n\nvar a = 1 //nolint:all // quicker\n\n// nolint\nvar b = 2\n",
		}, func(fs []qualityFinding) error {
			if len(fs) != 1 || fs[0].Rule != ruleLintSuppression || fs[0].Value != 2 {
				return fmt.Errorf("want 2 suppressions, got %v", fs)
			}
			return nil
		}},
		{"a comment that mentions nolint is not a suppression", map[string]string{
			"internal/p/p.go": "package p\n\n// The word nolint in a sentence.\nvar a = 1\n",
		}, func(fs []qualityFinding) error { return lacks(fs, ruleLintSuppression) }},
		{"ownership rules skip tests", map[string]string{
			"internal/p/p_test.go": "package p\n\nfunc bad(rel string) bool { return rel == \"..\" }\n",
		}, func(fs []qualityFinding) error { return lacks(fs, rulePathByString) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.check(run(t, tc.files)); err != nil {
				t.Fatal(err)
			}
		})
	}

}

// TestQualityBaselineJudge proves the baseline comparison: new and grown
// violations fail, shrunk and paid entries are stale, allowed ones pass, and
// the update lowers or drops entries without ever adding or raising one.
func TestQualityBaselineJudge(t *testing.T) {
	t.Parallel()

	findings := []qualityFinding{
		{ruleFuncLines, "internal/p:new", 200, "p.go:1"},
		{ruleFuncLines, "internal/p:grew", 300, "p.go:9"},
		{ruleFuncLines, "internal/p:shrank", 160, "p.go:20"},
		{ruleClone, "internal/a:x ~ internal/b:y", 0, "a.go:1 ~ b.go:1"},
		{ruleLintSuppression, "internal/p/p.go", 2, "p.go:3"},
	}
	base := qualityBaseline{
		Debt: []qualityEntry{
			{ruleFuncLines, "internal/p:grew", 250, "debt", "2027-01-01"},
			{ruleFuncLines, "internal/p:shrank", 170, "debt", "2027-01-01"},
			{ruleFuncLines, "internal/p:paid", 400, "debt", "2027-01-01"},
		},
		Allow: []qualityEntry{
			{ruleClone, "internal/a:x ~ internal/b:y", 0, "two protocols, one frame", "2027-01-01"},
			{ruleLintSuppression, "internal/p/p.go", 1, "platform type", "2027-01-01"},
			{ruleClone, "internal/a:gone ~ internal/b:gone", 0, "no longer there", "2027-01-01"},
		},
	}
	v := judgeQuality(findings, base)
	if len(v.failures) != 3 || !strings.Contains(v.failures[0], "internal/p:new") || !strings.Contains(v.failures[1], "grew from 250 to 300") ||
		!strings.Contains(v.failures[2], "allowed exception internal/p/p.go grew from 1 to 2") {
		t.Fatalf("failures = %q", v.failures)
	}
	if len(v.stale) != 3 || len(v.updated.Allow) != 2 {
		t.Fatalf("stale = %q, updated allow = %+v (an exception that matches nothing must go)", v.stale, v.updated.Allow)
	}
	// The update lowers and drops entries; it never adds the new one or raises the grown one.
	want := []qualityEntry{
		{ruleFuncLines, "internal/p:grew", 250, "debt", "2027-01-01"},
		{ruleFuncLines, "internal/p:shrank", 160, "debt", "2027-01-01"},
	}
	if !slices.Equal(v.updated.Debt, want) {
		t.Fatalf("updated debt = %+v, want %+v", v.updated.Debt, want)
	}
}

// TestQualityBaselineReviewDates proves that a review date must be a date and
// that it counts once it has passed.
func TestQualityBaselineReviewDates(t *testing.T) {
	t.Parallel()

	for date, ok := range map[string]bool{"2027-03-31": true, "": false, "whenever": false, "2027-13-01": false} {
		name := filepath.Join(t.TempDir(), "baseline.json")
		raw := fmt.Sprintf(`{"debt":[],"allow":[{"rule":"clone","key":"a ~ b","reason":"r","review_by":%q}]}`, date)
		if err := os.WriteFile(name, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := parseQualityBaseline(name); (err == nil) != ok {
			t.Errorf("review_by %q: err = %v, want accepted = %v", date, err, ok)
		}
	}
	entries := []qualityEntry{{ReviewBy: "2027-03-30"}, {ReviewBy: "2027-03-31"}, {ReviewBy: "2027-04-01"}}
	if n := overdue(entries, time.Date(2027, 3, 31, 12, 0, 0, 0, time.UTC)); n != 1 {
		t.Errorf("overdue = %d, want 1", n)
	}
}

// errorLedger is testdata/agent_error_ledger.json: each error class agents made
// here and the checks that catch it.
type errorLedger struct {
	About   string `json:"about"`
	Entries []struct {
		ID       string   `json:"id"`
		Class    string   `json:"class"`
		Examples []string `json:"examples"`
		Checks   []string `json:"checks"`
	} `json:"entries"`
	Unchecked []struct {
		Class  string `json:"class"`
		Reason string `json:"reason"`
	} `json:"unchecked"`
}

func readErrorLedger(path string) (errorLedger, error) {
	var l errorLedger
	raw, err := os.ReadFile(path)
	if err != nil {
		return l, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return l, fmt.Errorf("parse %s: %w", path, err)
	}
	return l, nil
}

// TestQualityRulesTraceToLedger keeps checks and the error ledger in step:
// every check answers a recorded error class with real examples, every check
// the ledger names exists, and the checks that run outside this file are
// still wired into make check.
func TestQualityRulesTraceToLedger(t *testing.T) {
	t.Parallel()

	ledger, err := readErrorLedger(errorLedgerPath)
	if err != nil {
		t.Fatal(err)
	}

	known := map[string]bool{
		ruleFileLines: true, ruleFuncLines: true, ruleCyclomatic: true, ruleCognitive: true,
		ruleClone: true, rulePathByString: true, ruleUTF8BackoffLoop: true,
		ruleLintSuppression: true, "ratchet": true, "review-date": true, "tree-unchanged": true,
		"deadcode": true, "unparam": true,
		"prompt-budget": true, "binary-budget": true, "touched-coverage": true, "browser-test-schemes": true,
	}
	traced := map[string]bool{}
	for _, e := range ledger.Entries {
		if e.ID == "" || e.Class == "" || len(e.Examples) == 0 || len(e.Checks) == 0 {
			t.Errorf("ledger entry %q needs an id, a class, examples and checks", e.ID)
		}
		for _, c := range e.Checks {
			if !known[c] {
				t.Errorf("ledger entry %s names check %q, which does not exist", e.ID, c)
			}
			traced[c] = true
		}
	}
	for c := range known {
		if !traced[c] {
			t.Errorf("check %q has no error class in %s", c, errorLedgerPath)
		}
	}
	for _, u := range ledger.Unchecked {
		if u.Class == "" || u.Reason == "" {
			t.Errorf("unchecked ledger entry needs a class and a reason: %+v", u)
		}
	}

	root := repoRootDir(t)
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var checkTargets []string
	for line := range strings.SplitSeq(read("Makefile"), "\n") {
		if deps, ok := strings.CutPrefix(line, "check:"); ok {
			checkTargets = strings.Fields(deps)
		}
	}
	for _, target := range []string{"deadcode", "binary-budget", "ratchet"} {
		if !slices.Contains(checkTargets, target) {
			t.Errorf("Makefile: check %q is in the ledger but make check no longer runs it (check: %v)", target, checkTargets)
		}
	}
	wired := []struct{ file, want, check string }{
		{".golangci.yml", "\n    - unparam\n", "unparam"},
		{".github/workflows/ci.yml", "make touched-coverage", "touched-coverage"},
		{".github/workflows/ci.yml", "make check BASE=HEAD^1", "ratchet"},
		{".github/workflows/ci.yml", "run: git diff --exit-code", "tree-unchanged"},
		{"cmd/kode/budget_gate_test.go", "func TestPromptSurfaceBudget(", "prompt-budget"},
	}
	for _, w := range wired {
		if !strings.Contains(read(w.file), w.want) {
			t.Errorf("%s: check %q is in the ledger but no longer wired (want %q)", w.file, w.check, w.want)
		}
	}
}
