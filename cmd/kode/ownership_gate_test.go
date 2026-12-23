package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Rules about logic that has an owning package.

const rulePathPrefix = "path-prefix-by-string"

// searchesRuneBoundary reports a loop that looks for a UTF-8 boundary by hand:
// its condition asks unicode/utf8 about the bytes or tests them against the
// continuation bits, or its body stops the loop where a rune starts or ends.
func searchesRuneBoundary(loop ast.Node, byName map[string]string, values namedValues) bool {
	switch loop := loop.(type) {
	case *ast.ForStmt:
		return loop.Cond != nil && conditionSeeksBoundary(loop.Cond, byName, values) || bodySeeksBoundary(loop.Body, byName, values)
	case *ast.RangeStmt:
		return bodySeeksBoundary(loop.Body, byName, values)
	}
	return false
}

// boundarySearches names the rule each node of a file breaks by cutting text at
// a rune boundary itself: a loop that searches for one, a function that returns
// the test such a loop is built on, or a cut by bytes cleaned up by validation.
func boundarySearches(file *ast.File, byName map[string]string) map[ast.Node]string {
	found := map[ast.Node]string{}
	for _, d := range file.Decls {
		values, texts := valuesIn(file, d), stringNames(d)
		ast.Inspect(d, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ForStmt, *ast.RangeStmt:
				if searchesRuneBoundary(n, byName, values) || searchesUpToBudget(n, byName, texts) {
					found[n] = ruleUTF8BackoffLoop
				}
			case *ast.ReturnStmt:
				if len(n.Results) == 1 && isContinuationTest(n.Results[0], byName) {
					found[n] = ruleUTF8BackoffLoop
				}
			case *ast.CallExpr:
				if isValidatedCut(n, byName, values) {
					found[n] = ruleUTF8CutByValidation
				}
			}
			return true
		})
	}
	return found
}

// isContinuationTest reports the test of whether a byte starts a rune: moved
// into a function, it takes the search out of the loop's sight.
func isContinuationTest(e ast.Expr, byName map[string]string) bool {
	e = ast.Unparen(e)
	if not, ok := e.(*ast.UnaryExpr); ok && not.Op == token.NOT {
		e = ast.Unparen(not.X)
	}
	switch e := e.(type) {
	case *ast.CallExpr:
		pkg, name, ok := importedRef(e.Fun, byName)
		return ok && pkg == "unicode/utf8" && name == "RuneStart"
	case *ast.BinaryExpr:
		if e.Op != token.EQL && e.Op != token.NEQ {
			return false
		}
		mask, ok := ast.Unparen(e.X).(*ast.BinaryExpr)
		return shiftsToContinuationBits(e) ||
			ok && mask.Op == token.AND && (isNumber(mask.X, 0xC0) || isNumber(mask.Y, 0xC0)) && isNumber(e.Y, 0x80)
	}
	return false
}

// isValidatedCut reports ToValidUTF8 dropping the partial rune that a cut by
// bytes left behind, which textutil does.
func isValidatedCut(call *ast.CallExpr, byName map[string]string, values namedValues) bool {
	pkg, name, ok := importedRef(call.Fun, byName)
	if !ok || name != "ToValidUTF8" || pkg != "strings" && pkg != "bytes" || len(call.Args) != 2 {
		return false
	}
	lit, literal := call.Args[1].(*ast.BasicLit)
	none, named := call.Args[1].(*ast.Ident)
	return (literal && lit.Value == `""` || named && none.Name == "nil") &&
		values.any(call.Args[0], func(e ast.Expr) bool { _, cut := e.(*ast.SliceExpr); return cut })
}

// stringNames are the names a declaration gives the type string.
func stringNames(d ast.Decl) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(d, func(n ast.Node) bool {
		var ids []*ast.Ident
		var typ ast.Expr
		switch n := n.(type) {
		case *ast.Field:
			ids, typ = n.Names, n.Type
		case *ast.ValueSpec:
			ids, typ = n.Names, n.Type
		}
		if t, ok := typ.(*ast.Ident); ok && t.Name == "string" {
			for _, id := range ids {
				names[id.Name] = true
			}
		}
		return true
	})
	return names
}

// runeSizes are the names a loop body gives the size of a decoded rune.
func runeSizes(body *ast.BlockStmt, byName map[string]string) map[string]bool {
	sizes := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		a, ok := n.(*ast.AssignStmt)
		if !ok || len(a.Lhs) != 2 || len(a.Rhs) != 1 {
			return true
		}
		call, isCall := a.Rhs[0].(*ast.CallExpr)
		size, isName := a.Lhs[1].(*ast.Ident)
		if !isCall || !isName || size.Name == "_" {
			return true
		}
		if pkg, name, ok := importedRef(call.Fun, byName); ok && pkg == "unicode/utf8" && strings.HasPrefix(name, "Decode") {
			sizes[size.Name] = true
		}
		return true
	})
	return sizes
}

