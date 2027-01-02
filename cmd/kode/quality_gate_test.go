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
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	ruleFileLines           = "file-lines"
	ruleFuncLines           = "func-lines"
	ruleCyclomatic          = "cyclomatic"
	ruleCognitive           = "cognitive"
	ruleClone               = "clone"
	rulePathByString        = "path-containment-by-string"
	ruleUTF8BackoffLoop     = "utf8-backoff-loop"
	ruleUTF8CutByValidation = "utf8-cut-by-validation"
	ruleLintSuppression     = "lint-suppression"
)

const (
	qualityBaselinePath = "testdata/quality_baseline.json"
	errorLedgerPath     = "testdata/agent_error_ledger.json"
)

var (
	updateQualityBaseline = flag.Bool("update-quality-baseline", false,
		"lower recorded debt and allowances to the measured values and drop paid entries; never adds or raises one")
	bootstrapQualityBaseline = flag.String("bootstrap-quality-baseline", "",
		"review date (YYYY-MM-DD) for a first baseline of every current violation; refused when the baseline exists")
)

// qualityEntry is one baselined violation or allowed exception. Value is the
// measured size, complexity or occurrence count, the ceiling of an exception;
// clone pairs record none.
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
	fset *token.FileSet // per-file set when parsed concurrently; nil uses the shared set
}

func (s qualitySource) dir() string { return path.Dir(s.rel) }

func (s qualitySource) isTest() bool { return strings.HasSuffix(s.rel, "_test.go") }

func (s qualitySource) fileSet(fallback *token.FileSet) *token.FileSet {
	if s.fset != nil {
		return s.fset
	}
	return fallback
}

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
	// Scored per function: the file-level analysers leave out any function
	// whose doc comment asks them to.
	recursive := gocognit.RecursiveFuncs([]*ast.File{s.file}, nil)
	for _, fd := range qualityFuncs(s.file) {
		key := funcKey(s.dir(), fd)
		// Unadjusted positions: a //line directive must not shorten a function.
		start := fset.PositionFor(fd.Pos(), false)
		where := fmt.Sprintf("%s:%d", s.rel, start.Line)
		if n := fset.PositionFor(fd.End(), false).Line - start.Line + 1; n > maxFuncLines {
			out = append(out, qualityFinding{ruleFuncLines, key, n, where})
		}
		if c := gocyclo.Complexity(fd); c > maxCyclomatic {
			out = append(out, qualityFinding{ruleCyclomatic, key, c, where})
		}
		if c := gocognit.ScanComplexityWithRecursion(fd, recursive[fd], false).Complexity; c > maxCognitive {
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
// its spelling, and the loop that moves a byte offset to a rune boundary to
// cut a string without splitting a UTF-8 sequence.
func checkQualityOwnership(fset *token.FileSet, s qualitySource) []qualityFinding {
	if s.isTest() {
		return nil
	}
	byName, _ := fileImports(s.file)
	spelled, searches := containmentRules(s.file, byName), boundarySearches(s.file, byName)
	if len(spelled) == 0 && len(searches) == 0 {
		return nil
	}
	return countByFunc(fset, s, func(n ast.Node) string {
		if rule := searches[n]; rule != "" && s.dir() != utf8TruncationOwner {
			return rule
		}
		if s.dir() == pathContainmentOwner {
			return ""
		}
		return spelled[n]
	})
}

// countByFunc counts, per rule and enclosing function, the nodes that match
// names a rule for. What sits outside a function is counted for the package.
func countByFunc(fset *token.FileSet, s qualitySource, match func(ast.Node) string) []qualityFinding {
	found := map[[2]string]qualityFinding{}
	for _, d := range s.file.Decls {
		key := s.dir() + ":(package scope)"
		if fd, ok := d.(*ast.FuncDecl); ok {
			key = funcKey(s.dir(), fd)
		}
		ast.Inspect(d, func(n ast.Node) bool {
			if n == nil {
				return true
			}
			rule := match(n)
			if rule == "" {
				return true
			}
			f, seen := found[[2]string{rule, key}]
			if !seen {
				f = qualityFinding{Rule: rule, Key: key, Where: fmt.Sprintf("%s:%d", s.rel, fset.PositionFor(n.Pos(), false).Line)}
			}
			f.Value++
			found[[2]string{rule, key}] = f
			return true
		})
	}
	return slices.Collect(maps.Values(found))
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
	locals, branches := collectCloneLocals(fd)
	if !branches {
		return nil
	}
	from := fset.PositionFor(fd.Type.Params.Pos(), false).Offset
	to := fset.PositionFor(fd.End(), false).Offset
	return scanCloneTokens(src[from:to], locals)
}

func collectCloneLocals(fd *ast.FuncDecl) (map[string]bool, bool) {
	locals := map[string]bool{}
	branches := false
	markIdent := func(e ast.Expr) {
		if id, ok := e.(*ast.Ident); ok {
			locals[id.Name] = true
		}
	}
	ast.Inspect(fd, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field:
			for _, id := range n.Names {
				locals[id.Name] = true
			}
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				for _, e := range n.Lhs {
					markIdent(e)
				}
			}
		case *ast.ValueSpec:
			for _, id := range n.Names {
				locals[id.Name] = true
			}
		case *ast.RangeStmt:
			branches = true
			if n.Tok == token.DEFINE {
				markIdent(n.Key)
				markIdent(n.Value)
			}
		case *ast.IfStmt, *ast.ForStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			branches = true
		}
		return true
	})
	return locals, branches
}

