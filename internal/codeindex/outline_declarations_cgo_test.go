//go:build cgo

package codeindex_test

import (
	"context"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// Outlines of the declarations a language spells in its own way: a type alias,
// an enum, a decorated Python definition, a binding list, and a C++ class in a
// header that could have been C.
func TestOutlinesOfDeclarationsGrammarsSpellDifferently(t *testing.T) {
	t.Parallel()

	cases := []struct {
		path string
		src  string
		want string
	}{
		{
			path: "web/ids.ts",
			src: `export type UserId = string;
export type Pair = [number, number];

export enum State {
  Idle,
  Running,
}
`,
			want: `outline: web/ids.ts (typescript, 7 lines, 3 symbols)
  L1        export type UserId = string;
  L2        export type Pair = [number, number];
  L4-7      export enum State`,
		},
		{
			path: "engine/src/types.rs",
			src: `pub enum State {
    Idle,
    Running,
}

pub type UserId = u64;
`,
			want: `outline: engine/src/types.rs (rust, 6 lines, 2 symbols)
  L1-4      pub enum State
  L6        pub type UserId = u64;`,
		},
		{
			path: "ml/pipeline.py",
			src: `class Store:
    @staticmethod
    def load(name: str) -> str:
        return name

@cache
def fetch() -> int:
    return 1
`,
			want: `outline: ml/pipeline.py (python, 8 lines, 3 symbols)
  L1-4      class Store
    L2-4      def load(name: str) -> str
  L6-8      def fetch() -> int`,
		},
		{
			path: "web/store.js",
			src: `const { a, b } = obj;
const /* c */ single = 1;
let one = 1, two = 2;
const load = async () => {
  return 1;
};
`,
			want: `outline: web/store.js (javascript, 6 lines, 4 symbols)
  L2        const /* c */ single = 1;
  L3        let one = 1, two = 2;
  L3        let one = 1, two = 2;
  L4-6      const load = async () =>`,
		},
		{
			// A .h is C by name, but a class with its members is C++ to an outline.
			path: "native/cache.h",
			src: `namespace shop {

class Cache : public Base {
public:
  explicit Cache(int size);
  const T* find(const std::string& key) const;
};

}
`,
			want: `outline: native/cache.h (c, 9 lines, 3 symbols)
  L3-7      class Cache : public Base
    L5        explicit Cache(int size)
    L6        const T* find(const std::string& key) const`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			parsed, err := codeindex.ParseFile(context.Background(), "", tc.path, []byte(tc.src))
			if err != nil {
				t.Fatalf("ParseFile(%s): %v", tc.path, err)
			}
			if got := codeindex.FormatOutline(tc.path, parsed); got != tc.want {
				t.Errorf("outline:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// A declaration the grammar cannot make sense of gives no symbol of its own,
// and the declarations around it are still outlined.
func TestOutlineOfABrokenDeclarationKeepsTheRestOfTheFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, path, src, want string
	}{
		{
			name: "a Go type block with only a comment in it",
			path: "pkg/types.go",
			src:  "package p\n\ntype (\n\t// TODO\n)\n\nfunc Run() {\n}\n",
			want: `outline: pkg/types.go (go, 8 lines, 1 symbols)
  L7-8      func Run()`,
		},
		{
			name: "a Go function that has no name at all",
			path: "pkg/retry.go",
			src:  "package p\n\nfunc Backoff(n int) int {\n\treturn n\n}\n\nfunc \n",
			want: `outline: pkg/retry.go (go, 7 lines, 1 symbols)
  L3-5      func Backoff(n int) int`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := codeindex.ParseFile(context.Background(), "", tc.path, []byte(tc.src))
			if err != nil {
				t.Fatalf("ParseFile(%s): %v", tc.path, err)
			}
			if got := codeindex.FormatOutline(tc.path, parsed); got != tc.want {
				t.Errorf("outline:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