// holdsRuneSize reports an expression with the size of a rune in it.
func holdsRuneSize(e ast.Expr, byName map[string]string, sizes map[string]bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			found = found || sizes[n.Name]
		case *ast.CallExpr:
			pkg, name, ok := importedRef(n.Fun, byName)
			found = found || ok && pkg == "unicode/utf8" && name == "RuneLen"
		}
		return !found
	})
	return found
}

// isBudget reports the other side of a comparison that limits bytes. A number up
// to utf8.UTFMax asks how wide a rune is, and a length guards the end.
func isBudget(e ast.Expr) bool {
	if call, ok := e.(*ast.CallExpr); ok {
		id, named := call.Fun.(*ast.Ident)
		return !named || id.Name != "len"
	}
	lit, ok := e.(*ast.BasicLit)
	return !ok || len(lit.Value) != 1 || lit.Value > "4"
}

// stopsAtBudget reports a loop body that leaves once something measured passes a
// bound: a comparison of order guards the way out.
func stopsAtBudget(body *ast.BlockStmt, measured func(ast.Expr) bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			return false
		case *ast.IfStmt:
			c, ok := ast.Unparen(n.Cond).(*ast.BinaryExpr)
			if ok && slices.Contains([]token.Token{token.LSS, token.GTR, token.LEQ, token.GEQ}, c.Op) && leavesLoop(n.Body) {
				found = found || measured(c.X) && isBudget(c.Y) || measured(c.Y) && isBudget(c.X)
			}
		}
		return !found
	})
	return found
}

// searchesUpToBudget reports a loop that walks the runes of a text until they
// pass a budget of bytes: ranging over a string by its rune starts, or adding up
// the sizes unicode/utf8 gives.
func searchesUpToBudget(loop ast.Node, byName map[string]string, texts map[string]bool) bool {
	var body *ast.BlockStmt
	start := ""
	switch loop := loop.(type) {
	case *ast.ForStmt:
		body = loop.Body
	case *ast.RangeStmt:
		body = loop.Body
		over, isName := loop.X.(*ast.Ident)
		if key, ok := loop.Key.(*ast.Ident); ok && isName && texts[over.Name] && loop.Value == nil {
			start = key.Name
		}
	default:
		return false
	}
	sizes := runeSizes(body, byName)
	return stopsAtBudget(body, func(e ast.Expr) bool {
		return start != "" && mentions(e, start) || holdsRuneSize(e, byName, sizes)
	})
}

// noBoundaryCalls of unicode/utf8 search nothing: they count runes, or wait with
// input being decoded for a whole one.
var noBoundaryCalls = map[string]bool{"FullRune": true, "FullRuneInString": true, "RuneCount": true, "RuneCountInString": true}

// isByteOfText reports a byte taken out of a string or a slice: indexed, ranged
// over or masked from one, directly or through a name.
func isByteOfText(e ast.Expr, values namedValues) bool {
	indexed := func(e ast.Expr) bool {
		return values.any(e, func(e ast.Expr) bool { _, ok := e.(*ast.IndexExpr); return ok })
	}
	mask, ok := ast.Unparen(e).(*ast.BinaryExpr)
	return indexed(e) || ok && mask.Op == token.AND && (indexed(mask.X) || indexed(mask.Y))
}

// testsForContinuation reports a byte of a text compared or masked with the bits
// that mark a continuation byte. The number alone is a size or a count.
func testsForContinuation(n *ast.BinaryExpr, values namedValues) bool {
	against := func(number, other ast.Expr) bool {
		// "> 127" and "<= 127" are the other spelling of the high bit.
		bits := isNumber(number, 0xC0) || isNumber(number, 0x80) || isNumber(number, 0x7F) && (n.Op == token.GTR || n.Op == token.LEQ)
		return bits && isByteOfText(other, values)
	}
	return against(n.X, n.Y) || against(n.Y, n.X)
}

func conditionSeeksBoundary(cond ast.Expr, byName map[string]string, values namedValues) bool {
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			pkg, name, ok := importedRef(n.Fun, byName)
			found = found || ok && pkg == "unicode/utf8" && !noBoundaryCalls[name]
		case *ast.SelectorExpr:
			pkg, name, ok := importedRef(n, byName)
			found = found || ok && pkg == "unicode/utf8" && name == "RuneSelf"
		case *ast.BinaryExpr:
			found = found || testsForContinuation(n, values) || shiftsToContinuationBits(n)
		}
		return !found
	})
	return found
}

// leavesLoop reports a body that can stop its loop: a search stops where it
// finds the boundary, a count of runes goes on. Inner loops and literals are
// left out.
func leavesLoop(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ForStmt, *ast.RangeStmt, *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			found = true
		case *ast.BranchStmt:
			found = found || n.Tok == token.BREAK || n.Tok == token.GOTO
		}
		return !found
	})
	return found
}

