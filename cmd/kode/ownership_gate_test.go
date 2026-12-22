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

// searchesRuneBoundary reports a loop condition that looks for a UTF-8
// boundary by hand: it asks unicode/utf8 about the bytes, or tests them against
// the continuation bits. FullRune is left out: decoding input waits with it for
// a whole rune.
func searchesRuneBoundary(cond ast.Expr, byName map[string]string) bool {
	if cond == nil {
		return false
	}
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			pkg, name, ok := importedRef(n.Fun, byName)
			found = found || ok && pkg == "unicode/utf8" && name != "FullRune" && name != "FullRuneInString"
		case *ast.BasicLit:
			v, err := strconv.ParseUint(n.Value, 0, 64)
			found = found || n.Kind == token.INT && err == nil && (v == 0xC0 || v == 0x80)
		}
		return !found
	})
	return found
}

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
