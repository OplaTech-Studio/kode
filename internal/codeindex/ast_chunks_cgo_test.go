//go:build cgo

package codeindex_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// bodyLines returns n indented filler lines, so each member is long enough
// that a whole class or impl overflows one 70-line window.
func bodyLines(indent, comment string, n int) string {
	var b strings.Builder
	for i := range n {
		_, _ = fmt.Fprintf(&b, "%s%s filler line %d\n", indent, comment, i)
	}
	return b.String()
}

func TestChunksSplitAtMethodsInsideClassesImplsAndTraits(t *testing.T) {
	t.Parallel()

	cases := []struct {
		path string
		src  string
		want []string
	}{
		{
			path: "pkg/store.py",
			src: "class Store:\n    \"\"\"docs\"\"\"\n\n" +
				"    def load(self):\n" + bodyLines("        ", "#", 30) + "        return 1\n\n" +
				"    def save(self):\n" + bodyLines("        ", "#", 30) + "        return 2\n\n" +
				"    def close(self):\n" + bodyLines("        ", "#", 30) + "        return 3\n",
			want: []string{"Store.load", "Store.save", "Store.close"},
		},
		{
			path: "web/store.ts",
			src: "export class Store {\n  private n = 0;\n\n" +
				"  load(): number {\n" + bodyLines("    ", "//", 30) + "    return 1;\n  }\n\n" +
				"  save(): number {\n" + bodyLines("    ", "//", 30) + "    return 2;\n  }\n\n" +
				"  close(): number {\n" + bodyLines("    ", "//", 30) + "    return 3;\n  }\n}\n",
			want: []string{"Store.load", "Store.save", "Store.close"},
		},
		{
			path: "src/store.rs",
			src: "pub struct Store {}\n\nimpl Store {\n" +
				"    pub fn load(&self) -> u32 {\n" + bodyLines("        ", "//", 30) + "        1\n    }\n\n" +
				"    pub fn save(&self) -> u32 {\n" + bodyLines("        ", "//", 30) + "        2\n    }\n}\n\n" +
				"pub trait Persist {\n" +
				"    fn flush(&self) -> u32 {\n" + bodyLines("        ", "//", 30) + "        3\n    }\n\n" +
				"    fn sync(&self) -> u32 {\n" + bodyLines("        ", "//", 30) + "        4\n    }\n}\n\n" +
				"impl std::fmt::Display for Store {\n" +
				"    fn fmt(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {\n" + bodyLines("        ", "//", 70) + "        Ok(())\n    }\n}\n",
			want: []string{"Store.load", "Store.save", "Persist.flush", "Persist.sync", "Store.fmt"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			parsed, err := codeindex.ParseFile(context.Background(), "", tc.path, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			byLabel := map[string][]codeindex.ASTChunk{}
			for _, ch := range parsed.Chunks {
				byLabel[ch.SymbolName] = append(byLabel[ch.SymbolName], ch)
			}
			for _, want := range tc.want {
				chunks := byLabel[want]
				if len(chunks) == 0 {
					t.Fatalf("no chunk labelled %q; labels: %v", want, labels(parsed.Chunks))
				}
				method := want[strings.LastIndex(want, ".")+1:]
				if !strings.Contains(chunks[0].Content, method) {
					t.Errorf("chunk %q does not start at its method:\n%s", want, chunks[0].Content)
				}
			}
			// A chunk never spans two methods.
			for _, ch := range parsed.Chunks {
				hits := 0
				for _, want := range tc.want {
					method := want[strings.LastIndex(want, ".")+1:]
					for line := range strings.SplitSeq(ch.Content, "\n") {
						trim := strings.TrimSpace(line)
						if strings.HasPrefix(trim, "def "+method+"(") || strings.HasPrefix(trim, method+"(") ||
							strings.Contains(trim, "fn "+method+"(") {
							hits++
						}
					}
				}
				if hits > 1 {
					t.Errorf("chunk %q (L%d-%d) spans %d methods", ch.SymbolName, ch.StartLine, ch.EndLine, hits)
				}
			}
		})
	}
}

func labels(chunks []codeindex.ASTChunk) []string {
	out := make([]string, len(chunks))
	for i, ch := range chunks {
		out[i] = fmt.Sprintf("%s L%d-%d", ch.SymbolName, ch.StartLine, ch.EndLine)
	}
	return out
}