// bodySeeksBoundary is narrower than the condition, since a loop body decodes
// and validates for many reasons: it takes a test for the start of a rune, the
// continuation bits, validating a part that is being cut, or a last rune that
// is checked for being broken, in a loop the body can leave. Loops inside are
// judged on their own.
func bodySeeksBoundary(body *ast.BlockStmt, byName map[string]string, values namedValues) bool {
	if !leavesLoop(body) {
		return false
	}
	cut := reslicedNames(body)
	var decodesLast, asksRuneError, found bool
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			return false
		case *ast.SelectorExpr:
			pkg, name, ok := importedRef(n, byName)
			asksRuneError = asksRuneError || ok && pkg == "unicode/utf8" && name == "RuneError"
		case *ast.CallExpr:
			switch pkg, name, _ := importedRef(n.Fun, byName); {
			case pkg != "unicode/utf8" || len(n.Args) != 1:
			case name == "RuneStart":
				found = true
			case name == "Valid" || name == "ValidString":
				id, isName := n.Args[0].(*ast.Ident)
				_, isSlice := n.Args[0].(*ast.SliceExpr)
				found = found || isSlice || isName && cut[id.Name]
			case name == "DecodeLastRune" || name == "DecodeLastRuneInString":
				decodesLast = true
			}
		case *ast.BinaryExpr:
			found = found || shiftsToContinuationBits(n) ||
				n.Op == token.AND && (isNumber(n.X, 0xC0) || isNumber(n.Y, 0xC0)) && testsForContinuation(n, values)
		}
		return true
	})
	return found || decodesLast && asksRuneError
}

// reslicedNames are the names a block assigns a slice of themselves.
func reslicedNames(body *ast.BlockStmt) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		a, ok := n.(*ast.AssignStmt)
		if !ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
			return true
		}
		to, isName := a.Lhs[0].(*ast.Ident)
		if slice, ok := a.Rhs[0].(*ast.SliceExpr); ok && isName {
			from, ok := slice.X.(*ast.Ident)
			names[to.Name] = names[to.Name] || ok && from.Name == to.Name
		}
		return true
	})
	return names
}

func isNumber(e ast.Expr, want uint64) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.INT {
		return false
	}
	v, err := strconv.ParseUint(lit.Value, 0, 64)
	return err == nil && v == want
}

// shiftsToContinuationBits reports "b>>6 == 2", or its negation.
func shiftsToContinuationBits(n *ast.BinaryExpr) bool {
	shift, ok := ast.Unparen(n.X).(*ast.BinaryExpr)
	return ok && (n.Op == token.EQL || n.Op == token.NEQ) && shift.Op == token.SHR && isNumber(shift.Y, 6) && isNumber(n.Y, 2)
}

// namedValues is what the names of one declaration, and the package values of
// its file, are assigned. Known ceilings: scopes are not told apart, and a
// value declared in another file is not seen.
type namedValues map[string][]ast.Expr

func valuesIn(file *ast.File, decl ast.Decl) namedValues {
	values := namedValues{}
	for _, d := range file.Decls {
		switch d := d.(type) {
		case *ast.GenDecl:
			ast.Inspect(d, values.record)
		case *ast.FuncDecl:
			// What a one-line function returns, under its name and "()".
			if result := onlyResult(d); result != nil {
				values[d.Name.Name+"()"] = []ast.Expr{result}
			}
		}
	}
	if _, ok := decl.(*ast.FuncDecl); ok {
		ast.Inspect(decl, values.record)
	}
	return values
}

// onlyResult is what a function that is one return statement returns, or nil.
func onlyResult(fd *ast.FuncDecl) ast.Expr {
	if fd.Recv != nil || fd.Body == nil || len(fd.Body.List) != 1 {
		return nil
	}
	ret, ok := fd.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return nil
	}
	return ret.Results[0]
}

// record notes one assignment: "x += y" counts as x + y, and the first name of
// "a, b := f()" as f().
func (v namedValues) record(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.ValueSpec:
		for i, name := range n.Names {
			if i < len(n.Values) {
				v[name.Name] = append(v[name.Name], n.Values[i])
			}
		}
	case *ast.AssignStmt:
		for i, lhs := range n.Lhs {
			name, ok := lhs.(*ast.Ident)
			if !ok || i >= len(n.Rhs) {
				continue
			}
			value := n.Rhs[i]
			if n.Tok == token.ADD_ASSIGN {
				value = &ast.BinaryExpr{X: lhs, Op: token.ADD, Y: value}
			}
			v[name.Name] = append(v[name.Name], value)
		}
	case *ast.RangeStmt:
		// A ranged value is an element of what is ranged over.
		if name, ok := n.Value.(*ast.Ident); ok {
			v[name.Name] = append(v[name.Name], &ast.IndexExpr{X: n.X})
		}
	}
	return true
}

