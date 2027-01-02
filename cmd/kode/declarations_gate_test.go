package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// Rules about what a package declares.

const (
	ruleBlankedParam    = "blanked-param"
	ruleDeadDeclaration = "dead-declaration"
)

// declaredNames are the names a package-level var, const or type declaration
// introduces, one group per declaration. A group of constants of which one is
// named elsewhere is left out: its other members are values of the same list,
// and removing one would shift or lose a value.
func declaredNames(file *ast.File, uses map[string]int) []*ast.Ident {
	var out []*ast.Ident
	for _, d := range file.Decls {
		gen, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		var group []*ast.Ident
		for _, spec := range gen.Specs {
			switch spec := spec.(type) {
			case *ast.ValueSpec:
				group = append(group, spec.Names...)
			case *ast.TypeSpec:
				group = append(group, spec.Name)
			}
		}
		if gen.Tok == token.CONST && slices.ContainsFunc(group, func(n *ast.Ident) bool { return uses[n.Name] > 1 }) {
			continue
		}
		out = append(out, group...)
	}
	return out
}

// discardedNames are the names that are only put into "_", which reads nothing.
func discardedNames(file *ast.File) map[*ast.Ident]bool {
	found := map[*ast.Ident]bool{}
	discard := func(to, from ast.Expr) {
		if id, ok := to.(*ast.Ident); !ok || id.Name != "_" {
			return
		}
		if address, ok := ast.Unparen(from).(*ast.UnaryExpr); ok && address.Op == token.AND {
			from = address.X
		}
		switch from := ast.Unparen(from).(type) {
		case *ast.Ident:
			found[from] = true
		case *ast.SelectorExpr:
			found[from.Sel] = true
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for i := range min(len(n.Names), len(n.Values)) {
				discard(n.Names[i], n.Values[i])
			}
		case *ast.AssignStmt:
			for i := range min(len(n.Lhs), len(n.Rhs)) {
				discard(n.Lhs[i], n.Rhs[i])
			}
		}
		return true
	})
	return found
}

// findDeadDeclarations reports an exported var, const or type of internal/
// whose name is written once outside tests: in its own declaration. A name put
// into "_" does not count. Known ceiling: any other identifier spelled the same
// way, a field or a method included, hides it.
func countIdentUses(file *ast.File) map[string]int {
	local := map[string]int{}
	discarded := discardedNames(file)
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && !discarded[id] {
			local[id.Name]++
		}
		return true
	})
	return local
}

func findDeadDeclarations(fset *token.FileSet, sources []qualitySource) []qualityFinding {
	var shipped []qualitySource
	for _, s := range sources {
		if !s.isTest() {
			shipped = append(shipped, s)
		}
	}
	perUses := make([]map[string]int, len(shipped))
	runParallel(len(shipped), func(i int) { perUses[i] = countIdentUses(shipped[i].file) })
	uses := map[string]int{}
	for _, local := range perUses {
		for name, n := range local {
			uses[name] += n
		}
	}
	var out []qualityFinding
	for _, s := range shipped {
		if !strings.HasPrefix(s.rel, "internal/") {
			continue
		}
		fs := s.fileSet(fset)
		for _, name := range declaredNames(s.file, uses) {
			if name.IsExported() && uses[name.Name] == 1 {
				out = append(out, qualityFinding{Rule: ruleDeadDeclaration, Key: s.dir() + ":" + name.Name, Value: 1,
					Where: fmt.Sprintf("%s:%d", s.rel, fs.PositionFor(name.Pos(), false).Line)})
			}
		}
	}
	return out
}

// pureCalls read their argument and do nothing else with it: builtins and
// conversions to basic types.
var pureCalls = map[string]bool{
	"len": true, "cap": true, "min": true, "max": true, "string": true, "bool": true, "byte": true, "rune": true,
	"int": true, "int64": true, "uint": true, "uint64": true, "float64": true,
}

// isPure reports an expression that can be dropped without losing an effect.
func isPure(e ast.Expr) bool {
	pure := true
	ast.Inspect(e, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			id, named := n.Fun.(*ast.Ident)
			_, slice := n.Fun.(*ast.ArrayType) // []byte(s)
			pure = pure && (slice || named && pureCalls[id.Name])
		case *ast.UnaryExpr:
			pure = pure && n.Op != token.ARROW
		case *ast.FuncLit:
			pure = false
		}
		return pure
	})
	return pure
}

