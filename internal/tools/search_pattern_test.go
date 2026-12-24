package tools_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A pattern that can never match is an error with a hint, not an empty result
// that reads as "there are no such files".
func TestSearchPatternsThatCannotMatchAreRefused(t *testing.T) {
	t.Parallel()
	e := newSearchEnv(t, nil, nil)
	e.write(t, "src/a.ts", "needle\n")
	e.write(t, "src/c.go", "needle\n")
	e.write(t, "tpl/{a},{b}.txt", "needle\n")
	e.write(t, "tpl/{{name}}.py", "needle\n")
	e.write(t, "app/[slug]/page.tsx", "needle\n")
	e.write(t, "app/[...all]/view.tsx", "needle\n")
	e.write(t, "app/[[...opt]]/[id].tsx", "needle\n")
	e.write(t, "pages/[id].tsx", "needle\n")
	e.write(t, "pages/[user-]/x.ts", "needle\n")

	for _, tc := range []struct {
		pattern string
		found   string // the file the pattern must find
		refused string // or why it is refused
	}{
		{pattern: "**/*.go", found: "src/c.go"},
		{pattern: "./src/*.ts", found: "src/a.ts"},
		{pattern: "src/[ab].ts", found: "src/a.ts"},
		{pattern: filepath.Join(e.ws.WorktreeRoot, "src", "*.ts"), found: "src/a.ts"},
		{pattern: "**/*.{ts,tsx}", refused: "one call per alternative"},
		{pattern: "**/*.{ts}", refused: "braces are matched literally"},
		// Braces in names match themselves.
		{pattern: "tpl/{a},{b}.txt", found: "tpl/{a},{b}.txt"},
		{pattern: "**/{{name}}.py", found: "tpl/{{name}}.py"},
		// So do brackets, which routing frameworks put in names.
		{pattern: "app/[slug]/page.tsx", found: "app/[slug]/page.tsx"},
		{pattern: "**/[slug]/page.tsx", found: "app/[slug]/page.tsx"},
		{pattern: "app/[slug]/*.tsx", found: "app/[slug]/page.tsx"},
		{pattern: "app/[...all]/view.tsx", found: "app/[...all]/view.tsx"},
		{pattern: "app/[[...opt]]/[id].tsx", found: "app/[[...opt]]/[id].tsx"},
		{pattern: "**/[id].tsx", found: "app/[[...opt]]/[id].tsx"},
		// A wildcard beside a bracketed name keeps the brackets literal.
		{pattern: "pages/[id].*", found: "pages/[id].tsx"},
		{pattern: "**/[id]*", found: "pages/[id].tsx"},
		{pattern: "pages/[id]*.tsx", found: "pages/[id].tsx"},
		// Brackets that are no character class are a name too.
		{pattern: "pages/[user-]/x.ts", found: "pages/[user-]/x.ts"},
		{pattern: "pages/[user-]/*.ts", found: "pages/[user-]/x.ts"},
		// Spellings that name workspace files, from its root or with empty parts.
		{pattern: "/src/*.ts", found: "src/a.ts"},
		{pattern: "/**/*.go", found: "src/c.go"},
		{pattern: "src//*.ts", found: "src/a.ts"},
		{pattern: "src/./*.ts", found: "src/a.ts"},
		{pattern: "src/[a.ts", refused: "not a valid glob"},
		{pattern: "/etc/*.conf", refused: "outside the workspace"},
		{pattern: "../x/*.go", refused: "not a path inside the workspace"},
	} {
		for tool, args := range map[string]map[string]any{
			"glob": {"pattern": tc.pattern},
			"grep": {"pattern": "needle", "include": tc.pattern},
		} {
			out := e.run(context.Background(), t, tool, args)
			switch {
			case tc.refused != "":
				if !out.IsError || !strings.Contains(out.Content, tc.refused) {
					t.Errorf("%s %q: %q, want an error saying %q", tool, tc.pattern, out.Content, tc.refused)
				}
			// "no files ..." repeats the pattern, which can spell the file.
			case out.IsError || strings.HasPrefix(out.Content, "no files") || !strings.Contains(out.Content, tc.found):
				t.Errorf("%s %q: %q, want %s", tool, tc.pattern, out.Content, tc.found)
			}
		}
	}
}
