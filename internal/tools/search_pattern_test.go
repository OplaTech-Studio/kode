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
			case out.IsError || !strings.Contains(out.Content, tc.found):
				t.Errorf("%s %q: %q, want %s", tool, tc.pattern, out.Content, tc.found)
			}
		}
	}
}