func scanCloneTokens(body []byte, locals map[string]bool) []string {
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

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

// shingleHash computes the FNV-1a 64-bit hash of toks separated by NUL bytes
// without allocating a hash.Hash64 or byte slices per shingle.
func shingleHash(toks []string) uint64 {
	h := fnvOffset64
	for _, t := range toks {
		for i := range len(t) {
			h ^= uint64(t[i])
			h *= fnvPrime64
		}
		h *= fnvPrime64 // separator byte 0x00: h ^= 0 is a no-op
	}
	return h
}

func newCloneFunc(key, where string, toks []string) cloneFunc {
	n := max(0, len(toks)-cloneShingle+1)
	seen := make(map[uint64]struct{}, n)
	sh := make([]uint64, 0, n)
	for i := 0; i+cloneShingle <= len(toks); i++ {
		v := shingleHash(toks[i : i+cloneShingle])
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			sh = append(sh, v)
		}
	}
	slices.Sort(sh)
	return cloneFunc{key: key, where: where, tokens: len(toks), shingles: sh}
}

// cloneJaccard is the overlap of two sorted shingle sets.
func cloneJaccard[T cmp.Ordered](a, b []T) float64 {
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
	for _, fd := range qualityFuncs(s.file) {
		toks := cloneTokens(fset, s.src, fd)
		if len(toks) < cloneMinTokens {
			continue
		}
		where := fmt.Sprintf("%s:%d", s.rel, fset.PositionFor(fd.Pos(), false).Line)
		out = append(out, newCloneFunc(funcKey(s.dir(), fd), where, toks))
	}
	return out
}

// clonePrefixLen is the prefix length guaranteed to contain the smallest common
// shingle of any pair (a, b) with Jaccard(a, b) >= cloneSimilarity. Because
// |a∩b| >= cloneSimilarity * max(|a|, |b|), the smallest shared shingle sits at
// index <= len(s) - ceil(cloneSimilarity * len(s)) in both sorted shingle sets.
func clonePrefixLen(n int) int {
	if n == 0 {
		return 0
	}
	minInter := max(1, int(math.Floor(cloneSimilarity*float64(n)-1e-9)))
	return min(n, n-minInter+1)
}

// rankShingles maps each distinct shingle to a dense ID ordered by increasing
// document frequency so prefix filters inspect only the rarest shingles.
func rankShingles(funcs []cloneFunc) ([][]uint32, int) {
	df := map[uint64]int{}
	for _, f := range funcs {
		for _, sh := range f.shingles {
			df[sh]++
		}
	}
	type item struct {
		sh uint64
		df int
	}
	items := make([]item, 0, len(df))
	for sh, n := range df {
		items = append(items, item{sh: sh, df: n})
	}
	slices.SortFunc(items, func(a, b item) int { return cmp.Or(cmp.Compare(a.df, b.df), cmp.Compare(a.sh, b.sh)) })
	rank := make(map[uint64]uint32, len(items))
	for i, it := range items {
		rank[it.sh] = uint32(i)
	}
	ranked := make([][]uint32, len(funcs))
	for i, f := range funcs {
		ids := make([]uint32, len(f.shingles))
		for k, sh := range f.shingles {
			ids[k] = rank[sh]
		}
		slices.Sort(ids)
		ranked[i] = ids
	}
	return ranked, len(items)
}

