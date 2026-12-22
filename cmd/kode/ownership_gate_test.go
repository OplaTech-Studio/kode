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

// prefixRule names the rule a prefix test breaks when it decides containment:
// comparing with "..", or with a directory spelled "dir + separator".
func prefixRule(call *ast.CallExpr, byName map[string]string) string {
	pkg, name, ok := importedRef(call.Fun, byName)
	if !ok || pkg != "strings" || name != "HasPrefix" && name != "CutPrefix" || len(call.Args) != 2 {
		return ""
	}
	switch {
	case startsWithDotDot(call.Args[1]):
		return rulePathByString
	case endsWithSeparator(call.Args[1], byName):
		return rulePathPrefix
	}
	return ""
}

// endsWithSeparator reports a concatenation whose last part is a path
// separator, or a literal that ends in one.
func endsWithSeparator(e ast.Expr, byName map[string]string) bool {
	sum, ok := e.(*ast.BinaryExpr)
	if !ok || sum.Op != token.ADD {
		return false
	}
	switch last := sum.Y.(type) {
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
	return false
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
