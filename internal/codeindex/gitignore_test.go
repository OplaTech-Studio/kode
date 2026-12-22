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
	// git ignores case where the file system does, as on macOS.
	otherCase := []string{".gitignore", "Gen/x.go", "main.go"}
	if runtime.GOOS == "darwin" {
		otherCase = []string{".gitignore", "main.go"}
	}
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
