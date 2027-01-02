package gitignore_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/gitignore"
)

// stackIn opens a temporary directory with the named files written into it and
// returns a stack rooted there.
func stackIn(t *testing.T, files map[string]string, excludes []string) *gitignore.Stack {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return gitignore.New(root, "", excludes...)
}

type ignoreQuery struct {
	path  string
	isDir bool
	want  bool
}

func checkIgnored(t *testing.T, s *gitignore.Stack, cases []ignoreQuery) {
	t.Helper()
	for _, c := range cases {
		if got := s.Ignored(c.path, c.isDir); got != c.want {
			t.Errorf("Ignored(%q, dir=%v) = %v, want %v", c.path, c.isDir, got, c.want)
		}
	}
}

// The first rule of a file with a byte order mark counts, or kode would search, index and
// send what the user ignores.
func TestAByteOrderMarkIsNoPartOfTheFirstRule(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{".gitignore": "\ufeffnode_modules/\r\n*.tmp\r\n"}, []string{"\ufeffnotes.txt\n"})
	checkIgnored(t, s, []ignoreQuery{
		{"node_modules", true, true},
		{"a.tmp", false, true},
		{"notes.txt", false, true},
		{"notes.md", false, false},
	})
}

func TestRulesCombineInOrderAndDepth(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{".gitignore": strings.Join([]string{
		"# comments and blank lines are skipped",
		"",
		"*.log",
		"!keep.log",
		"build/",
		"/rootonly",
		"docs/*.md",
		"gen/**",
		"**/deep",
		"cache/",
	}, "\n")}, nil)
	checkIgnored(t, s, []ignoreQuery{
		{"app.log", false, true},
		{"sub/app.log", false, true},
		{"keep.log", false, false},
		{"build", true, true},
		{"build", false, false},
		{"sub/build", true, true},
		{"rootonly", false, true},
		{"sub/rootonly", false, false},
		{"docs/a.md", false, true},
		{"docs/sub/a.md", false, false},
		{"gen", true, false},
		{"gen/a", false, true},
		{"gen/a/b", false, true},
		{"deep", false, true},
		{"a/deep", false, true},
		{"a/b/deep", false, true},
		{"cache", true, true},
		{"sub/cache", true, true},
		{"cache", false, false},
		{"", false, false},
		{".", false, false},
	})
}

func TestExcludeFilesRankBelowTheRootGitignore(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{".gitignore": "a.txt\n!important.log\n"}, []string{"*.txt", "!a.txt", "*.log"})
	checkIgnored(t, s, []ignoreQuery{
		{"a.txt", false, true},
		{"b.txt", false, true},
		{"important.log", false, false},
		{"other.log", false, true},
		{"plain.md", false, false},
	})
	s = stackIn(t, map[string]string{}, []string{"temp"})
	checkIgnored(t, s, []ignoreQuery{{"temp", true, true}, {"a/temp", true, true}, {"temp", false, true}})
}

func TestNestedRulesApplyBelowTheirDirectory(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{
		".gitignore":     "*.tmp\n",
		"sub/.gitignore": "local.txt\n!keep.tmp\n",
		"x/.gitignore":   "*.x\n",
		"x/y/.gitignore": "secret\n",
	}, nil)
	if ignored := s.EnterBelow("sub"); ignored {
		t.Fatal("sub was reported ignored")
	}
	checkIgnored(t, s, []ignoreQuery{
		{"sub/local.txt", false, true},
		{"sub/a.tmp", false, true},
		{"sub/keep.tmp", false, false},
		{"root.txt", false, false},
		{"root.tmp", false, true},
	})
	if ignored := s.EnterBelow("x/y"); ignored {
		t.Fatal("x/y was reported ignored")
	}
	checkIgnored(t, s, []ignoreQuery{
		{"x/y/a.x", false, true},
		{"x/y/secret", false, true},
		{"y/secret", false, false},
	})
}

