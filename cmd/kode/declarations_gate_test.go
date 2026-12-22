package main

import (
	"go/ast"
	"slices"
	"strings"
	"testing"
)

// Rules about what a package declares.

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