// movedInto are the names a plain assignment of pure expressions writes, or nil
// for any other statement.
func movedInto(a *ast.AssignStmt) []string {
	if a.Tok != token.ASSIGN && a.Tok != token.DEFINE || slices.ContainsFunc(a.Rhs, func(e ast.Expr) bool { return !isPure(e) }) {
		return nil
	}
	var names []string
	for _, lhs := range a.Lhs {
		id, ok := lhs.(*ast.Ident)
		if !ok {
			return nil
		}
		names = append(names, id.Name)
	}
	return names
}

// valueReads lists where each name of a body is read, and for a read that only
// moves the value, the names it moves into.
func valueReads(body *ast.BlockStmt) (reads map[string][]*ast.Ident, moves map[*ast.Ident][]string, hasBlank bool) {
	reads, moves = map[string][]*ast.Ident{}, map[*ast.Ident][]string{}
	notRead := map[ast.Expr]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				notRead[lhs] = true
			}
			if into := movedInto(n); into != nil {
				hasBlank = hasBlank || slices.Contains(into, "_")
				for _, rhs := range n.Rhs {
					ast.Inspect(rhs, func(n ast.Node) bool {
						if id, ok := n.(*ast.Ident); ok {
							moves[id] = into
						}
						return true
					})
				}
			}
		case *ast.SelectorExpr:
			notRead[n.Sel] = true
		case *ast.Ident:
			if !notRead[n] {
				reads[n.Name] = append(reads[n.Name], n)
			}
		}
		return true
	})
	return reads, moves, hasBlank
}

// discardedOnly are the names of a body whose every read ends in "_", through
// pure expressions and other such locals. Known ceiling: scopes are not told
// apart.
func discardedOnly(body *ast.BlockStmt) map[string]bool {
	reads, moves, hasBlank := valueReads(body)
	if !hasBlank {
		return nil
	}
	dead := map[string]bool{"_": true}
	for grew := true; grew; {
		grew = false
		for name, at := range reads {
			lost := !slices.ContainsFunc(at, func(id *ast.Ident) bool {
				into := moves[id]
				return into == nil || slices.ContainsFunc(into, func(to string) bool { return !dead[to] })
			})
			if lost && !dead[name] {
				dead[name], grew = true, true
			}
		}
	}
	return dead
}

func hasNamedParam(sig *ast.FuncType) bool {
	if sig == nil || sig.Params == nil {
		return false
	}
	for _, field := range sig.Params.List {
		for _, name := range field.Names {
			if name.Name != "_" {
				return true
			}
		}
	}
	return false
}

// blankedParams are the parameters that are "used" only to be thrown away,
// which silences the unused-parameter check and nothing else.
func blankedParams(file *ast.File) map[ast.Node]bool {
	found := map[ast.Node]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		var signature *ast.FuncType
		var body *ast.BlockStmt
		switch f := n.(type) {
		case *ast.FuncDecl:
			signature, body = f.Type, f.Body
		case *ast.FuncLit:
			signature, body = f.Type, f.Body
		}
		if body == nil || !hasNamedParam(signature) {
			return true
		}
		dead := discardedOnly(body)
		if len(dead) == 0 {
			return true
		}
		for _, field := range signature.Params.List {
			for _, name := range field.Names {
				if name.Name != "_" && dead[name.Name] {
					found[name] = true
				}
			}
		}
		return true
	})
	return found
}

// checkBlankedParams counts them per function, in tests too.
func checkBlankedParams(fset *token.FileSet, s qualitySource) []qualityFinding {
	blanked := blankedParams(s.file)
	if len(blanked) == 0 {
		return nil
	}
	return countByFunc(fset, s, func(n ast.Node) string {
		if blanked[n] {
			return ruleBlankedParam
		}
		return ""
	})
}