func TestEnterBelowStopsAtAnIgnoredDirectory(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{
		".gitignore":      "skip/\n",
		"skip/.gitignore": "!everything\n",
		"skip/sub/.keep":  "",
	}, nil)
	if ignored := s.EnterBelow("skip/sub"); !ignored {
		t.Fatal("an ignored directory was entered")
	}
	checkIgnored(t, s, []ignoreQuery{{"skip", true, true}, {"skip/sub/everything", false, false}})
}

func TestASlashPathUsesTheRulesOfItsOwnDirectory(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{
		"a/.gitignore": "only-a\n",
		"b/.gitignore": "only-b\n",
	}, nil)
	s.Enter("a")
	checkIgnored(t, s, []ignoreQuery{
		{"a/only-a", false, true},
		{"a", false, false},
	})
	checkIgnored(t, s, []ignoreQuery{{"b/other", false, false}})
	s.Enter("b")
	checkIgnored(t, s, []ignoreQuery{
		{"b/only-b", false, true},
		{"a/only-a", false, false},
	})
}

func TestTheRootGitignoreIsLoadedOnceAtCreation(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{".gitignore": "one\n"}, nil)
	checkIgnored(t, s, []ignoreQuery{{"one", false, true}})
	s.Enter("sub")
	checkIgnored(t, s, []ignoreQuery{{"one", false, true}})
}

func TestMissingOrUnusableGitignoreFilesAddNoRules(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		prepare func(t *testing.T, dir string)
		path    string
		ignored bool
	}{
		{"missing", func(*testing.T, string) {}, "secret", false},
		{"directory", func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, ".gitignore"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, "secret", false},
		{"empty", func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, ".gitignore"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}, "secret", false},
		{"at the size limit", func(t *testing.T, dir string) {
			line := "secret\n"
			content := line + strings.Repeat("#", 256*1024-len(line))
			if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "secret", true},
		{"one byte over the size limit", func(t *testing.T, dir string) {
			line := "secret\n"
			content := line + strings.Repeat("#", 256*1024-len(line)+1)
			if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "secret", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tc.prepare(t, dir)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			checkIgnored(t, gitignore.New(root, ""), []ignoreQuery{{tc.path, false, tc.ignored}})
		})
	}
}

func TestTrailingSpacesCommentsAndLineEndings(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{
		".gitignore": "# a comment\r\n" +
			"  \r\n" +
			"foo   \r\n" +
			"bar\\   \r\n" +
			"\\#hash\r\n" +
			"\\!bang\r\n" +
			"a\\*b\r\n",
	}, nil)
	checkIgnored(t, s, []ignoreQuery{
		{"foo", false, true},
		{"foo ", false, false},
		{"bar ", false, true},
		{"#hash", false, true},
		{"!bang", false, true},
		{"a*b", false, true},
		{"axb", false, false},
		{"a//b", false, false},
	})
}