// any reports whether e, or what a name e is assigned, matches.
func (v namedValues) any(e ast.Expr, match func(ast.Expr) bool) bool {
	e = ast.Unparen(e)
	if id, ok := e.(*ast.Ident); ok {
		return slices.ContainsFunc(v[id.Name], func(value ast.Expr) bool { return match(ast.Unparen(value)) })
	}
	return match(e)
}

// containmentRules names the rule each node of a file breaks by deciding
// containment from a path's spelling: comparing with "..", searching or
// switching on it, testing a relative path for ".", testing a prefix spelled
// "dir + separator" or comparing what is left after trimming it, or looking for
// the separator after a directory.
// Known ceiling: a plain HasPrefix(p, dir) is not seen.
func containmentRules(file *ast.File, byName map[string]string) map[ast.Node]string {
	found := map[ast.Node]string{}
	for _, d := range file.Decls {
		values := valuesIn(file, d)
		ast.Inspect(d, func(n ast.Node) bool {
			rule := ""
			switch n := n.(type) {
			case *ast.BinaryExpr:
				switch {
				case n.Op != token.EQL && n.Op != token.NEQ:
				case isDotDotLiteral(n.X) || isDotDotLiteral(n.Y):
					rule = rulePathByString
				case separatorAfter(n, byName) || trimmedAndCompared(n, byName, values):
					rule = rulePathPrefix
				}
			case *ast.CaseClause:
				if slices.ContainsFunc(n.List, namesParent) {
					rule = rulePathByString
				}
			case *ast.CallExpr:
				rule = prefixRule(n, byName, values)
			}
			if rule != "" {
				found[n] = rule
			}
			return true
		})
	}
	return found
}

// namesParent reports a string with ".." as a whole part of a path, which an
// ellipsis is not.
func namesParent(e ast.Expr) bool {
	if sum, ok := e.(*ast.BinaryExpr); ok && sum.Op == token.ADD {
		return namesParent(sum.X) || namesParent(sum.Y)
	}
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	text, err := strconv.Unquote(lit.Value)
	return err == nil && slices.Contains(strings.Split(text, "/"), "..")
}

// isSeparatorName reports filepath.Separator or os.PathSeparator.
func isSeparatorName(e ast.Expr, byName map[string]string) bool {
	pkg, name, ok := importedRef(e, byName)
	return ok && (pkg == "path/filepath" && name == "Separator" || pkg == "os" && name == "PathSeparator")
}

// separatorAfter reports "p[len(dir)] == '/'", the other half of a containment
// test that starts with a plain prefix.
func separatorAfter(n *ast.BinaryExpr, byName map[string]string) bool {
	at, ok := ast.Unparen(n.X).(*ast.IndexExpr)
	if !ok {
		return false
	}
	length, ok := at.Index.(*ast.CallExpr)
	if !ok || len(length.Args) != 1 {
		return false
	}
	id, ok := length.Fun.(*ast.Ident)
	if !ok || id.Name != "len" || types.ExprString(length.Args[0]) == types.ExprString(at.X) {
		return false
	}
	lit, ok := n.Y.(*ast.BasicLit)
	return ok && lit.Value == "'/'" || isSeparatorName(n.Y, byName)
}

// trimmedAndCompared reports "strings.TrimPrefix(p, dir+"/") != p", the
// directory test written as a trim. A trim alone makes a name relative.
func trimmedAndCompared(n *ast.BinaryExpr, byName map[string]string, values namedValues) bool {
	trims := func(trimmed, whole ast.Expr) bool {
		return values.any(trimmed, func(e ast.Expr) bool {
			call, ok := e.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return false
			}
			pkg, name, ok := importedRef(call.Fun, byName)
			return ok && pkg == "strings" && name == "TrimPrefix" && types.ExprString(call.Args[0]) == types.ExprString(whole) &&
				values.any(call.Args[1], func(e ast.Expr) bool { return endsWithSeparator(e, byName, values) })
		})
	}
	return trims(n.X, n.Y) || trims(n.Y, n.X)
}

func prefixRule(call *ast.CallExpr, byName map[string]string, values namedValues) string {
	pkg, name, ok := importedRef(call.Fun, byName)
	if !ok || len(call.Args) != 2 {
		return ""
	}
	switch {
	case (pkg == "strings" && (name == "Contains" || name == "Index") || pkg == "slices" && name == "Contains") &&
		values.any(call.Args[1], namesParent):
		return rulePathByString
	case pkg != "strings" || name != "HasPrefix" && name != "CutPrefix":
		return ""
	}
	relative := values.any(call.Args[0], func(e ast.Expr) bool {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		pkg, name, ok := importedRef(c.Fun, byName)
		return ok && pkg == "path/filepath" && name == "Rel"
	})
	switch {
	case values.any(call.Args[1], startsWithDotDot), relative && values.any(call.Args[1], isDotLiteral):
		return rulePathByString
	case values.any(call.Args[1], func(e ast.Expr) bool { return endsWithSeparator(e, byName, values) }):
		return rulePathPrefix
	}
	return ""
}

func isDotLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Value == `"."`
}

// endsWithSeparator reports a concatenation whose last part is a path
// separator or a literal that ends in one, or a one-line function returning it.
func endsWithSeparator(e ast.Expr, byName map[string]string, values namedValues) bool {
	if call, ok := e.(*ast.CallExpr); ok {
		id, own := call.Fun.(*ast.Ident)
		return own && slices.ContainsFunc(values[id.Name+"()"], func(result ast.Expr) bool {
			return endsWithSeparator(ast.Unparen(result), byName, namedValues{})
		})
	}
	sum, ok := e.(*ast.BinaryExpr)
	return ok && sum.Op == token.ADD && values.any(sum.Y, func(last ast.Expr) bool {
		switch last := last.(type) {
		case *ast.BasicLit:
			text, err := strconv.Unquote(last.Value)
			return err == nil && strings.HasSuffix(text, "/")
		case *ast.CallExpr:
			convert, ok := last.Fun.(*ast.Ident)
			return ok && convert.Name == "string" && len(last.Args) == 1 && isSeparatorName(last.Args[0], byName)
		}
		// A sum within the sum: dir + (sub + "/").
		return endsWithSeparator(last, byName, namedValues{})
	})
}

func TestContainmentByPrefixIsCounted(t *testing.T) {
	t.Parallel()

	const imports = "import (\n\t\"os\"\n\t\"path/filepath\"\n\t\"strings\"\n)\n\nvar _, _ = os.Args, filepath.Base\n\n"
	body := func(expr string) string { return "func f(p, dir string) any {\n\treturn " + expr + "\n}\n" }
	for _, tc := range []struct {
		name, rel, expr string
		want            int
	}{
		{"slash", "internal/p/a.go", `strings.HasPrefix(p, dir+"/")`, 1},
		{"a literal ending in a slash", "internal/p/a.go", `strings.HasPrefix(p, dir+"/internal/")`, 1},
		{"filepath separator", "internal/p/a.go", `strings.HasPrefix(p, dir+string(filepath.Separator))`, 1},
		{"os separator", "internal/p/a.go", `strings.HasPrefix(p, dir+string(os.PathSeparator))`, 1},
		{"cut", "internal/p/a.go", `func() bool { _, ok := strings.CutPrefix(p, dir+"/"); return ok }()`, 1},
		{"a fixed prefix", "internal/p/a.go", `strings.HasPrefix(p, "/x/")`, 0},
		{"a prefix that is no directory", "internal/p/a.go", `strings.HasPrefix(p, dir+"-")`, 0},
		{"pathguard is its home", "internal/pathguard/a.go", `strings.HasPrefix(p, dir+"/")`, 0},
		{"tests", "internal/p/a_test.go", `strings.HasPrefix(p, dir+"/")`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := measureFixtures(t, map[string]string{tc.rel: "package p\n\n" + imports + body(tc.expr)})
			var counts, want []int
			for _, f := range got {
				if f.Rule == rulePathPrefix {
					counts = append(counts, f.Value)
				}
			}
			if tc.want > 0 {
				want = []int{tc.want}
			}
			if !slices.Equal(counts, want) {
				t.Fatalf("%s counts = %v, want %v", rulePathPrefix, counts, want)
			}
		})
	}
}