// qualityFuncs lists the functions of a file: the declared ones, and each
// outermost literal held by a package-level variable, named after it.
func qualityFuncs(file *ast.File) []*ast.FuncDecl {
	var out []*ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			if fd.Body != nil {
				out = append(out, fd)
			}
			continue
		}
		ast.Inspect(d, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for _, value := range spec.Values {
				ast.Inspect(value, func(n ast.Node) bool {
					lit, ok := n.(*ast.FuncLit)
					if ok {
						out = append(out, &ast.FuncDecl{Name: spec.Names[0], Type: lit.Type, Body: lit.Body})
					}
					return !ok
				})
			}
			return false
		})
	}
	return out
}

func TestFunctionsHeldByVariablesAreMeasured(t *testing.T) {
	t.Parallel()

	asLiteral := func(src, name string) string {
		return strings.Replace(src, "func "+name+"(", "var "+name+" = func(", 1)
	}
	inMap := "package p\n\nvar table = map[string]func(int) int{\"a\": func" +
		strings.TrimPrefix(strings.TrimSpace(strings.SplitAfterN(ifChainSource(maxCyclomatic), "\n\n", 2)[1]), "func f") + "}\n"
	for _, tc := range []struct {
		name  string
		files map[string]string
		rule  string
		want  []string
	}{
		{"over the line ceiling", map[string]string{"internal/p/a.go": "package p\n\nvar long = func() {\n" + strings.Repeat("\t_ = 0\n", maxFuncLines) + "}\n"},
			ruleFuncLines, []string{"internal/p:long"}},
		{"over the cyclomatic ceiling", map[string]string{"internal/p/a.go": asLiteral(ifChainSource(maxCyclomatic), "f")},
			ruleCyclomatic, []string{"internal/p:f"}},
		{"over the cognitive ceiling", map[string]string{"internal/p/a.go": asLiteral(nestedSource(8), "g")},
			ruleCognitive, []string{"internal/p:g"}},
		{"inside a map value", map[string]string{"internal/p/a.go": inMap}, ruleCyclomatic, []string{"internal/p:table"}},
		{"inside a struct value", map[string]string{
			"internal/p/a.go": strings.Replace(inMap, "map[string]func(int) int{\"a\": ", "struct{ f func(int) int }{f: ", 1),
		}, ruleCyclomatic, []string{"internal/p:table"}},
		{"a copy of a declared function", map[string]string{
			"internal/a/a.go": "package a\n\nimport \"strings\"\n\nfunc clip" + clipSource,
			"internal/b/b.go": "package b\n\nimport \"strings\"\n\nvar cut = func" + clipSource,
		}, ruleClone, []string{"internal/a:clip ~ internal/b:cut"}},
		{"a small one passes", map[string]string{"internal/p/a.go": asLiteral(ifChainSource(3), "f")}, ruleCyclomatic, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if keys := findingKeys(measureFixtures(t, tc.files), tc.rule); !slices.Equal(keys, tc.want) {
				t.Fatalf("%s = %q, want %q", tc.rule, keys, tc.want)
			}
		})
	}
}

func TestBlankedParametersAreCounted(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, src string
		want      []string
	}{
		{"one", "func f(p int) { _ = p }", []string{"internal/p:f"}},
		{"two at once", "func f(p, q int) { _, _ = p, q }", []string{"internal/p:f"}},
		{"in parentheses", "func f(p int) { _ = (p) }", []string{"internal/p:f"}},
		{"from a closure", "func f(p int) { func() { _ = p }() }", []string{"internal/p:f"}},
		{"of a literal", "var g = func(p int) { _ = p }", []string{"internal/p:(package scope)"}},
		{"a local", "func f(p int) int { x := p; _ = x; return p }", nil},
		{"the result of a call", "func f(p int) int { _ = g(p); return p }\nfunc g(int) int { return 0 }", nil},
		{"a parameter named blank", "func f(_ int) { _ = 1 }", nil},
		{"its length", "func f(p []int) { _ = len(p) }", []string{"internal/p:f"}},
		{"in an expression", "func f(p, q string) { _ = p + q }", []string{"internal/p:f"}},
		{"converted", "func f(p []byte) { _ = string(p) }", []string{"internal/p:f"}},
		{"through a local", "func f(p int) { x := p; _ = x }", []string{"internal/p:f"}},
		{"through two locals", "func f(p int) { x := p; y := x + 1; _ = y }", []string{"internal/p:f"}},
		{"a bounds hint", "func f(p []byte) byte { _ = p[7]; return p[0] }", nil},
		{"a local that is used", "func f(p int) int { x := p; return x }", nil},
		{"a receive", "func f(p chan int) { _ = <-p }", nil},
		{"a method of it", "func f(p interface{ Close() error }) { _ = p.Close() }", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := measureFixtures(t, map[string]string{"internal/p/a.go": "package p\n\n" + tc.src + "\n"})
			if keys := findingKeys(got, ruleBlankedParam); !slices.Equal(keys, tc.want) {
				t.Fatalf("%s = %q, want %q", ruleBlankedParam, keys, tc.want)
			}
		})
	}
}

