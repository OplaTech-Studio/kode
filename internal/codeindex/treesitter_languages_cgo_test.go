//go:build cgo

package codeindex_test

import (
	"context"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

func TestTreeSitterOutlines(t *testing.T) {
	t.Parallel()

	checkOutlines(t, map[string]string{
		"OrderService.java": `outline: OrderService.java (java, 42 lines, 12 symbols)
  L6-36     public class OrderService<T extends Order> extends Base implements Closeable
    L11-14    public OrderService(Repo repo)
    L16-25    public List<Order> find( String id, int limit) throws IOException
    L27       abstract int total()
    L29-33    enum State
    L32       boolean done()
    L35       interface Listener
    L35       void changed(Order o)
  L38-40    record Point(int x, int y)
    L39       Point
  L42       @interface Audited
    L42       String value() default ""`,
		"shapes.h": `outline: shapes.h (c, 36 lines, 8 symbols)
  L5        #define AREA(w, h)
  L11-13    struct point
  L15-17    struct shape_t
  L19       typedef int (*visitor)(shape_t *)
  L21       enum color
  L23       struct point origin(void)
  L25       int area(const shape_t *s, int scale)
  L27-30    static inline char *name(struct point *p)`,
	})
}

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == codeindex.OutlineSubcommand {
		code := 0
		if err := codeindex.RunOutlineHelper(context.Background(), os.Args[2], os.Stdin, os.Stdout); err != nil {
			code = 1
		}
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// A large file is parsed in a process of its own, where one that a grammar can
// read in very many ways costs neither gigabytes nor many seconds.
func TestLargeFilesAreParsedWithinLimits(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, src string
		symbols   int
	}{
		{"memory.java", "class Lost {}\n" + strings.Repeat("a<", 40_000), 0},
		{"memory.sh", strings.Repeat("b|", 60_000), 0},
		{"time.go", strings.Repeat("]!}", 20_000) + " x", 0},
		{"flat.c", strings.Repeat("int f(void) {}\n", 10_000), 10_000},
		{"plain.go", "package p\n" + strings.Repeat("func f() {}\n", 2_000), 2_000},
		{"list.ts", "const " + strings.Repeat("a = () => {}, ", 5_000) + "last = 1\n", 5_001},
		{"output.ts", strings.Repeat("let aaa=1\n", 104_000), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			parsed, err := codeindex.ParseFile(t.Context(), self, tc.name, []byte(tc.src))
			took := time.Since(start)
			// Far above the limit: a busy machine makes processor time last.
			if err != nil || took > 25*time.Second {
				t.Errorf("%v after %v", err, took)
			}
			if len(parsed.Symbols) != tc.symbols {
				t.Errorf("%d symbols, want %d", len(parsed.Symbols), tc.symbols)
			}
			if len(parsed.Chunks) == 0 {
				t.Error("the text is not in the index")
			}
		})
	}
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &usage); err != nil {
		t.Fatal(err)
	}
	peak := usage.Maxrss
	if runtime.GOOS == "darwin" {
		peak >>= 10
	}
	if peak>>10 > 1024 {
		t.Errorf("a parser took %d MiB", peak>>10)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := codeindex.ParseFile(ctx, self, "memory.sh", []byte(strings.Repeat("b|", 60_000))); err == nil {
		t.Error("a canceled parse gave no error")
	}
	if parsed, err := codeindex.ParseFile(t.Context(), self+".gone", "plain.go", []byte("package p\n"+strings.Repeat("func f() {}\n", 2_000))); err != nil || len(parsed.Symbols) != 2_000 {
		t.Errorf("without a helper: %d symbols, %v", len(parsed.Symbols), err)
	}
}
