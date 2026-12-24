package tools_test

import (
	"context"
	"strings"
	"testing"
)

// A macOS volume opens "secrets" for the long-s spelling of it and "Straße" for
// "STRASSE", which lowercasing does not equate.
func TestDenyRulesCoverEverySpellingTheVolumeOpens(t *testing.T) {
	t.Parallel()
	env := newSearchEnv(t, []string{"secrets/", "Stra\u00dfe/"}, nil)
	env.write(t, "secrets/db.txt", "TOKEN=tok-db\n")
	env.write(t, "Stra\u00dfe/db.txt", "TOKEN=tok-str\n")

	for _, tc := range []struct {
		tool, leak string
		args       map[string]any
	}{
		{"grep", "tok-db", map[string]any{"pattern": "TOKEN", "path": "\u017fecrets"}},
		{"glob", "db.txt", map[string]any{"pattern": "*", "path": "\u017fecrets"}},
		{"read_file", "tok-db", map[string]any{"path": "\u017fecrets/db.txt"}},
		{"grep", "tok-str", map[string]any{"pattern": "TOKEN", "path": "STRASSE"}},
		{"read_file", "tok-str", map[string]any{"path": "STRASSE/db.txt"}},
	} {
		out := env.run(context.Background(), t, tc.tool, tc.args)
		if strings.Contains(out.Content, tc.leak) || !strings.Contains(out.Content, "deny") {
			t.Errorf("%s %v was not refused:\n%s", tc.tool, tc.args, out.Content)
		}
	}
}