// The prefix is as often built a line earlier as in the call.
func TestContainmentByPrefixHeldInANameIsCounted(t *testing.T) {
	t.Parallel()

	const head = "package p\n\nimport (\n\t\"path/filepath\"\n\t\"strings\"\n)\n\nconst sep = \"/\"\n\nvar _ = filepath.Base\n\n"
	body := func(stmts string) string { return "func f(p, dir string) bool {\n\t" + stmts + "\n}\n" }
	for _, tc := range []struct {
		name, src, rule string // rule "" when nothing decides containment
	}{
		{"a variable", body("prefix := dir + \"/\"\n\treturn strings.HasPrefix(p, prefix)"), rulePathPrefix},
		{"trimmed first", body("prefix := strings.TrimSuffix(dir, \"/\") + \"/\"\n\treturn strings.HasPrefix(p, prefix)"), rulePathPrefix},
		{"assigned later", body("prefix := \"\"\n\tif dir != \"\" {\n\t\tprefix = dir + \"/\"\n\t}\n\treturn strings.HasPrefix(p, prefix)"),
			rulePathPrefix},
		{"appended", body("prefix := dir\n\tprefix += string(filepath.Separator)\n\treturn strings.HasPrefix(p, prefix)"), rulePathPrefix},
		{"a separator constant", body("return strings.HasPrefix(p, dir+sep)"), rulePathPrefix},
		{"parentheses", body("return strings.HasPrefix(p, (dir + \"/\"))"), rulePathPrefix},
		{"a relative path and a dot", body("rel, _ := filepath.Rel(dir, p)\n\treturn !strings.HasPrefix(rel, \".\")"), rulePathByString},
		{"a parent prefix in a variable", body("up := \"..\" + sep\n\treturn strings.HasPrefix(p, up)"), rulePathByString},
		{"a fixed prefix in a variable", body("prefix := \"x/\"\n\treturn strings.HasPrefix(p, prefix)"), ""},
		{"the separator alone", body("return strings.HasPrefix(p, sep)"), ""},
		{"a dot on a name that is no relative path", body("return strings.HasPrefix(p, \".\")"), ""},
		{"a name of another function", "func g(dir string) string {\n\tprefix := dir + \"/\"\n\treturn prefix\n}\n\n" +
			"func f(p, prefix string) bool { return strings.HasPrefix(p, prefix) }\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := measureFixtures(t, map[string]string{"internal/p/a.go": head + tc.src})
			var rules []string
			for _, f := range got {
				if f.Rule == rulePathPrefix || f.Rule == rulePathByString {
					rules = append(rules, f.Rule)
				}
			}
			var want []string
			if tc.rule != "" {
				want = []string{tc.rule}
			}
			if !slices.Equal(rules, want) {
				t.Fatalf("rules = %q, want %q", rules, want)
			}
		})
	}
}

func TestRuneBoundarySearchesAreCounted(t *testing.T) {
	t.Parallel()

	const head = "package p\n\nimport \"unicode/utf8\"\n\nvar _ = utf8.UTFMax\n\nfunc f(s string, n int) string {\n\t"
	for _, tc := range []struct {
		name, rel, loop string
		want            bool
	}{
		{"continuation mask", "internal/p/a.go", "for n > 0 && s[n]&0xC0 == 0x80 {\n\t\tn--\n\t}", true},
		{"continuation byte", "internal/p/a.go", "for n > 0 && s[n] >= 0x80 {\n\t\tn--\n\t}", true},
		{"valid string", "internal/p/a.go", "for !utf8.ValidString(s[:n]) {\n\t\tn--\n\t}", true},
		{"rune start alone", "internal/p/a.go", "for !utf8.RuneStart(s[n]) {\n\t\tn--\n\t}", true},
		{"waiting for a whole rune", "internal/p/a.go", "for !utf8.FullRuneInString(s[n:]) {\n\t\tn--\n\t}", false},
		{"an ordinary loop", "internal/p/a.go", "for n > 0 && s[n] != ' ' {\n\t\tn--\n\t}", false},
		{"a loop without a condition", "internal/p/a.go", "for {\n\t\tbreak\n\t}", false},
		{"textutil is its home", "internal/textutil/a.go", "for n > 0 && s[n]&0xC0 == 0x80 {\n\t\tn--\n\t}", false},
		{"the named continuation bit", "internal/p/a.go", "for n > 0 && s[n] >= utf8.RuneSelf {\n\t\tn--\n\t}", true},
		{"a shift to the continuation bits", "internal/p/a.go", "for n > 0 && s[n]>>6 == 2 {\n\t\tn--\n\t}", true},
		{"rune start in the body", "internal/p/a.go", "for i := n; i > 0; i-- {\n\t\tif utf8.RuneStart(s[i]) {\n\t\t\treturn s[:i]\n\t\t}\n\t}", true},
		{"mask in the body", "internal/p/a.go", "for ; n > 0; n-- {\n\t\tif s[n]&0xC0 != 0x80 {\n\t\t\tbreak\n\t\t}\n\t}", true},
		{"a valid head in the body", "internal/p/a.go", "for ; n > 0; n-- {\n\t\tif utf8.ValidString(s[:n]) {\n\t\t\tbreak\n\t\t}\n\t}", true},
		{"shortened until valid", "internal/p/a.go",
			"for range 3 {\n\t\tif utf8.ValidString(s) {\n\t\t\tbreak\n\t\t}\n\t\ts = s[:len(s)-1]\n\t}", true},
		{"a partial last rune in the body", "internal/p/a.go", "for n > 0 {\n\t\tr, size := utf8.DecodeLastRuneInString(s[:n])\n" +
			"\t\tif r != utf8.RuneError || size != 1 {\n\t\t\tbreak\n\t\t}\n\t\tn--\n\t}", true},
		{"checking each item", "internal/p/a.go",
			"for _, line := range []string{s} {\n\t\tif !utf8.ValidString(line) {\n\t\t\tn--\n\t\t}\n\t}", false},
		{"reading runes backwards", "internal/p/a.go", "for n > 0 {\n\t\tr, size := utf8.DecodeLastRuneInString(s[:n])\n" +
			"\t\tif r != ' ' {\n\t\t\tbreak\n\t\t}\n\t\tn -= size\n\t}", false},
		{"an ascii test in the body", "internal/p/a.go", "for i := range n {\n\t\tif s[i] >= utf8.RuneSelf {\n\t\t\treturn s\n\t\t}\n\t}", false},
		{"a byte held in a name", "internal/p/a.go", "for ; n > 0; n-- {\n\t\tc := s[n]\n\t\tif c&0xC0 != 0x80 {\n\t\t\tbreak\n\t\t}\n\t}", true},
		{"a ranged byte", "internal/p/a.go",
			"for i, c := range []byte(s) {\n\t\tif c&0xC0 != 0x80 && i > n {\n\t\t\treturn s[:i]\n\t\t}\n\t}", true},
		// The same numbers and calls size tables, pad lines and count runes.
		{"a table of 128", "internal/p/a.go", "for i := 0; i < 128; i++ {\n\t\tn += i\n\t}", false},
		{"a length over 128", "internal/p/a.go", "for len(s) > 128 {\n\t\ts = s[1:]\n\t}", false},
		{"a buffer filled to 192", "internal/p/a.go", "for b := []byte(s); len(b) < 192; {\n\t\tb = append(b, 0)\n\t}", false},
		{"padding by rune count", "internal/p/a.go", "for utf8.RuneCountInString(s) < n {\n\t\ts += \" \"\n\t}", false},
		{"a loop up to the rune count", "internal/p/a.go", "for i := 0; i < utf8.RuneCount([]byte(s)); i++ {\n\t\tn += i\n\t}", false},
		{"flag bits of a number", "internal/p/a.go", "for _, x := range []int{n} {\n\t\tif x&192 == 64 {\n\t\t\tn++\n\t\t}\n\t}", false},
		{"counting rune starts by mask", "internal/p/a.go", "for i := range len(s) {\n\t\tif s[i]&0xC0 != 0x80 {\n\t\t\tn++\n\t\t}\n\t}", false},
		{"counting rune starts", "internal/p/a.go", "for i := range len(s) {\n\t\tif utf8.RuneStart(s[i]) {\n\t\t\tn++\n\t\t}\n\t}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := measureFixtures(t, map[string]string{tc.rel: head + tc.loop + "\n\treturn s[:n]\n}\n"})
			if keys := findingKeys(got, ruleUTF8BackoffLoop); (len(keys) == 1) != tc.want {
				t.Fatalf("%s = %q, want a finding = %v", ruleUTF8BackoffLoop, keys, tc.want)
			}
		})
	}
}