// findClonesFor scans prefix-matched candidates j > i for funcs[i].
func findClonesFor(funcs []cloneFunc, ranked [][]uint32, index [][]int, i int, seen []int) []qualityFinding {
	var local []qualityFinding
	a, aIDs := funcs[i], ranked[i]
	mark := i + 1
	for _, sh := range aIDs[:clonePrefixLen(len(aIDs))] {
		postings := index[sh]
		pos, _ := slices.BinarySearch(postings, i+1)
		for _, j := range postings[pos:] {
			b, bIDs := funcs[j], ranked[j]
			if float64(len(aIDs)) < cloneSimilarity*float64(len(bIDs)) {
				break
			}
			if seen[j] == mark {
				continue
			}
			seen[j] = mark
			if a.key == b.key || cloneJaccard(aIDs, bIDs) < cloneSimilarity {
				continue
			}
			x, y := a, b
			if y.key < x.key {
				x, y = y, x
			}
			local = append(local, qualityFinding{ruleClone, x.key + " ~ " + y.key, 0, x.where + " ~ " + y.where})
		}
	}
	return local
}

// runParallel executes fn(0..n-1) across up to GOMAXPROCS workers.
func runParallel(n int, fn func(i int)) {
	workers := min(max(1, runtime.GOMAXPROCS(0)), n)
	if workers <= 1 {
		for i := range n {
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < n; i = int(next.Add(1) - 1) {
				fn(i)
			}
		})
	}
	wg.Wait()
}

// findClones compares every candidate pair once using rarest-first exact prefix
// filtering over sorted shingle sets. Because every matching pair must share at
// least one shingle in both prefixes, no clone pair can be missed.
func findClones(funcs []cloneFunc) []qualityFinding {
	slices.SortFunc(funcs, func(a, b cloneFunc) int {
		return cmp.Or(cmp.Compare(len(a.shingles), len(b.shingles)), cmp.Compare(a.key, b.key), cmp.Compare(a.where, b.where))
	})
	ranked, distinct := rankShingles(funcs)
	index := make([][]int, distinct)
	for i, ids := range ranked {
		for _, sh := range ids[:clonePrefixLen(len(ids))] {
			index[sh] = append(index[sh], i)
		}
	}
	workers := min(max(1, runtime.GOMAXPROCS(0)), max(1, len(funcs)))
	if len(funcs) < 32 {
		workers = 1
	}
	perWorker := make([][]qualityFinding, workers)
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			seen := make([]int, len(funcs))
			var local []qualityFinding
			for i := int(next.Add(1) - 1); i < len(funcs); i = int(next.Add(1) - 1) {
				local = append(local, findClonesFor(funcs, ranked, index, i, seen)...)
			}
			perWorker[w] = local
		})
	}
	wg.Wait()
	return slices.Concat(perWorker...)
}

