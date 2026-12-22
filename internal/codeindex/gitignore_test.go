package codeindex_test

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// gitignoreCase is a .gitignore, the files beside it and the ones git would
// track. The integration tests check kept against git itself.
type gitignoreCase struct {
	name, ignore string
	files, kept  []string
}

func gitignoreCases() []gitignoreCase {
	// git ignores case where the file system does, and composes accented
	// names, as on macOS.
	const composed, decomposed = "b\u00ed", "bi\u0301"
	otherCase := []string{".gitignore", "Gen/x.go", "main.go"}
	otherSpelling := []string{".gitignore", decomposed + "/k.txt", "ok.txt"}
	if runtime.GOOS == "darwin" {
		otherCase = []string{".gitignore", "main.go"}
		otherSpelling = []string{".gitignore", "ok.txt"}
	}
	hyphens := []string{"local-config.txt", "local_config.txt", "localx"}
	return []gitignoreCase{
		{"double star then negated child", "gen/**\n!gen/keep.go\n",
			[]string{"gen/keep.go", "gen/drop.go", "main.go"}, []string{".gitignore", "gen/keep.go", "main.go"}},
		{"double star then negated directory", "gen/**\n!gen/ours/\n!gen/ours/**\n",
			[]string{"gen/ours/a.go", "gen/x/b.go"}, []string{".gitignore", "gen/ours/a.go"}},
		{"bang class", "log[!0-9].txt\n",
			[]string{"loga.txt", "log1.txt", "log!.txt"}, []string{".gitignore", "log1.txt"}},
		{"caret class", "log[^0-9].txt\n", []string{"loga.txt", "log1.txt"}, []string{".gitignore", "log1.txt"}},
		{"bracket first in a class", "x[]a]\n", []string{"x]", "xa", "xb"}, []string{".gitignore", "xb"}},
		{"bracket first in a negated class", "x[!]a]\n", []string{"x]", "xa", "xb"}, []string{".gitignore", "x]", "xa"}},
		{"named class", "v[[:digit:]]\n", []string{"v1", "va"}, []string{".gitignore", "va"}},
		{"escaped bracket", "\\[a\n", []string{"[a", "a"}, []string{".gitignore", "a"}},
		{"escaped hash", "\\#notes.txt\n", []string{"#notes.txt", "a.txt"}, []string{".gitignore", "a.txt"}},
		{"escaped bang", "\\!notes.txt\n", []string{"!notes.txt", "a.txt"}, []string{".gitignore", "a.txt"}},
		{"escaped trailing space", "a.txt\\ \n", []string{"a.txt", "b.txt"}, []string{".gitignore", "a.txt", "b.txt"}},
		{"middle slash anchors", "doc/frotz\n",
			[]string{"doc/frotz", "a/doc/frotz"}, []string{".gitignore", "a/doc/frotz"}},
		{"star does not cross a slash", "foo/*\n", []string{"foo/bar/baz.go", "x.go"}, []string{".gitignore", "x.go"}},
		{"leading double star", "**/zz/x.go\n", []string{"zz/x.go", "a/zz/x.go", "x.go"}, []string{".gitignore", "x.go"}},
		{"everything but one directory", "/*\n!/src\n", []string{"src/a.go", "other/b.go", "c.go"}, []string{"src/a.go"}},
		{"middle double star", "a/**/b.go\n",
			[]string{"a/b.go", "a/x/b.go", "a/x/y/b.go", "b.go"}, []string{".gitignore", "b.go"}},
		{"CRLF line ends", "*.log\r\n", []string{"a.log", "b.go"}, []string{".gitignore", "b.go"}},
		{"directory only", "gen/\n",
			[]string{"gen/a.go", "sub/gen/b.go", "sub/gen.go"}, []string{".gitignore", "sub/gen.go"}},
		{"other letter case", "gen/\n", []string{"Gen/x.go", "main.go"}, otherCase},
		{"hyphen last in a class", "local[_-]*\n", hyphens, []string{".gitignore", "localx"}},
		{"hyphen first in a class", "local[-_]*\n", hyphens, []string{".gitignore", "localx"}},
		{"hyphen among others", "*[-.]private.txt\n",
			[]string{"a-private.txt", "a.private.txt", "a_private.txt"}, []string{".gitignore", "a_private.txt"}},
		{"hyphen after a range", "v[a-c-]\n", []string{"va", "vb", "v-", "vd"}, []string{".gitignore", "vd"}},
		{"negated hyphen", "v[!-]\n", []string{"v-", "va"}, []string{".gitignore", "v-"}},
		{"reversed range", "v[c-a]\n", []string{"va", "vc"}, []string{".gitignore", "va"}},
		{"punctuation class", "a[[:punct:]]b\n",
			[]string{"a-b", "a_b", "a]b", "a[b", "a~b", "axb"}, []string{".gitignore", "axb"}},
		{"unknown class name", "v[[:nope:]]\n", []string{"v:", "vn"}, []string{".gitignore", "v:", "vn"}},
		{"class without a closing colon", "v[[:]\n", []string{"v:", "va"}, []string{".gitignore", "va"}},
		{"double slash", "gen//x\n//top\nout//\n",
			[]string{"gen/x", "top", "out/y"}, []string{".gitignore", "gen/x", "out/y", "top"}},
		{"trailing tab", "a.txt\t\nb.txt\t \n", []string{"a.txt", "b.txt"}, []string{".gitignore", "a.txt", "b.txt"}},
		{"three stars as a directory", "a/***/k.txt\n***/z.txt\n",
			[]string{"a/k.txt", "a/b/c/k.txt", "q/r/z.txt", "k.txt"}, []string{".gitignore", "k.txt"}},
		{"negated class of a slash", "v[!/]\n", []string{"va", "v-", "vab"}, []string{".gitignore", "vab"}},
		{"slash in a class anchors", "x[!/]\n", []string{"xa", "d/xa"}, []string{".gitignore", "d/xa"}},
		{"dot segment", "./va\nd/.\n", []string{"va", "d/k"}, []string{".gitignore", "d/k", "va"}},
		{"composed rule, decomposed name", composed + "/\n",
			[]string{decomposed + "/k.txt", "ok.txt"}, otherSpelling},
	}
}

// writeGitignoreCase lays out tc under work.
func writeGitignoreCase(t *testing.T, work string, tc gitignoreCase) {
	t.Helper()
	files := map[string]string{".gitignore": tc.ignore}
	for i, f := range tc.files {
		files[f] = fmt.Sprintf("content %d\n", i)
	}
	writeTree(t, work, files)
}

func syncedGitignoreCase(t *testing.T, work string, tc gitignoreCase) []string {
	t.Helper()
	store := newTestStore(t)
	idx, ws := newTestIndexer(t, store, work, codeindex.IndexerOptions{})
	writeGitignoreCase(t, work, tc)
	if _, err := idx.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	return indexedPaths(t, store, ws.WorktreeRoot)
}

func TestGitignoreRulesMatchAsInGit(t *testing.T) {
	t.Parallel()
	for _, tc := range gitignoreCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := slices.Sorted(slices.Values(tc.kept))
			if got := syncedGitignoreCase(t, filepath.Join(t.TempDir(), "repo"), tc); !slices.Equal(got, want) {
				t.Errorf(".gitignore %q: indexed %q, git tracks %q", tc.ignore, got, want)
			}
		})
	}
}