// The same cut with its test moved out of the loop, or its loop written another
// way.
func TestRuneCutsWrittenAnotherWayAreCounted(t *testing.T) {
	t.Parallel()

	const head = "package p\n\nimport (\n\t\"strings\"\n\t\"unicode/utf8\"\n)\n\nvar _, _ = strings.Cut, utf8.UTFMax\n\n"
	cut := func(body string) string { return "func f(s string, n int) string {\n\t" + body + "\n}" }
	for _, tc := range []struct{ name, src, rule string }{ // rule "" when nothing cuts
		{"the mask in a helper", "func isContinuation(b byte) bool { return b&0xC0 == 0x80 }", ruleUTF8BackoffLoop},
		{"a start test in a helper", "func boundary(b byte) bool { return !utf8.RuneStart(b) }", ruleUTF8BackoffLoop},
		{"a byte over 127", cut("for n > 0 && s[n] > 127 {\n\t\tn--\n\t}\n\treturn s[:n]"), ruleUTF8BackoffLoop},
		{"rune starts ranged up to a budget",
			cut("end := 0\n\tfor i := range s {\n\t\tif i > n {\n\t\t\tbreak\n\t\t}\n\t\tend = i\n\t}\n\treturn s[:end]"), ruleUTF8BackoffLoop},
		{"runes decoded up to a budget", cut("end := 0\n\tfor end < len(s) {\n\t\t_, size := utf8.DecodeRuneInString(s[end:])\n" +
			"\t\tif end+size > n {\n\t\t\tbreak\n\t\t}\n\t\tend += size\n\t}\n\treturn s[:end]"), ruleUTF8BackoffLoop},
		{"rune lengths added up to a budget", cut("used := 0\n\tfor _, r := range s {\n\t\tif used+utf8.RuneLen(r) > n {\n\t\t\tbreak\n\t\t}\n" +
			"\t\tused += utf8.RuneLen(r)\n\t}\n\treturn s[:used]"), ruleUTF8BackoffLoop},
		{"a cut cleaned up by validation", cut("return strings.ToValidUTF8(s[:n], \"\")"), ruleUTF8CutByValidation},
		{"a cut held in a name, then validated", cut("s, n = s[:n], 0\n\treturn strings.ToValidUTF8(s, \"\")"), ruleUTF8CutByValidation},
		{"invalid bytes replaced", cut("return strings.ToValidUTF8(s[:n], \"?\")"), ""},
		{"a whole string validated", cut("return strings.ToValidUTF8(s, \"\")"), ""},
		{"ranged up to a rune count", cut("c := 0\n\tfor i := range s {\n\t\tif c == n {\n\t\t\treturn s[:i]\n\t\t}\n\t\tc++\n\t}\n\treturn s"), ""},
		{"numbers ranged up to a bound", cut("for i := range 10 {\n\t\tif i > n {\n\t\t\tbreak\n\t\t}\n\t}\n\treturn s"), ""},
		{"a wide rune looked for", cut("for i := 0; i < n; {\n\t\t_, size := utf8.DecodeRuneInString(s[i:])\n" +
			"\t\tif size > 1 {\n\t\t\treturn s[i:]\n\t\t}\n\t\ti += size\n\t}\n\treturn s"), ""},
		{"a decoder that stops at the end", cut("for i := 0; ; {\n\t\t_, size := utf8.DecodeRuneInString(s[i:])\n" +
			"\t\tif i+size >= len(s) {\n\t\t\treturn s\n\t\t}\n\t\ti += size\n\t}"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rules, want []string
			for _, f := range measureFixtures(t, map[string]string{"internal/p/a.go": head + tc.src + "\n"}) {
				if f.Rule == ruleUTF8BackoffLoop || f.Rule == ruleUTF8CutByValidation {
					rules = append(rules, f.Rule)
				}
			}
			if tc.rule != "" {
				want = []string{tc.rule}
			}
			if !slices.Equal(rules, want) {
				t.Fatalf("rules = %q, want %q", rules, want)
			}
		})
	}
}