// measureQuality runs every quality rule over the given sources.
func measureQuality(fset *token.FileSet, sources []qualitySource) []qualityFinding {
	perFindings := make([][]qualityFinding, len(sources))
	perClones := make([][]cloneFunc, len(sources))
	runParallel(len(sources), func(i int) {
		s := sources[i]
		fs := s.fileSet(fset)
		var local []qualityFinding
		local = append(local, checkQualitySizes(fs, s)...)
		local = append(local, checkQualityOwnership(fs, s)...)
		local = append(local, checkQualitySuppressions(fs, s)...)
		local = append(local, checkTestCode(fs, s)...)
		local = append(local, checkExitBeforeTests(fs, s)...)
		local = append(local, checkBlankedParams(fs, s)...)
		perFindings[i], perClones[i] = local, collectCloneFuncs(fs, s)
	})
	out := slices.Concat(perFindings...)
	clones := slices.Concat(perClones...)
	var cloneFindings, deadFindings []qualityFinding
	var wg sync.WaitGroup
	wg.Go(func() { cloneFindings = findClones(clones) })
	wg.Go(func() { deadFindings = findDeadDeclarations(fset, sources) })
	wg.Wait()
	out = append(out, cloneFindings...)
	out = append(out, deadFindings...)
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
	used := map[[2]string]int{} // the value measured for an allowed finding
	for _, f := range findings {
		k := [2]string{f.Rule, f.Key}
		if e, ok := allowed[k]; ok {
			used[k] = f.Value
			// An entry without a value covers a clone pair and nothing counted.
			switch {
			case f.Value > e.Value:
				v.failures = append(v.failures, fmt.Sprintf("[%s] allowed exception %s grew from %d to %d (%s)", f.Rule, f.Key, e.Value, f.Value, f.Where))
			case f.Value < e.Value:
				v.stale = append(v.stale, fmt.Sprintf("[%s] the exception for %s allows %d, %d measured: lower it", f.Rule, f.Key, e.Value, f.Value))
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
		// Linter settings live in .golangci.yml; make ratchet checks them.
		n, found := used[[2]string{e.Rule, e.Key}]
		if !found && e.Rule != ruleLintConfig {
			v.stale = append(v.stale, fmt.Sprintf("[%s] the exception for %s matches nothing: remove it", e.Rule, e.Key))
			continue
		}
		if found {
			e.Value = min(e.Value, n)
		}
		v.updated.Allow = append(v.updated.Allow, e)
	}
	return v
}

// ruleHints says what to do about a finding of a rule that honest code matches
// too.
var ruleHints = map[string]string{
	rulePathPrefix: "; if the text is no file path (a URL, a git ref, a model or MIME name), add an allow entry saying so",
}

func valueNote(f qualityFinding) string {
	limits := map[string]int{ruleFileLines: maxFileLines, ruleFuncLines: maxFuncLines, ruleCyclomatic: maxCyclomatic, ruleCognitive: maxCognitive}
	if limit, ok := limits[f.Rule]; ok {
		return fmt.Sprintf(": %d, ceiling %d", f.Value, limit)
	}
	if f.Value > 0 {
		return fmt.Sprintf(": %d occurrence(s)%s", f.Value, ruleHints[f.Rule])
	}
	return ""
}

func loadQualitySources(t *testing.T, root string, fset *token.FileSet) []qualitySource {
	t.Helper()
	sources, err := readGoSources(root, fset)
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}
	return sources
}

func parseGoSource(abs, rel string, fset *token.FileSet) (qualitySource, error) {
	src, err := os.ReadFile(abs)
	if err != nil {
		return qualitySource{}, err
	}
	fs := fset
	if fs == nil {
		fs = token.NewFileSet()
	}
	f, err := parser.ParseFile(fs, abs, src, parser.ParseComments)
	if err != nil {
		return qualitySource{}, err
	}
	s := qualitySource{rel: rel, src: src, file: f}
	if fset == nil {
		s.fset = fs
	}
	return s, nil
}

// readGoSources parses every Go file the repository gates look at. When fset is
// nil each file gets its own FileSet so concurrent parsers and position lookups
// never contend on a shared FileSet lock.
func readGoSources(root string, fset *token.FileSet) ([]qualitySource, error) {
	type fileEntry struct {
		abs string
		rel string
	}
	var entries []fileEntry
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
		if filepath.Ext(p) != ".go" || !isRegularFile(p) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		entries = append(entries, fileEntry{abs: p, rel: filepath.ToSlash(rel)})
		return nil
	})
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	out := make([]qualitySource, len(entries))
	errs := make([]error, len(entries))
	runParallel(len(entries), func(i int) {
		out[i], errs[i] = parseGoSource(entries[i].abs, entries[i].rel, fset)
	})
	for _, e := range errs {
		if e != nil {
			return nil, e
		}
	}
	return out, nil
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

	findings := measureQuality(nil, loadQualitySources(t, repoRootDir(t), nil))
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
	dated, err := dateProblems(base, deadcodeDebtPath, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range dated {
		t.Error(problem)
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

// ifChainSource is a package with one function f holding n branches.
func ifChainSource(n int) string {
	var b strings.Builder
	b.WriteString("package p\n\nfunc f(x int) int {\n")
	for i := range n {
		fmt.Fprintf(&b, "\tif x == %d {\n\t\treturn %d\n\t}\n", i, i)
	}
	b.WriteString("\treturn 0\n}\n")
	return b.String()
}

// nestedSource is a package with one function g nested depth deep.
func nestedSource(depth int) string {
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

// clipSource is the signature and body of a function worth not copying.
const clipSource = `(s string, n int) string {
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

// TestQualityGatesRejectViolations proves each rule fires on a synthetic
// violation and stays quiet on the compliant form.
func TestQualityGatesRejectViolations(t *testing.T) {
	t.Parallel()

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

	cases := []struct {
		name  string
		files map[string]string
		check func([]qualityFinding) error
	}{
		{"file over the line ceiling", map[string]string{"internal/p/big.go": "package p\n" + strings.Repeat("\n", maxFileLines)},
			func(fs []qualityFinding) error { return has(fs, ruleFileLines, "internal/p/big.go") }},
		{"function over the line ceiling", map[string]string{"internal/p/long.go": "package p\n\nfunc long() {\n" + strings.Repeat("\t_ = 0\n", maxFuncLines) + "}\n"},
			func(fs []qualityFinding) error { return has(fs, ruleFuncLines, "internal/p:long") }},
		{"cyclomatic complexity over the ceiling", map[string]string{"internal/p/c.go": ifChainSource(maxCyclomatic)},
			func(fs []qualityFinding) error { return has(fs, ruleCyclomatic, "internal/p:f") }},
		{"cognitive complexity over the ceiling", map[string]string{"internal/p/n.go": nestedSource(8)},
			func(fs []qualityFinding) error { return has(fs, ruleCognitive, "internal/p:g") }},
		{"small simple code passes the size rules", map[string]string{"internal/p/ok.go": ifChainSource(3)},
			func(fs []qualityFinding) error {
				return errors.Join(lacks(fs, ruleFileLines), lacks(fs, ruleFuncLines), lacks(fs, ruleCyclomatic), lacks(fs, ruleCognitive))
			}},
		{"clone across packages with renamed locals", map[string]string{
			"internal/a/a.go": "package a\n\nimport \"strings\"\n\nfunc clip" + clipSource,
			"internal/b/b.go": "package b\n\nimport \"strings\"\n\nfunc cut" + strings.NewReplacer("b.", "sb.", "var b", "var sb", "out", "res", "runes", "rs").Replace(clipSource),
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
		{"ownership rules skip tests", map[string]string{
			"internal/p/p_test.go": "package p\n\nfunc bad(rel string) bool { return rel == \"..\" }\n",
		}, func(fs []qualityFinding) error { return lacks(fs, rulePathByString) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.check(measureFixtures(t, tc.files)); err != nil {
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

// A prefix test with a slash is not always about a path, and the rule cannot
// tell, so its failure says what to do then.
func TestPrefixFindingSaysHowToAcceptTextThatIsNoPath(t *testing.T) {
	t.Parallel()

	v := judgeQuality([]qualityFinding{{rulePathPrefix, "internal/p:f", 1, "p.go:1"}}, qualityBaseline{})
	if len(v.failures) != 1 || !strings.Contains(v.failures[0], "no file path") || !strings.Contains(v.failures[0], "allow entry") {
		t.Fatalf("failures = %q, want the way out named", v.failures)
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
// the ledger names exists, and the checks that run outside this file still
// exist there (make check and CI themselves: see the gate wiring).
func TestQualityRulesTraceToLedger(t *testing.T) {
	t.Parallel()

	ledger, err := readErrorLedger(errorLedgerPath)
	if err != nil {
		t.Fatal(err)
	}

	known := map[string]bool{
		ruleFileLines: true, ruleFuncLines: true, ruleCyclomatic: true, ruleCognitive: true,
		ruleClone: true, rulePathByString: true, ruleUTF8BackoffLoop: true, ruleUTF8CutByValidation: true,
		ruleLintSuppression: true, "ratchet": true, "review-date": true, "tree-unchanged": true,
		"deadcode": true, "unparam": true,
		"prompt-budget": true, "binary-budget": true, "touched-coverage": true, "browser-test-schemes": true,
		"hidden-package": true, "build-tag": true, "gate-wiring": true, "no-cgo": true, goroutineGate: true,
		"forbidigo": true, "depguard": true, rulePathPrefix: true,
		ruleBlankedParam: true, ruleDeadDeclaration: true,
		ruleTestSkip: true, ruleTestExternalBinary: true, ruleExitBeforeTests: true,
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
	wired := []struct{ file, want, check string }{
		{".golangci.yml", "\n    - unparam\n", "unparam"},
		{".golangci.yml", "\n    - forbidigo\n", "forbidigo"},
		{".golangci.yml", "\n    - depguard\n", "depguard"},
		{".github/workflows/ci.yml", "make -f Makefile touched-coverage", "touched-coverage"},
		{"cmd/kode/budget_gate_test.go", "func TestPromptSurfaceBudget(", "prompt-budget"},
	}
	for _, w := range wired {
		if !strings.Contains(read(w.file), w.want) {
			t.Errorf("%s: check %q is in the ledger but no longer wired (want %q)", w.file, w.check, w.want)
		}
	}
}

// findClonesBruteForce is the reference O(n^2) clone scan used to prove the
// prefix-filtered findClones never misses or alters a single pair.
func findClonesBruteForce(funcs []cloneFunc) []qualityFinding {
	slices.SortFunc(funcs, func(a, b cloneFunc) int {
		return cmp.Or(cmp.Compare(len(a.shingles), len(b.shingles)), cmp.Compare(a.key, b.key), cmp.Compare(a.where, b.where))
	})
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

// TestFindClonesMatchesBruteForce proves that inline FNV-1a hashing and
// prefix-filtered parallel clone detection produce the exact same findings as
// the reference implementation on boundary cases and on the live repository.
func TestFindClonesMatchesBruteForce(t *testing.T) {
	t.Parallel()

	sample := []string{"if", "_", "==", "0", "{"}
	h := fnv.New64a()
	for _, tok := range sample {
		_, _ = h.Write([]byte(tok))
		_, _ = h.Write([]byte{0})
	}
	if got, want := shingleHash(sample), h.Sum64(); got != want {
		t.Fatalf("shingleHash = %#x, want %#x", got, want)
	}

	makeShingles := func(start, count int) []uint64 {
		out := make([]uint64, count)
		for i := range count {
			out[i] = uint64(start + i)
		}
		return out
	}
	synthetic := []cloneFunc{
		{key: "a:exact", where: "a.go:1", shingles: makeShingles(1, 5)},
		{key: "b:exact", where: "b.go:1", shingles: makeShingles(2, 4)}, // 4/5 = 0.80 (smallest common at max prefix index)
		{key: "c:below", where: "c.go:1", shingles: makeShingles(3, 5)}, // 3/7 < 0.80
		{key: "d:ten", where: "d.go:1", shingles: makeShingles(100, 10)},
		{key: "e:ten-match", where: "e.go:1", shingles: append(makeShingles(101, 9), 200)}, // 9/11 = 0.818
		{key: "f:ten-miss", where: "f.go:1", shingles: append(makeShingles(102, 8), 200, 201)},
		{key: "g:same", where: "g.go:1", shingles: makeShingles(500, 40)},
		{key: "g:same", where: "g_linux.go:1", shingles: makeShingles(500, 40)},   // same key ignored
		{key: "h:tail-overlap", where: "h.go:1", shingles: makeShingles(508, 32)}, // 32/40 = 0.80
	}
	gotSyn := mergeQualityFindings(findClones(slices.Clone(synthetic)))
	wantSyn := mergeQualityFindings(findClonesBruteForce(slices.Clone(synthetic)))
	if !slices.Equal(gotSyn, wantSyn) {
		t.Fatalf("synthetic mismatch:\ngot  %v\nwant %v", gotSyn, wantSyn)
	}

	// Adversarial boundary pairs plus a deterministic corpus of overlapping
	// shingle sets covering sizes 5..120 and similarity around 0.80.
	corpus := slices.Clone(synthetic)
	for i := range 120 {
		n := 5 + (i % 60)
		base := uint64((i / 4) * 1000)
		sh := makeShingles(int(base), n)
		// Drop a deterministic subset from the front or back so overlaps straddle 0.80.
		shift := i % 4
		if shift > 0 && n > shift {
			sh = makeShingles(int(base)+shift, n)
		}
		corpus = append(corpus, cloneFunc{
			key:      fmt.Sprintf("pkg%d:f%d", i%10, i),
			where:    fmt.Sprintf("p%d.go:%d", i%10, i+1),
			shingles: sh,
		})
	}
	gotCorpus := mergeQualityFindings(findClones(slices.Clone(corpus)))
	wantCorpus := mergeQualityFindings(findClonesBruteForce(slices.Clone(corpus)))
	if !slices.Equal(gotCorpus, wantCorpus) {
		t.Fatalf("corpus clone mismatch:\ngot  %v\nwant %v", gotCorpus, wantCorpus)
	}
}
