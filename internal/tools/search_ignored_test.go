package tools_test

import (
	"fmt"
	"strings"
	"testing"
)

// Installed packages and other output that git ignores must not push the
// project's own files out of a search, and must still be found when asked for.
func TestSearchLeavesOutWhatGitIgnores(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	files := map[string]string{
		".gitignore":          "/deps/\n*.log\n!keep.log\nsub/out/\n",
		"src/app.js":          "handler\n",
		"keep.log":            "handler kept\n",
		"debug.log":           "handler only here: zebra\n",
		"sub/.gitignore":      "local.js\n",
		"sub/local.js":        "handler\n",
		"sub/code.js":         "handler\n",
		"sub/out/bundle.js":   "handler\n",
		"other/local.js":      "handler\n",
		"deps/one/index.mjs":  "handler\n",
		"deps/one/trace.log":  "handler\n",
		"deps/one/.gitignore": "index.mjs\n",
	}
	for i := range 250 {
		files[fmt.Sprintf("deps/p%03d/index.js", i)] = "handler\n"
	}
	for name, content := range files {
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, content)
	}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		want       string // the lines of the output, sorted by path
	}{
		{"grep", "grep", map[string]any{"pattern": "handler"},
			"keep.log\n1:handler kept|other/local.js\n1:handler|src/app.js\n1:handler|sub/code.js\n1:handler"},
		{"grep below a directory applies the rules above it", "grep", map[string]any{"pattern": "handler", "path": "sub"}, "sub/code.js\n1:handler"},
		{"grep in an ignored directory", "grep", map[string]any{"pattern": "handler", "path": "deps/one"},
			"deps/one/index.mjs\n1:handler|deps/one/trace.log\n1:handler"},
		{"grep in an ignored file", "grep", map[string]any{"pattern": "zebra", "path": "debug.log"}, "debug.log\n1:handler only here: zebra"},
		{"grep without a match names what it skipped", "grep", map[string]any{"pattern": "zebra"},
			"no matches found for pattern zebra|(skipped, as git ignores them: debug.log, deps/, sub/local.js, sub/out/; to search one, give it as path)"},
		{"glob", "glob", map[string]any{"pattern": "**/*.js"}, "other/local.js|src/app.js|sub/code.js"},
		{"glob with matches in ignored files only", "glob", map[string]any{"pattern": "**/*.mjs"}, "deps/one/index.mjs"},
		{"glob in an ignored directory", "glob", map[string]any{"pattern": "*.log", "path": "deps/one"}, "deps/one/trace.log"},
		{"glob without a match", "glob", map[string]any{"pattern": "*.rs"}, "no files matched pattern *.rs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := execToolOK(t, reg, tc.tool, tc.args).Content; got != strings.ReplaceAll(tc.want, "|", "\n") {
				t.Errorf("got:\n%s\nwant:\n%s", got, strings.ReplaceAll(tc.want, "|", "\n"))
			}
		})
	}
}