// Containment is as often asked by searching for the parent's dots, by trimming
// the directory, or by looking at the byte after it.
func TestContainmentWrittenAnotherWayIsCounted(t *testing.T) {
	t.Parallel()

	const head = "package p\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n\t\"slices\"\n\t\"strings\"\n)\n\n" +
		"var _, _, _ = os.Args, filepath.Base, slices.Sort[[]int]\n\n"
	body := func(stmts string) string { return "func f(p, dir string) any {\n\t" + stmts + "\n}\n" }
	for _, tc := range []struct {
		name, src, rule string // rule "" when nothing decides containment
	}{
		{"a relative path searched for dots", body("rel, _ := filepath.Rel(dir, p)\n\treturn !strings.Contains(rel, \"..\")"), rulePathByString},
		{"a parent looked up", body("return strings.Index(p, \"../\") >= 0"), rulePathByString},
		{"dots among the parts", body("return slices.Contains(strings.Split(p, \"/\"), \"..\")"), rulePathByString},
		{"a switch on the parent", body("switch p {\n\tcase \".\", \"..\":\n\t\treturn false\n\t}\n\treturn true"), rulePathByString},
		{"a directory trimmed off", body("return strings.TrimPrefix(p, dir+\"/\") != p"), rulePathPrefix},
		{"a directory trimmed off, compared later", body("rest := strings.TrimPrefix(p, dir+\"/\")\n\treturn p == rest"), rulePathPrefix},
		{"a name made relative", body("return strings.TrimPrefix(p, dir+\"/\")"), ""},
		{"a slash after the directory", body("return strings.HasPrefix(p, dir) && p[len(dir)] == '/'"), rulePathPrefix},
		{"a separator after the directory", body("return p[len(dir)] != os.PathSeparator"), rulePathPrefix},
		{"a prefix from a helper", body("return strings.HasPrefix(p, inside(dir))") +
			"\nfunc inside(d string) string { return d + string(filepath.Separator) }\n", rulePathPrefix},
		{"an ellipsis looked for", body("return strings.Contains(p, \"...\")"), ""},
		{"a slash looked for", body("return strings.Contains(p, \"/\")"), ""},
		{"the last byte", body("return p[len(p)-1] == '/'"), ""},
		{"another byte after a name", body("return p[len(dir)] == ':'"), ""},
		{"a fixed prefix trimmed off", body("return strings.TrimPrefix(p, \"x/\")"), ""},
		{"a helper that adds no separator", body("return strings.HasPrefix(p, tag(dir))") +
			"\nfunc tag(d string) string { return d + \"-\" }\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rules, want []string
			for _, f := range measureFixtures(t, map[string]string{"internal/p/a.go": head + tc.src}) {
				if f.Rule == rulePathPrefix || f.Rule == rulePathByString {
					rules = append(rules, f.Rule)
				}
			}
			if tc.rule != "" {
				want = []string{tc.rule}
			}
			if !slices.Equal(rules, want) {
				t.Fatalf("rules = %q, want %q", rules, want)
			}
		})
	}
}