// Putting a name into "_" reads nothing, so it does not keep it alive.
func TestANamePutIntoBlankIsStillDead(t *testing.T) {
	t.Parallel()

	got := measureFixtures(t, map[string]string{
		"internal/p/a.go": "package p\n\nvar Hook = func() {}\n\nvar _ = Hook\n\nvar Pointed = 1\n\nvar _ = &Pointed\n\n" +
			"var Paired = 1\n\nvar _, _ = (Paired), 2\n\nvar Assigned = 1\n\nfunc init() { _ = Assigned }\n\n" +
			"type Closer interface{ Close() }\n\ntype file struct{}\n\nfunc (*file) Close() {}\n\nvar _ Closer = (*file)(nil)\n",
		"internal/q/b.go": "package q\n\nimport \"github.com/OplaTech-Studio/kode/internal/p\"\n\nvar _ = p.Far\n",
		"internal/p/f.go": "package p\n\nconst Far = 1\n",
	})
	want := []string{"internal/p:Assigned", "internal/p:Far", "internal/p:Hook", "internal/p:Paired", "internal/p:Pointed"}
	if keys := findingKeys(got, ruleDeadDeclaration); !slices.Equal(keys, want) {
		t.Fatalf("%s = %q, want %q", ruleDeadDeclaration, keys, want)
	}
}

// A constant of an enumeration cannot go without changing the values after it,
// or leaving a hole in a protocol's list.
func TestConstantsOfAGroupInUseAreNotDead(t *testing.T) {
	t.Parallel()

	got := measureFixtures(t, map[string]string{
		"internal/p/a.go": "package p\n\ntype Severity int\n\n" +
			"const (\n\tError Severity = iota + 1\n\tWarning\n\tInformation\n)\n\n" +
			"const (\n\tMethodOpen = \"open\"\n\tMethodShut = \"shut\"\n)\n\n" +
			"const (\n\tNeverA = 1\n\tNeverB = 2\n)\n\n" +
			"var (\n\tHeld = 1\n\tLoose = 2\n)\n\nvar _ = []any{Error, Warning, MethodOpen, Held}\n",
	})
	want := []string{"internal/p:Loose", "internal/p:NeverA", "internal/p:NeverB"}
	if keys := findingKeys(got, ruleDeadDeclaration); !slices.Equal(keys, want) {
		t.Fatalf("%s = %q, want %q", ruleDeadDeclaration, keys, want)
	}
}

// An exported variable nobody reads is dead, and it keeps every function it
// mentions alive for the dead code check.
func TestExportedDeclarationsNothingNamesAreCounted(t *testing.T) {
	t.Parallel()

	got := measureFixtures(t, map[string]string{
		"internal/p/a.go": "package p\n\nvar Names = []string{}\n\nconst Limit = 1\n\ntype Gone struct{}\n\n" +
			"var Used, unused = 1, 2\n\nconst (\n\tTested = 3\n)\n\nfunc Exported() { var Local = 1; _ = Local }\n",
		"internal/p/a_test.go": "package p\n\nvar _ = Tested\n",
		"internal/q/b.go":      "package q\n\nimport \"github.com/OplaTech-Studio/kode/internal/p\"\n\nvar used = p.Used + 1\n",
		"cmd/kode/c.go":        "package main\n\nvar Elsewhere = 1\n",
	})
	want := []string{"internal/p:Gone", "internal/p:Limit", "internal/p:Names", "internal/p:Tested"}
	if keys := findingKeys(got, ruleDeadDeclaration); !slices.Equal(keys, want) {
		t.Fatalf("%s = %q, want %q", ruleDeadDeclaration, keys, want)
	}
}
