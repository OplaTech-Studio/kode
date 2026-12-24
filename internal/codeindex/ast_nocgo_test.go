//go:build !cgo

package codeindex_test

import (
	"context"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

func symbolByName(parsed codeindex.ParsedFile, name string) (codeindex.SymbolOutline, bool) {
	for _, s := range parsed.Symbols {
		if s.Name == name {
			return s, true
		}
	}
	return codeindex.SymbolOutline{}, false
}

func TestFallbackGoKeepsSymbolsBeforeSyntaxError(t *testing.T) {
	t.Parallel()
	src := "package p\n\nfunc Good() int {\n\treturn 1\n}\n\ntype Kept struct{}\n\nfunc Broken( {\n"
	parsed, err := codeindex.ParseFile(context.Background(), "", "p/broken.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Good", "Kept"} {
		if _, ok := symbolByName(parsed, name); !ok {
			t.Errorf("symbol %q lost on a syntax error; got %+v", name, parsed.Symbols)
		}
	}
}

func TestFallbackRegexSymbolsSpanToNextSymbol(t *testing.T) {
	t.Parallel()
	src := "import os\n\n" + // 1-2
		"class Store:\n" + // 3
		"    def load(self):\n" + // 4
		"        return 1\n" + // 5
		"\n" + // 6
		"    def save(self):\n" + // 7
		"        return 2\n" + // 8
		"\n" + // 9
		"def helper():\n" + // 10
		"    x = 1\n" + // 11
		"    return x\n" // 12
	parsed, err := codeindex.ParseFile(context.Background(), "", "pkg/store.py", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		kind       string
		start, end int
	}{
		{"Store", "class", 3, 9},
		{"load", "method", 4, 6},
		{"save", "method", 7, 9},
		{"helper", "func", 10, 12},
	}
	for _, tc := range cases {
		got, ok := symbolByName(parsed, tc.name)
		if !ok {
			t.Fatalf("missing %q in %+v", tc.name, parsed.Symbols)
		}
		if got.Kind != tc.kind || got.StartLine != tc.start || got.EndLine != tc.end {
			t.Errorf("%s = %s L%d-%d, want %s L%d-%d", tc.name, got.Kind, got.StartLine, got.EndLine, tc.kind, tc.start, tc.end)
		}
	}
	if got, _ := symbolByName(parsed, "load"); got.Receiver != "Store" {
		t.Errorf("load receiver = %q, want Store", got.Receiver)
	}
}

func TestFallbackOutlines(t *testing.T) {
	t.Parallel()

	checkOutlines(t, map[string]string{
		"OrderService.java": `outline: OrderService.java (java, 42 lines, 9 symbols)
  L8-36     public class OrderService<T extends Order> extends Base implements Closeable
    L12-14    public OrderService(Repo repo)
    L18-25    public List<Order> find( String id, int limit) throws IOException
    L27       abstract int total()
    L29-33    enum State
    L32       boolean done()
    L35       interface Listener
  L38-40    record Point(int x, int y)
  L42       @interface Audited`,
		"shapes.h": `outline: shapes.h (c, 36 lines, 7 symbols)
  L11-13    struct point
  L19       typedef int (*visitor)(shape_t *)
  L21       enum color
  L23       struct point origin(void)
  L24       extern int (*on_change)(int)
  L25       int area(const shape_t *s, int scale)
  L27-30    static inline char *name(struct point *p)`,
	})
}
