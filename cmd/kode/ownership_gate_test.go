package main

import (
	"go/ast"
	"go/token"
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

// boundarySearches marks the loops of a file that search for a rune boundary.
func boundarySearches(file *ast.File, byName map[string]string) map[ast.Node]bool {
	found := map[ast.Node]bool{}
	for _, d := range file.Decls {
		values := valuesIn(file, d)
		ast.Inspect(d, func(n ast.Node) bool {
			if searchesRuneBoundary(n, byName, values) {
				found[n] = true
			}
			return true
		})
	}
	return found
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
		return (isNumber(number, 0xC0) || isNumber(number, 0x80)) && isByteOfText(other, values)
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
		if gen, ok := d.(*ast.GenDecl); ok {
			ast.Inspect(gen, values.record)
		}
	}
	if _, ok := decl.(*ast.FuncDecl); ok {
		ast.Inspect(decl, values.record)
	}
	return values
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

// prefixRules names the rule each prefix test of a file breaks when it decides
// containment: comparing with "..", with "." on a relative path, or with a
// directory spelled "dir + separator".
func prefixRules(file *ast.File, byName map[string]string) map[ast.Node]string {
	found := map[ast.Node]string{}
	for _, d := range file.Decls {
		values := valuesIn(file, d)
		ast.Inspect(d, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if rule := prefixRule(call, byName, values); rule != "" {
					found[call] = rule
				}
			}
			return true
		})
	}
	return found
}

func prefixRule(call *ast.CallExpr, byName map[string]string, values namedValues) string {
	pkg, name, ok := importedRef(call.Fun, byName)
	if !ok || pkg != "strings" || name != "HasPrefix" && name != "CutPrefix" || len(call.Args) != 2 {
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
// separator, or a literal that ends in one.
func endsWithSeparator(e ast.Expr, byName map[string]string, values namedValues) bool {
	sum, ok := e.(*ast.BinaryExpr)
	return ok && sum.Op == token.ADD && values.any(sum.Y, func(last ast.Expr) bool {
		switch last := last.(type) {
		case *ast.BasicLit:
			text, err := strconv.Unquote(last.Value)
			return err == nil && strings.HasSuffix(text, "/")
		case *ast.CallExpr:
			if convert, ok := last.Fun.(*ast.Ident); !ok || convert.Name != "string" || len(last.Args) != 1 {
				return false
			}
			pkg, name, ok := importedRef(last.Args[0], byName)
			return ok && (pkg == "path/filepath" && name == "Separator" || pkg == "os" && name == "PathSeparator")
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