func TestBracketExpressionsMatchAsGitDoes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		pattern string
		queries []ignoreQuery
	}{
		{"range", "file[0-9].txt", []ignoreQuery{{"file4.txt", false, true}, {"filex.txt", false, false}}},
		{"negated bang", "f[!a]x", []ignoreQuery{{"fbx", false, true}, {"fax", false, false}}},
		{"negated caret", "f[^a]x", []ignoreQuery{{"fbx", false, true}, {"fax", false, false}}},
		{"leading closing bracket", "f[]a]x", []ignoreQuery{{"f]x", false, true}, {"fax", false, true}, {"fbx", false, false}}},
		{"leading dash", "f[-a]x", []ignoreQuery{{"f-x", false, true}, {"fax", false, true}, {"fbx", false, false}}},
		{"trailing dash", "f[a-]x", []ignoreQuery{{"f-x", false, true}, {"fax", false, true}, {"fbx", false, false}}},
		{"reversed range adds nothing", "f[z-a]x", []ignoreQuery{{"fax", false, false}, {"fzx", false, true}}},
		{"named class", "f[[:digit:]]x", []ignoreQuery{{"f5x", false, true}, {"fax", false, false}}},
		{"unknown named class drops the pattern", "f[[:nope:]]x", []ignoreQuery{{"f5x", false, false}}},
		{"unfinished class drops the pattern", "f[0-9x", []ignoreQuery{{"f5x", false, false}}},
		{"class never matches a slash", "a[!/]b", []ignoreQuery{{"axb", false, true}, {"a/b", false, false}}},
		{"range crossing slash", "x[.-0]y", []ignoreQuery{{"x.y", false, true}, {"x0y", false, true}, {"x1y", false, false}, {"x/y", false, false}}},
		{"escaped member", "f[\\-a]x", []ignoreQuery{{"f-x", false, true}, {"fax", false, true}, {"fbx", false, false}}},
		// On macOS git ignores case, and these ranges hold signs beside the letters.
		{"range from a capital to a sign", "f[A-`]x", []ignoreQuery{{"f_x", false, true}, {"fBx", false, true}, {"f5x", false, false}, {"f{x", false, false}}},
		{"range from a capital to a small letter", "f[Z-b]x", []ignoreQuery{{"f_x", false, true}, {"fax", false, true}, {"fZx", false, true}, {"fmx", false, false}}},
		{"negated range over both cases", "f[!Z-b]x", []ignoreQuery{{"fmx", false, true}, {"f_x", false, false}, {"fax", false, false}}},
		{"range over the capitals", "f[@-_]x", []ignoreQuery{{"fMx", false, true}, {"f@x", false, true}, {"f`x", false, false}}},
		{"range that ends at a capital", "f[0-Z]x", []ignoreQuery{{"f5x", false, true}, {"fMx", false, true}, {"f_x", false, false}}},
		{"multi-byte member", "x[é]y", []ignoreQuery{{"xéy", false, true}, {"xay", false, false}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := stackIn(t, map[string]string{".gitignore": tc.pattern + "\n"}, nil)
			checkIgnored(t, s, tc.queries)
		})
	}
}

func TestStarSegmentsAndBadPatterns(t *testing.T) {
	t.Parallel()
	s := stackIn(t, map[string]string{
		".gitignore": strings.Join([]string{"***", "a/***/b"}, "\n"),
	}, nil)
	checkIgnored(t, s, []ignoreQuery{
		{"anything", false, true},
		{"a/x/y/b", false, true},
		{"a/b", false, true},
	})
	s = stackIn(t, map[string]string{".gitignore": "a//b\na/b\\\n"}, nil)
	checkIgnored(t, s, []ignoreQuery{
		{"a//b", false, false},
		{"a/b\\", false, false},
	})
}

func TestNestedGitRepoResetsParentRulesButKeepsGlobalExcludes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, content := range map[string]string{
		".gitignore":                 "dist/\n*.parent\n",
		"sub/.git/HEAD":              "ref: refs/heads/main\n",
		"sub/.git/info/exclude":      "sub-excl.txt\n",
		"sub/.gitignore":             "*.sub\n",
		"sub/dist/api.ts":            "",
		"sub/keep.parent":            "",
		"sub/drop.sub":               "",
		"sub/sub-excl.txt":           "",
		"sub/drop.global":            "",
		"after/dist/parent-drop.txt": "",
	} {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	s := gitignore.New(root, "*.global\n", "parent-excl.txt\n")
	checkIgnored(t, s, []ignoreQuery{
		{"dist", true, true},
		{"parent-excl.txt", false, true},
		{"sub", true, false},
	})
	s.Enter("sub")
	checkIgnored(t, s, []ignoreQuery{
		{"sub/dist", true, false},
		{"sub/dist/api.ts", false, false},
		{"sub/keep.parent", false, false},
		{"sub/parent-excl.txt", false, false},
		{"sub/drop.sub", false, true},
		{"sub/sub-excl.txt", false, true},
		{"sub/drop.global", false, true},
		{"after/dist", true, true},
		{"after/parent-excl.txt", false, true},
	})
}
